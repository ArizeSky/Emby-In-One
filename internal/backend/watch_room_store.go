package backend

// Watch party ("一起看") rooms are a process-local MVP: a room only exists while
// this server process runs. Everything here is memory-only and bounded; nothing
// is persisted.
//
// Concurrency model: every room mutation happens under watchRoomStore.mu. The
// authoritative timeline is an anchor (server-monotonic millisecond stamp plus
// position in 100ns ticks); nothing is derived from a wall-clock render on the
// client. Network IO (SSE writes, upstream reads) always happens outside the
// lock, and callers capture the room version (sourceEpoch/revision) before the
// IO so a late result can never overwrite a newer state.
//
// The injectable clock exists for the tests: a fake clock can advance a room
// past a scheduled transition or the host grace window without sleeping.

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"sync"
	"time"
)

// Bounded MVP capacities. They are constants, not configuration: the execution
// ticket fixes the initial values and a room never grows past them.
const (
	watchRoomMaxRooms        = 128
	watchRoomMaxMembers      = 8
	watchRoomMaxRoomsPerUser = 1
)

const (
	// watchRoomInviteTTL is the short validity of the one invite token a room
	// issues at creation. The raw token leaves the server once; only its digest
	// is stored here.
	watchRoomInviteTTL = 10 * time.Minute
	// watchRoomHostGrace is how long a room survives without the host's SSE
	// connection; the room pauses at the last authoritative anchor meanwhile.
	watchRoomHostGrace = 30 * time.Second
	// watchRoomMemberIdleTTL drops a member that never came back after a
	// disconnect, so its seat does not stay occupied forever.
	watchRoomMemberIdleTTL = 60 * time.Second
	// watchRoomOnlineWindow treats a member that just performed an authenticated
	// action as online even before its SSE connection is attached. It keeps
	// POST-only clients (tests, degraded browsers) out of the readiness gate.
	watchRoomOnlineWindow = 10 * time.Second
	// watchRoomIdleTTL closes a room nobody watches and nobody advances.
	watchRoomIdleTTL = 10 * time.Minute
	// watchRoomEventRing bounds the replay window per room.
	watchRoomEventRing = 32
	// watchRoomSubscriberQueue bounds one SSE connection's pending events. A
	// connection that falls behind is dropped; it can reconnect and replay.
	watchRoomSubscriberQueue = 32
	// watchRoomCommandCache bounds the commandId idempotency window.
	watchRoomCommandCache = 32
	// watchRoomTickInterval is the server-side commit cadence for scheduled
	// transitions and expiry. It is the only timer the store owns.
	watchRoomTickInterval = 100 * time.Millisecond
)

// Transition lead times: a command is announced slightly before its
// authoritative server time so clients can honour it without a second round
// trip. Committing early/late never moves the anchor.
const (
	watchRoomPlayLeadMs  = int64(1000)
	watchRoomSeekLeadMs  = int64(300)
	watchRoomPauseLeadMs = int64(300)
)

// watchRoomMaxRuntimeTicks bounds the room timeline. Real media is far shorter;
// a bogus upstream RunTimeTicks therefore cannot make the position arithmetic
// overflow or produce an endless room.
const watchRoomMaxRuntimeTicks = int64(24 * 60 * 60 * 10000000) // 24h in 100ns ticks

// watchRoomRate is the fixed MVP playback rate. Soft rate correction belongs to
// the K18 enhancement and must not appear here.
const watchRoomRate = 1.0

// Watch room errors. They are sentinel values because the HTTP layer maps each
// to a stable kind/status and deliberately never echoes room state for the
// unknown/non-member cases.
var (
	errWatchRoomDisabled        = errors.New("watch room: disabled")
	errWatchRoomNotFound        = errors.New("watch room: not found")
	errWatchRoomClosed          = errors.New("watch room: closed")
	errWatchRoomCapacity        = errors.New("watch room: capacity exhausted")
	errWatchRoomMemberCapacity  = errors.New("watch room: member capacity exhausted")
	errWatchRoomAlreadyInRoom   = errors.New("watch room: account already in a room")
	errWatchRoomInviteInvalid   = errors.New("watch room: invite invalid or expired")
	errWatchRoomStaleRevision   = errors.New("watch room: stale revision")
	errWatchRoomStaleSource     = errors.New("watch room: stale source epoch")
	errWatchRoomCommandConflict = errors.New("watch room: command id reused with different content")
	errWatchRoomMemberNotReady  = errors.New("watch room: members not ready")
	errWatchRoomHostOnly        = errors.New("watch room: host only")
	errWatchRoomSourceInvalid   = errors.New("watch room: invalid source")
)

// watchRoomClock is the injectable monotonic time source. The production clock
// is time.Now (whose monotonic reading keeps anchors stable across wall-clock
// steps); tests substitute a manually advanced clock.
type watchRoomClock interface {
	Now() time.Time
}

type systemWatchRoomClock struct{}

func (systemWatchRoomClock) Now() time.Time { return time.Now() }

// watchRoomIdentity is the authenticated handle of one member: local account,
// hashed local session and the only display name a room may show.
type watchRoomIdentity struct {
	policy        watchRoomPolicy
	UserID        string
	SessionDigest string
	DisplayName   string
}

func newWatchRoomIdentity(userID, displayName, localSessionToken string) watchRoomIdentity {
	owner := newPlaybackIdentityOwner(userID, localSessionToken)
	return watchRoomIdentity{UserID: userID, SessionDigest: owner.SessionDigest, DisplayName: displayName}
}

// watchRoomSource is the frozen media identity of the room. It carries only
// virtual (client-facing) ids plus the server-side physical ownership used for
// re-validation; credentials and physical URLs never enter a snapshot.
type watchRoomSource struct {
	VirtualItemID        string
	VirtualMediaSourceID string
	ServerID             string
	OriginalItemID       string
	OriginalSourceID     string
	RuntimeTicks         int64
	ItemName             string
	MediaSourceName      string
}

// watchRoomTimeline is the authoritative paused/playing anchor. PositionTicks
// is the position at AnchorServerMs; while Playing the live position is derived
// from the monotonic elapsed time and clamped to the runtime.
type watchRoomTimeline struct {
	PositionTicks  int64
	Rate           float64
	Playing        bool
	AnchorServerMs int64
}

func (t watchRoomTimeline) positionAt(nowMs, runtimeTicks int64) int64 {
	position := t.PositionTicks
	if t.Playing && nowMs > t.AnchorServerMs {
		position += (nowMs - t.AnchorServerMs) * 10000 // ms → 100ns ticks at rate 1
	}
	return clampWatchRoomTicks(position, runtimeTicks)
}

// watchRoomPendingTransition is a scheduled Play/Pause/Seek. It is committed at
// AtServerMs for the same source epoch. Readiness changes withdraw gated
// transitions explicitly; unrelated membership revisions do not cancel a pause.
type watchRoomPendingTransition struct {
	Kind                string
	AtServerMs          int64
	TargetPositionTicks int64
	Revision            uint64
	SourceEpoch         uint64
}

// watchRoomMember is one joined participant. MemberID is a server-assigned
// opaque value; UserID/SessionDigest are never serialized.
type watchRoomMember struct {
	policy        watchRoomPolicy
	unknownSince  time.Time
	ID            string
	UserID        string
	SessionDigest string
	DisplayName   string
	Owner         bool
	Ready         bool
	AttemptID     string
	ReadyEpoch    uint64
	Connections   int
	JoinedOrder   int
	JoinedAtMs    int64
	LastSeenMs    int64
}

// watchRoomCommandRecord is the finite commandId idempotency entry.
type watchRoomCommandRecord struct {
	Fingerprint string
}

// watchRoom is one in-memory room. Its mutable fields are only touched under
// watchRoomStore.mu.
type watchRoom struct {
	id              string
	ownerMemberID   string
	revision        uint64
	sourceEpoch     uint64
	phase           string
	source          watchRoomSource
	timeline        watchRoomTimeline
	pending         *watchRoomPendingTransition
	members         map[string]*watchRoomMember
	memberOrder     int
	inviteDigest    [sha256.Size]byte
	inviteExpiresMs int64

	eventSeq       uint64
	oldestEventSeq uint64
	events         []watchRoomEvent
	subscribers    map[*watchRoomSubscriber]struct{}

	commands     map[string]watchRoomCommandRecord
	commandOrder []string

	createdAtMs      int64
	lastActivityMs   int64
	hostGraceUntilMs int64
	closed           bool
	closeReason      string
}

// watchRoomStore owns every room. byUser enforces "one room per account": a
// local account participates in at most one room, whether as host or guest.
type watchRoomStore struct {
	mu      sync.Mutex
	rooms   map[string]*watchRoom
	byUser  map[string]string
	clock   watchRoomClock
	enabled func() bool
	bootID  string

	closed bool
	stop   chan struct{}
	wg     sync.WaitGroup
}

func newWatchRoomStore(clock watchRoomClock, enabled func() bool) *watchRoomStore {
	store := newWatchRoomStoreWithClock(clock, enabled)
	store.wg.Add(1)
	go func() {
		defer store.wg.Done()
		ticker := time.NewTicker(watchRoomTickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-store.stop:
				return
			case <-ticker.C:
				store.reap()
			}
		}
	}()
	return store
}

// newWatchRoomStoreWithClock builds a store without its commit ticker, so tests
// can advance a fake clock and call reap() deterministically.
func newWatchRoomStoreWithClock(clock watchRoomClock, enabled func() bool) *watchRoomStore {
	if clock == nil {
		clock = systemWatchRoomClock{}
	}
	return &watchRoomStore{
		rooms:   map[string]*watchRoom{},
		byUser:  map[string]string{},
		clock:   clock,
		enabled: enabled,
		bootID:  randomHex(8),
		stop:    make(chan struct{}),
	}
}

func (s *watchRoomStore) isEnabled() bool {
	return s.enabled == nil || s.enabled()
}

// Close tears down every room, subscriber and the ticker. It is safe to call
// more than once and never blocks on a slow client: subscribers are closed, not
// written to.
func (s *watchRoomStore) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.stop)
	for id, room := range s.rooms {
		s.closeRoomLocked(room, "server-closed")
		delete(s.rooms, id)
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// BootID identifies this process incarnation so clients can tell a restarted
// server (all rooms gone) from a reconnected one.
func (s *watchRoomStore) BootID() string { return s.bootID }

func (s *watchRoomStore) nowMs() int64 { return s.clock.Now().UnixMilli() }

// Create fixes the room source and makes the requester the host. The caller has
// already validated grants, library visibility, parental policy and the exact
// physical source; this method only enforces capacity and the per-account rule.
func (s *watchRoomStore) Create(identity watchRoomIdentity, source watchRoomSource, positionTicks int64) (watchRoomCreateResult, error) {
	if !s.isEnabled() {
		return watchRoomCreateResult{}, errWatchRoomDisabled
	}
	if identity.UserID == "" || identity.SessionDigest == "" {
		return watchRoomCreateResult{}, errWatchRoomNotFound
	}
	if source.VirtualItemID == "" || source.VirtualMediaSourceID == "" || source.ServerID == "" ||
		source.OriginalItemID == "" || source.OriginalSourceID == "" || source.RuntimeTicks <= 0 {
		return watchRoomCreateResult{}, errWatchRoomSourceInvalid
	}
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return watchRoomCreateResult{}, errWatchRoomCapacity
	}
	s.reapLocked(nowMs)
	if len(s.rooms) >= watchRoomMaxRooms {
		return watchRoomCreateResult{}, errWatchRoomCapacity
	}
	if s.byUser[identity.UserID] != "" {
		return watchRoomCreateResult{}, errWatchRoomAlreadyInRoom
	}
	invite := randomHex(16)
	room := &watchRoom{
		id:              "wr_" + randomHex(12),
		revision:        1,
		sourceEpoch:     1,
		phase:           "waiting",
		source:          source,
		timeline:        watchRoomTimeline{PositionTicks: clampWatchRoomTicks(positionTicks, source.RuntimeTicks), Rate: watchRoomRate, AnchorServerMs: nowMs},
		members:         map[string]*watchRoomMember{},
		inviteDigest:    sha256.Sum256([]byte(invite)),
		inviteExpiresMs: nowMs + watchRoomInviteTTL.Milliseconds(),
		subscribers:     map[*watchRoomSubscriber]struct{}{},
		commands:        map[string]watchRoomCommandRecord{},
		createdAtMs:     nowMs,
		lastActivityMs:  nowMs,
	}
	host := &watchRoomMember{
		ID:            "wm_" + randomHex(12),
		UserID:        identity.UserID,
		SessionDigest: identity.SessionDigest,
		policy:        identity.policy,
		DisplayName:   safeWatchRoomName(identity.DisplayName),
		Owner:         true,
		JoinedOrder:   room.memberOrder,
		JoinedAtMs:    nowMs,
		LastSeenMs:    nowMs,
	}
	room.memberOrder++
	room.members[host.ID] = host
	room.ownerMemberID = host.ID
	s.rooms[room.id] = room
	s.byUser[identity.UserID] = room.id
	s.publishLocked(room, watchRoomEventMember, map[string]any{"member": room.memberDTO(host)})
	return watchRoomCreateResult{
		RoomID:            room.id,
		BootID:            s.bootID,
		MemberID:          host.ID,
		Invite:            invite,
		InviteExpiresAtMs: room.inviteExpiresMs,
		Snapshot:          room.snapshot(s.bootID, nowMs),
	}, nil
}

// Join consumes the invite for an already authenticated account. Repeating the
// same local session returns the same member (idempotent rejoin) and does not
// consume a seat; a second session of the same account is rejected by the
// one-room-per-account rule.
func (s *watchRoomStore) Join(roomID, invite string, identity watchRoomIdentity, expectedSourceEpoch uint64) (watchRoomJoinResult, error) {
	if !s.isEnabled() {
		return watchRoomJoinResult{}, errWatchRoomDisabled
	}
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return watchRoomJoinResult{}, errWatchRoomNotFound
	}
	room := s.rooms[roomID]
	if room == nil || room.closed {
		return watchRoomJoinResult{}, errWatchRoomNotFound
	}
	if invite == "" || !s.inviteMatches(room, invite) || nowMs > room.inviteExpiresMs {
		return watchRoomJoinResult{}, errWatchRoomInviteInvalid
	}
	if expectedSourceEpoch != 0 && expectedSourceEpoch != room.sourceEpoch {
		// The caller inspected the frozen source before its upstream
		// permission reads; a source that changed meanwhile must be re-checked.
		return watchRoomJoinResult{}, errWatchRoomStaleSource
	}
	if member := room.memberForSession(identity); member != nil {
		member.LastSeenMs = nowMs
		s.revalidateGateLocked(room, nowMs)
		room.lastActivityMs = nowMs
		return watchRoomJoinResult{RoomID: room.id, MemberID: member.ID, Snapshot: room.snapshot(s.bootID, nowMs)}, nil
	}
	if s.byUser[identity.UserID] != "" {
		return watchRoomJoinResult{}, errWatchRoomAlreadyInRoom
	}
	if len(room.members) >= watchRoomMaxMembers {
		return watchRoomJoinResult{}, errWatchRoomMemberCapacity
	}
	member := &watchRoomMember{
		ID:            "wm_" + randomHex(12),
		UserID:        identity.UserID,
		SessionDigest: identity.SessionDigest,
		policy:        identity.policy,
		DisplayName:   safeWatchRoomName(identity.DisplayName),
		JoinedOrder:   room.memberOrder,
		JoinedAtMs:    nowMs,
		LastSeenMs:    nowMs,
	}
	room.memberOrder++
	room.members[member.ID] = member
	s.byUser[identity.UserID] = room.id
	room.revision++
	room.lastActivityMs = nowMs
	s.revalidateGateLocked(room, nowMs)
	s.publishLocked(room, watchRoomEventMember, map[string]any{"member": room.memberDTO(member)})
	return watchRoomJoinResult{RoomID: room.id, MemberID: member.ID, Snapshot: room.snapshot(s.bootID, nowMs)}, nil
}

func (s *watchRoomStore) inviteMatches(room *watchRoom, invite string) bool {
	sum := sha256.Sum256([]byte(invite))
	return subtle.ConstantTimeCompare(sum[:], room.inviteDigest[:]) == 1
}

// watchRoomJoinContext is the pre-authorization view of a room a joining
// account must re-validate against its own grants (same source, hidden library,
// parental policy) before it consumes a seat.
type watchRoomJoinContext struct {
	SourceEpoch   uint64
	Source        watchRoomSource
	AlreadyMember bool
}

// JoinContext validates the invite and exposes the frozen source without adding
// a member. The caller re-checks its own permissions afterwards and commits with
// Join(expectedSourceEpoch) so a source change in between is rejected.
func (s *watchRoomStore) JoinContext(roomID, invite string, identity watchRoomIdentity) (watchRoomJoinContext, error) {
	if !s.isEnabled() {
		return watchRoomJoinContext{}, errWatchRoomDisabled
	}
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.rooms[roomID]
	if room == nil || room.closed {
		return watchRoomJoinContext{}, errWatchRoomNotFound
	}
	if invite == "" || !s.inviteMatches(room, invite) || nowMs > room.inviteExpiresMs {
		return watchRoomJoinContext{}, errWatchRoomInviteInvalid
	}
	return watchRoomJoinContext{
		SourceEpoch:   room.sourceEpoch,
		Source:        room.source,
		AlreadyMember: room.memberForSession(identity) != nil,
	}, nil
}

// Snapshot returns the current room view for one member. Any other identity
// (non-member, other account, other session) sees only "not found": a room's
// state is never echoed to an unauthenticated participant.
func (s *watchRoomStore) Snapshot(roomID string, identity watchRoomIdentity) (watchRoomSnapshot, error) {
	if !s.isEnabled() {
		return watchRoomSnapshot{}, errWatchRoomDisabled
	}
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.rooms[roomID]
	if room == nil || room.closed {
		return watchRoomSnapshot{}, errWatchRoomNotFound
	}
	if room.memberForSession(identity) == nil {
		return watchRoomSnapshot{}, errWatchRoomNotFound
	}
	return room.snapshot(s.bootID, nowMs), nil
}

// Source returns the frozen media identity of a room to one of its members.
// The SSE handler uses it for the periodic re-check of the member's live
// server grant plus the frozen item's hidden-library and parental visibility;
// the returned value carries physical ids but is never serialized.
func (s *watchRoomStore) Source(roomID string, identity watchRoomIdentity) (watchRoomSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, _, err := s.memberRoomLocked(roomID, identity)
	if err != nil {
		return watchRoomSource{}, err
	}
	return room.source, nil
}

// watchRoomReadyContext is the room-side data a Ready request must validate
// against. The caller captures it before any permission IO, then commits with
// the captured SourceEpoch so a source change in between is rejected.
type watchRoomReadyContext struct {
	SourceEpoch uint64
	Source      watchRoomSource
}

// ReadyContext resolves the frozen source of a room for one member.
func (s *watchRoomStore) ReadyContext(roomID string, identity watchRoomIdentity) (watchRoomReadyContext, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, _, err := s.memberRoomLocked(roomID, identity)
	if err != nil {
		return watchRoomReadyContext{}, err
	}
	return watchRoomReadyContext{SourceEpoch: room.sourceEpoch, Source: room.source}, nil
}

// SetReady records the member's own strict-attempt readiness for the current
// source epoch. The caller has already validated that the attempt belongs to the
// member and matches the frozen source; this method only enforces the epoch
// guard and the all-online-ready gate. A false value is always accepted (it can
// only make the room safer).
func (s *watchRoomStore) SetReady(roomID string, identity watchRoomIdentity, sourceEpoch uint64, attemptID string, ready bool) (watchRoomSnapshot, error) {
	if !s.isEnabled() {
		return watchRoomSnapshot{}, errWatchRoomDisabled
	}
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	room, member, err := s.memberRoomLocked(roomID, identity)
	if err != nil {
		return watchRoomSnapshot{}, err
	}
	if sourceEpoch != room.sourceEpoch {
		return watchRoomSnapshot{}, errWatchRoomStaleSource
	}
	if ready && attemptID == "" {
		return watchRoomSnapshot{}, errWatchRoomSourceInvalid
	}
	member.LastSeenMs = nowMs
	room.lastActivityMs = nowMs
	if member.Ready == ready && (attemptID == "" || member.AttemptID == attemptID) {
		s.revalidateGateLocked(room, nowMs)
		return room.snapshot(s.bootID, nowMs), nil
	}
	if ready && !member.Ready {
		member.Ready = true
		member.AttemptID = attemptID
		member.ReadyEpoch = sourceEpoch
		room.revision++
	} else if !ready && member.Ready {
		member.Ready = false
		member.AttemptID = ""
		member.ReadyEpoch = 0
		room.revision++
	}
	s.revalidateGateLocked(room, nowMs)
	s.maybeSchedulePlayLocked(room, nowMs)
	s.publishLocked(room, watchRoomEventMember, map[string]any{"member": room.memberDTO(member)})
	return room.snapshot(s.bootID, nowMs), nil
}

// Command applies a host Play/Pause/Seek atomically against expectedRevision.
// The (commandId, content) pair is idempotent inside the finite cache window: the
// same pair returns the same result without a new revision, a different content
// for the same id is a conflict, and a stale expectedRevision is rejected.
func (s *watchRoomStore) Command(roomID string, identity watchRoomIdentity, expectedRevision uint64, commandID, action string, positionTicks int64) (watchRoomSnapshot, error) {
	if !s.isEnabled() {
		return watchRoomSnapshot{}, errWatchRoomDisabled
	}
	if commandID == "" {
		return watchRoomSnapshot{}, errWatchRoomSourceInvalid
	}
	fingerprint := action + ":" + int64ToString(clampWatchRoomTicks(positionTicks, watchRoomMaxRuntimeTicks))
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	room, member, err := s.memberRoomLocked(roomID, identity)
	if err != nil {
		return watchRoomSnapshot{}, err
	}
	member.LastSeenMs = nowMs
	room.lastActivityMs = nowMs
	s.revalidateGateLocked(room, nowMs)
	if !member.Owner {
		return watchRoomSnapshot{}, errWatchRoomHostOnly
	}
	if record, ok := room.commands[commandID]; ok {
		if record.Fingerprint != fingerprint {
			return watchRoomSnapshot{}, errWatchRoomCommandConflict
		}
		return room.snapshot(s.bootID, nowMs), nil
	}
	if expectedRevision != room.revision {
		return watchRoomSnapshot{}, errWatchRoomStaleRevision
	}
	switch action {
	case "play":
		err = s.commandPlayLocked(room, nowMs)
	case "pause":
		err = s.commandPauseLocked(room, nowMs)
	case "seek":
		err = s.commandSeekLocked(room, nowMs, clampWatchRoomTicks(positionTicks, room.source.RuntimeTicks))
	default:
		return watchRoomSnapshot{}, errWatchRoomSourceInvalid
	}
	if err != nil {
		return watchRoomSnapshot{}, err
	}
	room.commands[commandID] = watchRoomCommandRecord{Fingerprint: fingerprint}
	room.commandOrder = append(room.commandOrder, commandID)
	for len(room.commandOrder) > watchRoomCommandCache {
		oldest := room.commandOrder[0]
		room.commandOrder = room.commandOrder[1:]
		delete(room.commands, oldest)
	}
	s.publishLocked(room, watchRoomEventTransition, map[string]any{"transition": room.pendingDTO()})
	return room.snapshot(s.bootID, nowMs), nil
}

func (s *watchRoomStore) commandPlayLocked(room *watchRoom, nowMs int64) error {
	if room.phase == "playing" || (room.pending != nil && room.pending.Kind == "play") {
		return nil // already playing or already scheduled: an idempotent no-op
	}
	if !s.allOnlineReadyLocked(room, nowMs) {
		return errWatchRoomMemberNotReady
	}
	s.scheduleLocked(room, "play", nowMs+watchRoomPlayLeadMs, room.timeline.positionAt(nowMs, room.source.RuntimeTicks))
	return nil
}

// Pause is a safety action: a host may always stop the room even while another
// member is still buffering, so it is not gated on readiness.
func (s *watchRoomStore) commandPauseLocked(room *watchRoom, nowMs int64) error {
	if !room.timeline.Playing && (room.pending == nil || room.pending.Kind == "pause") {
		return nil
	}
	at := nowMs + watchRoomPauseLeadMs
	s.scheduleLocked(room, "pause", at, room.timeline.positionAt(at, room.source.RuntimeTicks))
	return nil
}

func (s *watchRoomStore) commandSeekLocked(room *watchRoom, nowMs, target int64) error {
	// A waiting room has no engine playing yet: the seek only moves the paused
	// anchor, which is safe for everyone. A paused room needs every online
	// member to be loaded, otherwise the members would be split between two
	// positions when playback resumes.
	if room.phase != "playing" {
		if room.phase == "paused" && !s.allOnlineReadyLocked(room, nowMs) {
			return errWatchRoomMemberNotReady
		}
		room.timeline = watchRoomTimeline{PositionTicks: target, Rate: watchRoomRate, Playing: false, AnchorServerMs: nowMs}
		room.pending = nil
		room.revision++
		return nil
	}
	if !s.allOnlineReadyLocked(room, nowMs) {
		return errWatchRoomMemberNotReady
	}
	s.scheduleLocked(room, "seek", nowMs+watchRoomSeekLeadMs, target)
	return nil
}

// maybeSchedulePlayLocked auto-arms the Play transition once every online member
// reports ready in a waiting/paused room (ticket I1.4). The host can still issue
// an explicit Play; this path keeps the common case from needing one.
func (s *watchRoomStore) maybeSchedulePlayLocked(room *watchRoom, nowMs int64) {
	if room.pending != nil || room.phase == "playing" || !s.allOnlineReadyLocked(room, nowMs) {
		return
	}
	s.scheduleLocked(room, "play", nowMs+watchRoomPlayLeadMs, room.timeline.positionAt(nowMs, room.source.RuntimeTicks))
	s.publishLocked(room, watchRoomEventTransition, map[string]any{"transition": room.pendingDTO()})
}

func (s *watchRoomStore) scheduleLocked(room *watchRoom, kind string, atMs, target int64) {
	room.pending = &watchRoomPendingTransition{
		Kind:                kind,
		AtServerMs:          atMs,
		TargetPositionTicks: target,
		Revision:            room.revision + 1,
		SourceEpoch:         room.sourceEpoch,
	}
	room.revision++
}

// revalidateGateLocked runs after a membership/readiness change: a booked
// transition whose readiness gate no longer holds is withdrawn with a new
// revision instead of firing against a changed room.
func (s *watchRoomStore) revalidateGateLocked(room *watchRoom, nowMs int64) {
	if room.pending == nil || room.pending.Kind == "pause" {
		return // pause has no readiness gate
	}
	if s.allOnlineReadyLocked(room, nowMs) {
		return
	}
	room.pending = nil
	room.revision++
}

// allOnlineReadyLocked is the readiness gate: every member that is currently
// connected (SSE) or acted within the online window must be ready for the
// current source epoch.
func (s *watchRoomStore) allOnlineReadyLocked(room *watchRoom, nowMs int64) bool {
	for _, member := range room.members {
		if !s.memberOnlineLocked(member, nowMs) {
			continue
		}
		if !member.Ready || member.ReadyEpoch != room.sourceEpoch {
			return false
		}
	}
	return true
}

func (s *watchRoomStore) memberOnlineLocked(member *watchRoomMember, nowMs int64) bool {
	if member.Connections > 0 {
		return true
	}
	return nowMs-member.LastSeenMs <= watchRoomOnlineWindow.Milliseconds()
}

// RemoveMember implements the unified leave path: it removes the member, frees
// the account's room slot, re-validates any booked transition and closes the
// room when the host leaves.
func (s *watchRoomStore) RemoveMember(roomID string, identity watchRoomIdentity) error {
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	room, member, err := s.memberRoomLocked(roomID, identity)
	if err != nil {
		return err
	}
	s.removeMemberLocked(room, member, "left", nowMs)
	return nil
}

// CloseRoom is the host's explicit room termination. It is idempotent from the
// host side and never reveals whether the room exists to another account.
func (s *watchRoomStore) CloseRoom(roomID string, identity watchRoomIdentity) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, member, err := s.memberRoomLocked(roomID, identity)
	if err != nil {
		return err
	}
	if !member.Owner {
		return errWatchRoomHostOnly
	}
	s.closeRoomLocked(room, "closed-by-host")
	return nil
}

func (s *watchRoomStore) memberRoomLocked(roomID string, identity watchRoomIdentity) (*watchRoom, *watchRoomMember, error) {
	room := s.rooms[roomID]
	if room == nil || room.closed {
		return nil, nil, errWatchRoomNotFound
	}
	if identity.UserID == "" {
		return nil, nil, errWatchRoomNotFound
	}
	member := room.memberForSession(identity)
	if member == nil {
		return nil, nil, errWatchRoomNotFound
	}
	return room, member, nil
}

func (r *watchRoom) memberForSession(identity watchRoomIdentity) *watchRoomMember {
	if identity.UserID == "" || identity.SessionDigest == "" {
		return nil
	}
	for _, member := range r.members {
		if member.UserID != identity.UserID {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(member.SessionDigest), []byte(identity.SessionDigest)) == 1 {
			return member
		}
	}
	return nil
}

func (s *watchRoomStore) removeMemberLocked(room *watchRoom, member *watchRoomMember, reason string, nowMs int64) {
	delete(room.members, member.ID)
	if s.byUser[member.UserID] == room.id {
		delete(s.byUser, member.UserID)
	}
	for sub := range room.subscribers {
		if sub.memberID == member.ID {
			s.dropSubscriberLocked(room, sub)
		}
	}
	room.revision++
	room.lastActivityMs = nowMs
	s.revalidateGateLocked(room, nowMs)
	s.publishLocked(room, watchRoomEventMember, map[string]any{"member": nil, "removedMemberId": member.ID, "reason": reason})
	// A host's explicit leave ends the room; a non-host leave only ends it when
	// nobody is left to watch.
	if member.Owner || len(room.members) == 0 {
		s.closeRoomLocked(room, "owner-left")
	}
}

// pauseForHostLossLocked freezes the room at the last authoritative position.
// It is deliberately not a scheduled transition: the anchor is already the
// authoritative pause point, so the room can commit it immediately.
func (s *watchRoomStore) pauseForHostLossLocked(room *watchRoom, nowMs int64) {
	room.timeline = watchRoomTimeline{
		PositionTicks:  room.timeline.positionAt(nowMs, room.source.RuntimeTicks),
		Rate:           watchRoomRate,
		Playing:        false,
		AnchorServerMs: nowMs,
	}
	room.pending = nil
	room.phase = "paused"
	room.hostGraceUntilMs = nowMs + watchRoomHostGrace.Milliseconds()
	room.revision++
	s.publishLocked(room, watchRoomEventTransition, map[string]any{"transition": nil, "reason": "host-disconnected"})
}

// CloseRoom cascade shared by host leave, timeout and App.Close.
func (s *watchRoomStore) closeRoomLocked(room *watchRoom, reason string) {
	if room.closed {
		return
	}
	room.closed = true
	room.closeReason = reason
	room.phase = "closed"
	room.revision++
	room.pending = nil
	if host := room.members[room.ownerMemberID]; host != nil && s.byUser[host.UserID] == room.id {
		delete(s.byUser, host.UserID)
	}
	for _, member := range room.members {
		if s.byUser[member.UserID] == room.id {
			delete(s.byUser, member.UserID)
		}
	}
	s.publishLocked(room, watchRoomEventClosed, map[string]any{"reason": reason})
	for sub := range room.subscribers {
		s.dropSubscriberLocked(room, sub)
	}
	if s.rooms[room.id] == room {
		delete(s.rooms, room.id)
	}
}

// reap commits due transitions and expires the host grace / idle members. The
// production store runs it on a ticker; tests call it after advancing the fake
// clock.
func (s *watchRoomStore) reap() {
	if !s.isEnabled() {
		s.mu.Lock()
		for _, room := range s.rooms {
			s.closeRoomLocked(room, "disabled")
		}
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reapLocked(s.nowMs())
}

func (s *watchRoomStore) reapLocked(nowMs int64) {
	for _, room := range s.rooms {
		s.reapRoomLocked(room, nowMs)
	}
}

func (s *watchRoomStore) reapRoomLocked(room *watchRoom, nowMs int64) {
	if room.closed {
		return
	}
	if room.hostGraceUntilMs > 0 && nowMs >= room.hostGraceUntilMs {
		host := room.members[room.ownerMemberID]
		if host == nil || host.Connections == 0 {
			s.closeRoomLocked(room, "host-grace-expired")
			return
		}
		room.hostGraceUntilMs = 0
	}
	for _, member := range room.members {
		if member.accessExpired(nowMs) {
			s.removeMemberLocked(room, member, "access-expired", nowMs)
			if room.closed {
				return
			}
		}
	}
	if room.pending != nil && nowMs >= room.pending.AtServerMs {
		if room.pending.SourceEpoch == room.sourceEpoch {
			s.commitTransitionLocked(room, nowMs)
		} else {
			room.pending = nil
			room.revision++
			s.publishLocked(room, watchRoomEventTransition, map[string]any{"transition": nil, "reason": "superseded"})
		}
	}
	for _, member := range room.members {
		if member.Connections > 0 || member.Owner {
			continue
		}
		if nowMs-member.LastSeenMs > watchRoomMemberIdleTTL.Milliseconds() {
			s.removeMemberLocked(room, member, "idle-timeout", nowMs)
			return
		}
	}
	if len(room.subscribers) == 0 && nowMs-room.lastActivityMs > watchRoomIdleTTL.Milliseconds() {
		s.closeRoomLocked(room, "idle-timeout")
	}
}

func (s *watchRoomStore) commitTransitionLocked(room *watchRoom, nowMs int64) {
	pending := room.pending
	room.pending = nil
	switch pending.Kind {
	case "play":
		room.timeline = watchRoomTimeline{PositionTicks: clampWatchRoomTicks(pending.TargetPositionTicks, room.source.RuntimeTicks), Rate: watchRoomRate, Playing: true, AnchorServerMs: nowMs}
		room.phase = "playing"
	case "pause":
		room.timeline = watchRoomTimeline{PositionTicks: clampWatchRoomTicks(pending.TargetPositionTicks, room.source.RuntimeTicks), Rate: watchRoomRate, Playing: false, AnchorServerMs: nowMs}
		room.phase = "paused"
	case "seek":
		room.timeline = watchRoomTimeline{PositionTicks: clampWatchRoomTicks(pending.TargetPositionTicks, room.source.RuntimeTicks), Rate: watchRoomRate, Playing: room.timeline.Playing, AnchorServerMs: nowMs}
		if !room.timeline.Playing && room.phase == "playing" {
			room.phase = "paused"
		}
	default:
		return
	}
	room.revision++
	s.publishLocked(room, watchRoomEventTransition, map[string]any{"transition": nil, "committed": map[string]any{
		"kind":           pending.Kind,
		"atServerTimeMs": pending.AtServerMs,
		"positionTicks":  room.timeline.PositionTicks,
	}})
}

// relockSource fixes a new frozen source and invalidates every readiness of the
// previous source epoch. The MVP creates a room with one source; this method is
// the explicit seam a later "change version / next episode" feature (K18) and
// the stale-source tests use, and it is not exposed as an HTTP route yet.
func (s *watchRoomStore) relockSource(roomID string, identity watchRoomIdentity, source watchRoomSource) (watchRoomSnapshot, error) {
	if source.VirtualItemID == "" || source.VirtualMediaSourceID == "" || source.ServerID == "" ||
		source.OriginalItemID == "" || source.OriginalSourceID == "" || source.RuntimeTicks <= 0 {
		return watchRoomSnapshot{}, errWatchRoomSourceInvalid
	}
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	room, member, err := s.memberRoomLocked(roomID, identity)
	if err != nil {
		return watchRoomSnapshot{}, err
	}
	if !member.Owner {
		return watchRoomSnapshot{}, errWatchRoomHostOnly
	}
	room.source = source
	room.sourceEpoch++
	room.pending = nil
	room.phase = "waiting"
	room.timeline = watchRoomTimeline{PositionTicks: 0, Rate: watchRoomRate, AnchorServerMs: nowMs}
	for _, other := range room.members {
		other.Ready = false
		other.AttemptID = ""
		other.ReadyEpoch = 0
	}
	room.revision++
	s.publishLocked(room, watchRoomEventSnapshot, nil)
	return room.snapshot(s.bootID, nowMs), nil
}
