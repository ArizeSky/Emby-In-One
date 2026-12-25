package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Playback handoff store (plan §A1).
//
// A handoff ticket is the short-lived bearer secret behind one external-player
// URL. It is minted once for a single, already frozen playback source, handed to
// the client only in the first 201 response and stored here by digest together
// with the local session that negotiated it. The plaintext ticket never leaves
// this file after issuance and never reaches the log, an error or another route.
//
// The ticket owns two lifetimes that are deliberately separate from the
// PlaybackInfo negotiation attempt behind it:
//
//	pending  -> the link was issued but no media was read; it expires after
//	            playbackHandoffPendingTTL so an unused URL cannot stay valid.
//	active   -> the first real media GET activated it; it stays valid for
//	            playbackHandoffActiveIdle after the last read, capped by the
//	            absolute playbackHandoffAbsoluteTTL deadline.
//	terminal -> retired/failed; it is identifiable for one terminal TTL so a
//	            matching request can report "retired" instead of "unknown".
//
// An expired non-terminal ticket is retained for playbackHandoffTombstoneTTL
// after its deadline. That retention is what lets a matched-but-stale request
// answer 410 (the ticket is recognizable but dead) instead of 401 (nothing
// matches), which is the difference the plan requires.
//
// Explicit revocation uses a second opaque value, the LinkID, that is returned
// in the 201 body and indexed separately from the handoff id in MediaPath. Only
// the local session that issued the link may retire it, and a revoked link keeps
// its terminal tombstone for playbackHandoffTerminalTTL so a repeated revoke is
// a 204 instead of an unknown 404 during the short recognition window.
const (
	playbackHandoffPrefix     = "eio_handoff_v1_"
	playbackHandoffTokenBytes = 24
	playbackHandoffTokenHex   = playbackHandoffTokenBytes * 2
	playbackHandoffIDBytes    = 16
	playbackHandoffIDRetries  = 8
	// playbackHandoffDigestVersion domain-separates the stored digest and binds
	// it to the exact route identity (id + filename), so a ticket captured from
	// one link cannot address another.
	playbackHandoffDigestVersion = "v1"
	// The handoff store is narrower than the identity store it depends on: one
	// user can only hold a handful of links, and each link owns one binding.
	playbackHandoffMaxEntries = 1024
	playbackHandoffMaxPerUser = 8
	// A single link may serve several range requests concurrently, but not an
	// unbounded number of them.
	playbackHandoffMaxLeasesPerTicket = 4
	playbackHandoffPendingTTL         = playbackIdentityPendingTTL
	playbackHandoffActiveIdle         = playbackIdentityActiveIdle
	playbackHandoffAbsoluteTTL        = 8 * time.Hour
	playbackHandoffTerminalTTL        = playbackIdentityTerminalTTL
	playbackHandoffTombstoneTTL       = playbackIdentityTerminalTTL
)

// Handoff ticket lifecycle errors. They are distinct because the HTTP mapping
// differs: a missing/wrong/retired ticket is a credential failure (401), while a
// matched but expired one is an explicit 410.
var (
	ErrHandoffTicketInvalid = errors.New("playback handoff: ticket invalid")
	ErrHandoffTicketExpired = errors.New("playback handoff: ticket expired")
	ErrHandoffTicketRetired = errors.New("playback handoff: ticket retired")
	ErrHandoffTicketBusy    = errors.New("playback handoff: ticket read limit")
	ErrHandoffCapacity      = errors.New("playback handoff: capacity exhausted")
)

// playbackHandoffState is the ticket lifecycle. Terminal states are final.
type playbackHandoffState uint8

const (
	playbackHandoffPending playbackHandoffState = iota
	playbackHandoffActive
	playbackHandoffRetired
	playbackHandoffFailed
)

func (s playbackHandoffState) terminal() bool {
	return s == playbackHandoffRetired || s == playbackHandoffFailed
}

// playbackHandoffTicket is the one-time issuance result. Token is the plaintext
// bearer secret: it is returned to the caller once and only its digest is kept.
// LinkID is a second, independent opaque random value that is only ever a
// revocation handle: it never authorizes a media read and is not part of
// MediaPath, so revoking one link does not require handing the ticket secret to
// the revoke route.
type playbackHandoffTicket struct {
	HandoffID string
	LinkID    string
	Filename  string
	Token     string
}

// playbackHandoffIssueRequest freezes everything one external link needs. The
// resource URL and its provenance are the already validated direct-play target;
// they are restored for every later media request instead of the client ever
// addressing the upstream itself.
type playbackHandoffIssueRequest struct {
	Owner          playbackIdentityOwner
	ParentToken    string
	UserID         string
	ServerID       string
	VirtualItemID  string
	OriginalItemID string
	SourceID       string
	DeclaredItemID string
	AttemptID      string
	Filename       string
	ResourceURL    string
	Provenance     *resourceQueryProvenance
}

func (req playbackHandoffIssueRequest) validate() error {
	switch {
	case req.AttemptID == "":
		return fmt.Errorf("%w: missing attempt", ErrHandoffTicketInvalid)
	case req.Owner.UserID == "" || req.Owner.SessionDigest == "":
		return fmt.Errorf("%w: missing owner session", ErrHandoffTicketInvalid)
	case req.ParentToken == "":
		return fmt.Errorf("%w: missing parent session", ErrHandoffTicketInvalid)
	case req.UserID == "" || req.UserID != req.Owner.UserID:
		return fmt.Errorf("%w: owner mismatch", ErrHandoffTicketInvalid)
	case req.ServerID == "":
		return fmt.Errorf("%w: missing server", ErrHandoffTicketInvalid)
	case req.VirtualItemID == "":
		return fmt.Errorf("%w: missing item", ErrHandoffTicketInvalid)
	case req.OriginalItemID == "":
		return fmt.Errorf("%w: missing original item", ErrHandoffTicketInvalid)
	case req.SourceID == "":
		return fmt.Errorf("%w: missing media source", ErrHandoffTicketInvalid)
	case !validPlaybackHandoffFilename(req.Filename):
		return fmt.Errorf("%w: invalid filename", ErrHandoffTicketInvalid)
	case req.ResourceURL == "":
		return fmt.Errorf("%w: missing resource url", ErrHandoffTicketInvalid)
	default:
		return nil
	}
}

// playbackHandoffEntry is one issued ticket. ParentToken is kept in memory only,
// like the strict playback capability's parent session, because every read has to
// revalidate the live local session and its grants. It is never logged, echoed or
// persisted.
type playbackHandoffEntry struct {
	handoffID string
	// linkID is the client-visible revocation handle; see playbackHandoffTicket.
	linkID   string
	filename string
	digest   string

	attemptID string
	owner     playbackIdentityOwner

	parentToken    string
	userID         string
	serverID       string
	virtualItemID  string
	originalItemID string
	sourceID       string
	declaredItemID string
	resourceURL    string
	provenance     *resourceQueryProvenance

	state          playbackHandoffState
	createdAt      time.Time
	lastUsedAt     time.Time
	stateChangedAt time.Time

	// leases counts in-flight media GET references. An expired leased ticket is
	// kept until release but can no longer be resolved: a deadline never moves.
	leases int

	// attemptReleased records that the PlaybackInfo attempt behind this ticket
	// has already been failed, so cleanup reports it exactly once.
	attemptReleased bool
}

func (e *playbackHandoffEntry) snapshot() playbackHandoffEntry {
	cloned := *e
	return cloned
}

// playbackHandoffStore is a bounded, mutex-protected, memory-only store: a
// restart invalidates every external link and the client asks for a new one.
type playbackHandoffStore struct {
	mu        sync.Mutex
	byDigest  map[string]*playbackHandoffEntry
	byID      map[string]string
	byLink    map[string]string
	byAttempt map[string]string
	perUser   map[string]int
	// probes bounds HEAD probes per ticket: a HEAD never activates or renews the
	// ticket, so without a limit a client could keep the media route busy (and the
	// upstream reachable) indefinitely with cheap requests (review 04/P3-6).
	probes map[string]*handoffProbeWindow

	maxEntries       int
	maxPerUser       int
	maxLeasesPerItem int

	pendingTTL   time.Duration
	activeIdle   time.Duration
	absoluteTTL  time.Duration
	terminalTTL  time.Duration
	tombstoneTTL time.Duration

	now      func() time.Time
	newID    func() string
	newToken func() string
}

func newPlaybackHandoffStore() *playbackHandoffStore {
	return newPlaybackHandoffStoreWithClock(time.Now)
}

// newPlaybackHandoffStoreWithClock lets tests advance ticket lifetimes.
func newPlaybackHandoffStoreWithClock(now func() time.Time) *playbackHandoffStore {
	if now == nil {
		now = time.Now
	}
	return &playbackHandoffStore{
		byDigest:         map[string]*playbackHandoffEntry{},
		byID:             map[string]string{},
		byLink:           map[string]string{},
		byAttempt:        map[string]string{},
		perUser:          map[string]int{},
		probes:           map[string]*handoffProbeWindow{},
		maxEntries:       playbackHandoffMaxEntries,
		maxPerUser:       playbackHandoffMaxPerUser,
		maxLeasesPerItem: playbackHandoffMaxLeasesPerTicket,
		pendingTTL:       playbackHandoffPendingTTL,
		activeIdle:       playbackHandoffActiveIdle,
		absoluteTTL:      playbackHandoffAbsoluteTTL,
		terminalTTL:      playbackHandoffTerminalTTL,
		tombstoneTTL:     playbackHandoffTombstoneTTL,
		now:              now,
		newID:            func() string { return randomHex(playbackHandoffIDBytes) },
		newToken:         func() string { return playbackHandoffPrefix + randomHex(playbackHandoffTokenBytes) },
	}
}

// isPlaybackHandoffToken reports whether token is syntactically a handoff ticket.
// It is deliberately cheap and value-independent: it only routes a request away
// from every other credential interpretation, never authorizes it.
func isPlaybackHandoffToken(token string) bool {
	if !strings.HasPrefix(token, playbackHandoffPrefix) {
		return false
	}
	if len(token) != len(playbackHandoffPrefix)+playbackHandoffTokenHex {
		return false
	}
	for i := len(playbackHandoffPrefix); i < len(token); i++ {
		c := token[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// playbackHandoffDigest binds a ticket to exactly one route identity: the handoff
// ID, the fixed filename and the bearer secret. Presenting the correct ticket for
// another id or filename therefore computes a different digest and matches
// nothing.
func playbackHandoffDigest(handoffID, filename, token string) string {
	sum := sha256.Sum256([]byte(playbackHandoffDigestVersion + "\x00" + handoffID + "\x00" + filename + "\x00" + token))
	return hex.EncodeToString(sum[:])
}

// validPlaybackHandoffFilename accepts the frozen client-visible shape
// "video.<ext>" with the same extension vocabulary as the existing stream routes.
func validPlaybackHandoffFilename(name string) bool {
	if !strings.HasPrefix(name, "video.") {
		return false
	}
	ext := strings.TrimPrefix(name, "video.")
	return sanitizeStreamExtension(ext) != "" && ext == sanitizeStreamExtension(ext)
}

func validPlaybackHandoffID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// issue mints one ticket for an already frozen single-source attempt. A capacity
// failure is retryable and must fail the handoff instead of publishing a link
// nothing can resolve.
func (s *playbackHandoffStore) issue(req playbackHandoffIssueRequest) (playbackHandoffTicket, error) {
	if err := req.validate(); err != nil {
		return playbackHandoffTicket{}, err
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	if len(s.byDigest) >= s.maxEntries {
		return playbackHandoffTicket{}, fmt.Errorf("%w: global limit", ErrHandoffCapacity)
	}
	if s.perUser[req.UserID] >= s.maxPerUser {
		return playbackHandoffTicket{}, fmt.Errorf("%w: per-user limit", ErrHandoffCapacity)
	}
	var handoffID, linkID, token, digest string
	for attempt := 0; attempt < playbackHandoffIDRetries; attempt++ {
		candidate := s.newID()
		if !validPlaybackHandoffID(candidate) || s.byID[candidate] != "" || s.byLink[candidate] != "" {
			continue
		}
		// The revocation handle is a separate random value: it must not collide
		// with any handoff id or link id already handed out.
		candidateLink := s.newID()
		if !validPlaybackHandoffID(candidateLink) || candidateLink == candidate ||
			s.byID[candidateLink] != "" || s.byLink[candidateLink] != "" {
			continue
		}
		candidateToken := s.newToken()
		if !isPlaybackHandoffToken(candidateToken) {
			continue
		}
		candidateDigest := playbackHandoffDigest(candidate, req.Filename, candidateToken)
		if s.byDigest[candidateDigest] != nil {
			continue
		}
		handoffID, linkID, token, digest = candidate, candidateLink, candidateToken, candidateDigest
		break
	}
	if digest == "" {
		return playbackHandoffTicket{}, fmt.Errorf("%w: ticket generation failed", ErrHandoffTicketInvalid)
	}
	entry := &playbackHandoffEntry{
		handoffID:      handoffID,
		linkID:         linkID,
		filename:       req.Filename,
		digest:         digest,
		attemptID:      req.AttemptID,
		owner:          req.Owner,
		parentToken:    req.ParentToken,
		userID:         req.UserID,
		serverID:       req.ServerID,
		virtualItemID:  req.VirtualItemID,
		originalItemID: req.OriginalItemID,
		sourceID:       req.SourceID,
		declaredItemID: req.DeclaredItemID,
		resourceURL:    req.ResourceURL,
		provenance:     req.Provenance,
		state:          playbackHandoffPending,
		createdAt:      now,
		lastUsedAt:     now,
		stateChangedAt: now,
	}
	s.byDigest[digest] = entry
	s.byID[handoffID] = digest
	s.byLink[linkID] = digest
	s.byAttempt[req.AttemptID] = digest
	s.perUser[req.UserID]++
	return playbackHandoffTicket{HandoffID: handoffID, LinkID: linkID, Filename: req.Filename, Token: token}, nil
}

// lookup resolves a presented ticket for its exact route identity. It renews
// nothing: authorization decisions and renewals are separate so a rejected
// request cannot extend a ticket's life.
func (s *playbackHandoffStore) lookup(handoffID, filename, token string) (playbackHandoffEntry, error) {
	if s == nil {
		return playbackHandoffEntry{}, ErrHandoffTicketInvalid
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	entry := s.byDigest[playbackHandoffDigest(handoffID, filename, token)]
	if entry == nil {
		return playbackHandoffEntry{}, ErrHandoffTicketInvalid
	}
	snapshot := entry.snapshot()
	if entry.state.terminal() {
		return snapshot, ErrHandoffTicketRetired
	}
	if !now.Before(entry.expiresAt(s)) {
		return snapshot, ErrHandoffTicketExpired
	}
	return snapshot, nil
}

// lease acquires one in-flight media read reference. It deliberately does not
// renew the ticket: only a confirmed media response and real transfer activity
// may extend the idle window.
func (s *playbackHandoffStore) lease(handoffID, filename, token string) (*playbackHandoffLease, error) {
	if s == nil {
		return nil, ErrHandoffTicketInvalid
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	digest := playbackHandoffDigest(handoffID, filename, token)
	entry := s.byDigest[digest]
	if entry == nil {
		return nil, ErrHandoffTicketInvalid
	}
	if entry.state.terminal() {
		return nil, ErrHandoffTicketRetired
	}
	if !now.Before(entry.expiresAt(s)) {
		return nil, ErrHandoffTicketExpired
	}
	if entry.leases >= s.maxLeasesPerItem {
		return nil, ErrHandoffTicketBusy
	}
	entry.leases++
	return &playbackHandoffLease{store: s, digest: digest, entry: entry.snapshot()}, nil
}

// activate commits a pending ticket after the first readable media response.
// Repeated activation is idempotent; a terminal ticket is never revived.
func (s *playbackHandoffStore) activate(handoffID, filename, token string) error {
	return s.update(handoffID, filename, token, func(entry *playbackHandoffEntry, now time.Time) error {
		if entry.state == playbackHandoffPending {
			entry.state = playbackHandoffActive
			entry.lastUsedAt = now
			entry.stateChangedAt = now
		}
		return nil
	})
}

// touch renews an active ticket's idle window. A pending or terminal ticket is
// never extended by it.
func (s *playbackHandoffStore) touch(handoffID, filename, token string) error {
	return s.update(handoffID, filename, token, func(entry *playbackHandoffEntry, now time.Time) error {
		if entry.state == playbackHandoffActive {
			entry.lastUsedAt = now
		}
		return nil
	})
}

// revokeByAttempt retires the ticket of one PlaybackInfo attempt. It belongs to
// attempt finalization: a terminal attempt must not keep a usable link alive.
func (s *playbackHandoffStore) revokeByAttempt(attemptID string) int {
	if s == nil || attemptID == "" {
		return 0
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	digest := s.byAttempt[attemptID]
	if digest == "" {
		return 0
	}
	entry := s.byDigest[digest]
	if entry == nil {
		delete(s.byAttempt, attemptID)
		return 0
	}
	if !entry.state.terminal() {
		entry.state = playbackHandoffRetired
		entry.stateChangedAt = now
	}
	entry.attemptReleased = true
	return 1
}

// revokeOwned retires the one link addressed by a client-held LinkID when this
// local session owns it. The LinkID is the only revocation handle: the handoff id
// inside MediaPath and the ticket secret are never accepted here, so revoking a
// link requires the session that issued it rather than the URL.
//
// An unknown link, another user's link and the same user's other login session
// all return ErrHandoffTicketInvalid: the HTTP boundary maps them to one 404, so
// this route cannot be used to probe or cancel another session's links. A link
// this session already retired is returned with no attempt to release, so a
// repeated revoke is a 204 that finalizes the attempt exactly once.
//
// The returned reclaimed value always names the capacity slot (HandoffID/UserID/
// ServerID) so the caller can retire the limiter slot outside this lock; the
// attempt fields are set only when the attempt still has to be failed.
func (s *playbackHandoffStore) revokeOwned(linkID string, owner playbackIdentityOwner) (playbackHandoffReclaimed, error) {
	if s == nil || linkID == "" {
		return playbackHandoffReclaimed{}, ErrHandoffTicketInvalid
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	digest := s.byLink[linkID]
	if digest == "" {
		return playbackHandoffReclaimed{}, ErrHandoffTicketInvalid
	}
	entry := s.byDigest[digest]
	if entry == nil {
		return playbackHandoffReclaimed{}, ErrHandoffTicketInvalid
	}
	if !samePlaybackIdentityOwner(entry.owner, owner) {
		return playbackHandoffReclaimed{}, ErrHandoffTicketInvalid
	}
	reclaimed := playbackHandoffReclaimed{
		HandoffID: entry.handoffID,
		UserID:    entry.userID,
		ServerID:  entry.serverID,
	}
	if entry.state.terminal() {
		return reclaimed, nil
	}
	entry.state = playbackHandoffRetired
	entry.stateChangedAt = now
	if !entry.attemptReleased {
		entry.attemptReleased = true
		reclaimed.AttemptID = entry.attemptID
		reclaimed.Owner = entry.owner
	}
	return reclaimed, nil
}

// revokePendingForKey retires every pending (never read) ticket of one user on
// one server, so a user re-issuing a link cannot pile up unused links. Tickets
// that already served media are left to the read-time limiter, which is what
// enforces one active handoff per user and server.
func (s *playbackHandoffStore) revokePendingForKey(userID, serverID string) []playbackHandoffReclaimed {
	if s == nil || userID == "" || serverID == "" {
		return nil
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	var reclaimed []playbackHandoffReclaimed
	for digest, entry := range s.byDigest {
		if entry.userID != userID || entry.serverID != serverID || entry.state != playbackHandoffPending || entry.leases > 0 {
			continue
		}
		reclaimed = append(reclaimed, playbackHandoffReclaimed{AttemptID: entry.attemptID, Owner: entry.owner})
		s.removeLocked(digest)
	}
	return reclaimed
}

// cleanup removes expired tickets and reports the PlaybackInfo attempts that have
// to be failed with them. Expired entries are kept for one tombstone window so a
// matching request still answers 410 instead of 401.
// handoffProbeWindow counts HEAD probes inside one rolling minute.
type handoffProbeWindow struct {
	start time.Time
	count int
}

const (
	handoffProbeWindowDuration = time.Minute
	// A player needs a few HEADs (existence, range and redirect checks); 30 per
	// minute leaves ample headroom while bounding a probe flood.
	handoffProbeLimit = 30
)

// allowProbe records one HEAD probe and reports whether it is inside the limit.
// A pruned/unknown ticket is refused by the lookup before this runs.
func (s *playbackHandoffStore) allowProbe(handoffID string) bool {
	if s == nil || handoffID == "" {
		return false
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	window := s.probes[handoffID]
	if window == nil || now.Sub(window.start) >= handoffProbeWindowDuration {
		window = &handoffProbeWindow{start: now}
		s.probes[handoffID] = window
	}
	window.count++
	return window.count <= handoffProbeLimit
}

func (s *playbackHandoffStore) cleanup() []playbackHandoffReclaimed {
	if s == nil {
		return nil
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var reclaimed []playbackHandoffReclaimed
	for _, entry := range s.byDigest {
		if entry.leases > 0 {
			continue
		}
		expiry := entry.expiresAt(s)
		if now.Before(expiry) {
			continue
		}
		if !entry.attemptReleased {
			entry.attemptReleased = true
			reclaimed = append(reclaimed, playbackHandoffReclaimed{AttemptID: entry.attemptID, Owner: entry.owner})
		}
	}
	s.pruneLocked(now)
	return reclaimed
}

func (s *playbackHandoffStore) count() int {
	if s == nil {
		return 0
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	return len(s.byDigest)
}

func (s *playbackHandoffStore) update(handoffID, filename, token string, fn func(entry *playbackHandoffEntry, now time.Time) error) error {
	if s == nil {
		return ErrHandoffTicketInvalid
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	entry := s.byDigest[playbackHandoffDigest(handoffID, filename, token)]
	if entry == nil {
		return ErrHandoffTicketInvalid
	}
	if entry.state.terminal() {
		return ErrHandoffTicketRetired
	}
	if !now.Before(entry.expiresAt(s)) {
		return ErrHandoffTicketExpired
	}
	return fn(entry, now)
}

// absoluteDeadline is the hard upper bound of one link, independent of how much
// activity it shows. It caps long range reads as well as idle renewals.
func (e *playbackHandoffEntry) absoluteDeadline(s *playbackHandoffStore) time.Time {
	return e.createdAt.Add(s.absoluteTTL)
}

func (e *playbackHandoffEntry) expiresAt(s *playbackHandoffStore) time.Time {
	switch e.state {
	case playbackHandoffPending:
		return e.createdAt.Add(s.pendingTTL)
	case playbackHandoffActive:
		idle := e.lastUsedAt.Add(s.activeIdle)
		if absolute := e.absoluteDeadline(s); idle.After(absolute) {
			return absolute
		}
		return idle
	default:
		return e.stateChangedAt.Add(s.terminalTTL)
	}
}

// pruneLocked drops entries whose retention window is over. Non-terminal expired
// entries stay for the tombstone window, terminal ones for their terminal TTL.
func (s *playbackHandoffStore) pruneLocked(now time.Time) {
	for handoffID, window := range s.probes {
		if now.Sub(window.start) >= handoffProbeWindowDuration {
			delete(s.probes, handoffID)
			continue
		}
		if _, ok := s.byID[handoffID]; !ok {
			delete(s.probes, handoffID)
		}
	}
	for digest, entry := range s.byDigest {
		if entry.leases > 0 {
			continue
		}
		expiry := entry.expiresAt(s)
		if now.Before(expiry) {
			continue
		}
		retention := s.tombstoneTTL
		if entry.state.terminal() {
			retention = 0
		}
		if now.Sub(expiry) < retention {
			continue
		}
		s.removeLocked(digest)
	}
}

func (s *playbackHandoffStore) removeLocked(digest string) {
	entry := s.byDigest[digest]
	if entry == nil {
		return
	}
	delete(s.byDigest, digest)
	if s.byID[entry.handoffID] == digest {
		delete(s.byID, entry.handoffID)
	}
	if s.byLink[entry.linkID] == digest {
		delete(s.byLink, entry.linkID)
	}
	if s.byAttempt[entry.attemptID] == digest {
		delete(s.byAttempt, entry.attemptID)
	}
	if count := s.perUser[entry.userID]; count <= 1 {
		delete(s.perUser, entry.userID)
	} else {
		s.perUser[entry.userID] = count - 1
	}
}

// playbackHandoffReclaimed names one PlaybackInfo attempt whose ticket is gone
// and which therefore has to be failed in the identity store. A single-link
// revoke also names the capacity slot so the limiter can retire it.
type playbackHandoffReclaimed struct {
	AttemptID string
	Owner     playbackIdentityOwner
	// Set by revokeOwned only; the expiry/replacement paths do not need them.
	HandoffID string
	UserID    string
	ServerID  string
}

// playbackHandoffLease is one in-flight media read reference. Release is
// idempotent and only ever touches the exact slot it acquired.
type playbackHandoffLease struct {
	store    *playbackHandoffStore
	digest   string
	entry    playbackHandoffEntry
	released bool
}

// Entry returns the immutable snapshot captured at acquisition, so a concurrent
// retirement cannot change an already authorized in-flight read.
func (l *playbackHandoffLease) Entry() playbackHandoffEntry {
	if l == nil {
		return playbackHandoffEntry{}
	}
	return l.entry
}

// Activate commits the pending ticket after readable media was proven.
func (l *playbackHandoffLease) Activate() error {
	if l == nil || l.store == nil {
		return ErrHandoffTicketInvalid
	}
	return l.store.updateDigest(l.digest, func(entry *playbackHandoffEntry, now time.Time) error {
		if entry.state == playbackHandoffPending {
			entry.state = playbackHandoffActive
			entry.lastUsedAt = now
			entry.stateChangedAt = now
		}
		return nil
	})
}

// Touch renews the active idle window after confirmed transfer activity.
func (l *playbackHandoffLease) Touch() bool {
	if l == nil || l.store == nil || l.released {
		return false
	}
	err := l.store.updateDigest(l.digest, func(entry *playbackHandoffEntry, now time.Time) error {
		if entry.state == playbackHandoffActive {
			entry.lastUsedAt = now
		}
		return nil
	})
	return err == nil
}

// Release ends the in-flight reference. A reused lease is a no-op.
func (l *playbackHandoffLease) Release() bool {
	if l == nil || l.store == nil || l.released {
		return false
	}
	l.released = true
	now := l.store.now()
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	if entry := l.store.byDigest[l.digest]; entry != nil && entry.leases > 0 {
		entry.leases--
	}
	l.store.pruneLocked(now)
	return true
}

func (s *playbackHandoffStore) updateDigest(digest string, fn func(entry *playbackHandoffEntry, now time.Time) error) error {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	entry := s.byDigest[digest]
	if entry == nil {
		return ErrHandoffTicketInvalid
	}
	if entry.state.terminal() {
		return ErrHandoffTicketRetired
	}
	if !now.Before(entry.expiresAt(s)) {
		return ErrHandoffTicketExpired
	}
	return fn(entry, now)
}

// playbackHandoffTicketFromQuery extracts the single handoff credential a media
// URL may carry. The URL shape is frozen: exactly one credential parameter, one
// value. Everything else — a second credential, an aliased credential key, an
// extra client parameter or a client-supplied upstream URL component — is
// refused, so the stored target can never be redirected by the caller.
func playbackHandoffTicketFromQuery(values url.Values) (string, *handoffFailure) {
	if len(values) == 0 {
		return "", &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-credential-required", Message: "a handoff credential is required"}
	}
	token := ""
	credentials := 0
	for key, entries := range values {
		if !isProxyCredentialQueryKey(key) {
			// A handoff URL never carries a client-chosen parameter: the stored
			// target, not the request, decides what is fetched.
			return "", &handoffFailure{Status: http.StatusBadRequest, Kind: "handoff-request-invalid", Message: "the playback link carries an unexpected query parameter"}
		}
		credentials++
		if credentials > 1 || len(entries) != 1 {
			return "", &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-credential-invalid", Message: "the playback link carries a repeated credential"}
		}
		token = entries[0]
	}
	if !isPlaybackHandoffToken(token) {
		return "", &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-credential-invalid", Message: "the handoff credential is invalid"}
	}
	return token, nil
}
