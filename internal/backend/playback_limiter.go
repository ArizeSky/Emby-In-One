package backend

import (
	"sync"
	"time"
)

const playbackHeartbeatTimeout = 3 * time.Minute

// playbackPendingReservationTimeout bounds how long a PlaybackInfo takeover
// keeps its unit counted when the new attempt never starts. It matches the
// heartbeat window: a reservation that produced no playback attempt is bounded
// by the same clock the unit's own liveness already uses, instead of an
// unrelated short window.
const playbackPendingReservationTimeout = playbackHeartbeatTimeout

// clockNow returns the limiter's notion of "now". Production leaves the injected
// clock nil and uses time.Now; tests replace it to drive the heartbeat,
// pending-reservation and cleanup deadlines deterministically.
func (l *PlaybackLimiter) clockNow() time.Time {
	if l.nowFn != nil {
		return l.nowFn()
	}
	return time.Now()
}

// streamKey is the capacity unit of the concurrent playback limit: one user on
// one upstream. This is the existing product semantics and is deliberately not
// per HTTP stream or per item.
type streamKey struct {
	UserID   string
	ServerID string
}

// streamEntry is one capacity unit plus the ownership of the playback attempt
// that currently holds it.
//
// Version identifies the reservation that produced the current unit. It is
// bumped by a PlaybackInfo reservation (TryReserve) and by a stream request
// that starts a different item; repeated per-resource stream requests are
// idempotent touches and keep the version stable. ReleaseReservation compares
// the version so the failure cleanup of an older reservation cannot delete a
// later, successful one. A failed takeover puts the version it replaced back
// (see playbackSlotSnapshot), which is why older reservations stay locked out.
//
// Claim is the last client identity accepted for this unit and ClaimVersion the
// Version it was accepted at. A claim whose ClaimVersion no longer equals
// Version belongs to a superseded reservation: per design W05 it can no longer
// refresh or release the unit. That is what keeps a same-item replay safe —
// item ID alone is not enough, because a replay keeps the item.
type streamEntry struct {
	ItemID        string
	LastHeartbeat time.Time
	Version       uint64
	Claim         playbackSessionIdentity
	ClaimVersion  uint64

	// Reserved marks a unit whose current version came from a PlaybackInfo
	// reservation and whose new attempt has not claimed it yet. While it is set,
	// a per-resource stream request for another item is a late segment of the
	// attempt the reservation replaced, not the start of a new attempt, so it
	// must not bump the version or adopt a claim.
	Reserved bool

	// ReservedPlaySessionID is the virtual PlaySessionId the reservation's
	// PlaybackInfo response handed to the client, when the response carried one.
	// It is positive proof of the current attempt: a late event or segment of the
	// attempt the reservation replaced carries the previous PlaySessionId, even
	// when the item and the device SessionId are unchanged. Empty means the
	// response did not prove an identity, so event matching falls back to the
	// conservative contradiction rule in acceptsNewAttempt.
	ReservedPlaySessionID string

	// anchor is the last state worth giving this unit back to: the most recent
	// state in which a claim was live (Claim non-empty and ClaimVersion ==
	// Version), plus the pending state that reserved the unit before it ever
	// started. A takeover freezes the claim it finds, so the takeover's own
	// snapshot describes the attempt that was interrupted — not necessarily the
	// one that should resume. Consecutive failed takeovers overwrite each other's
	// snapshots, and restoring the latest one would restore a negotiation that
	// never played. Carrying the anchor in the reservation and refreshing it on
	// every accepted claim keeps the restore pointed at the last real owner.
	//
	// It is a snapshot owned by this entry, never mutated in place; reservations
	// keep the pointer they were given, so a later takeover or a successful start
	// cannot rewrite a release that is already in flight.
	anchor *playbackSlotSnapshot

	// pendingUntil bounds a takeover reservation that has not claimed the unit
	// yet: while it is in the future the unit stays counted even if the frozen
	// claim's heartbeat no longer refreshes. Without it a successful negotiation
	// that the client abandons would silently drop the still-running playback
	// from the capacity count once the heartbeat window elapses (P1-1).
	pendingUntil time.Time
	// carryHeartbeat/carryItemID/carryIdentity keep the liveness proof of the
	// attempt a takeover froze. They are refreshed only by that attempt's own
	// verified Progress events: the claim itself stays frozen (ownership and
	// release rules are unchanged), but "this user is still playing on this
	// server" remains true, so the unit must stay counted until the old playback
	// really ends or the pending reservation expires (P1-1).
	carryHeartbeat time.Time
	carryItemID    string
	carryIdentity  playbackSessionIdentity
	// carryStopped records that the carried attempt's own Stopped event ended it
	// while the takeover was pending. A failed takeover must then release the
	// unit instead of restoring that anchor: reviving a claim whose playback
	// already ended would keep a capacity slot nobody is using (and would make
	// the anchor's claim accept the next attempt's Progress again).
	carryStopped bool
}

// liveUntil returns the absolute time until which the unit still has a liveness
// proof: the heartbeat window of a live claim, the carried heartbeat of the
// frozen attempt a pending takeover replaced, or the pending reservation's own
// deadline.
//
// pendingUntil is already an absolute deadline (reservation start plus one
// heartbeat window), so it is compared as-is. Appending a second heartbeat
// window here would let a reservation that never started hold the unit for two
// periods (~6 minutes) even though the negotiation itself was only budgeted one.
func (e *streamEntry) liveUntil() time.Time {
	latest := e.LastHeartbeat.Add(playbackHeartbeatTimeout)
	if carried := e.carryHeartbeat.Add(playbackHeartbeatTimeout); carried.After(latest) {
		latest = carried
	}
	if e.pendingUntil.After(latest) {
		latest = e.pendingUntil
	}
	return latest
}

// expired is the single liveness predicate of a capacity unit. Capacity
// counting (activeCountLocked), request-time eviction (dropExpiredLocked) and the
// periodic background Cleanup must all use it and never LastHeartbeat alone:
// when they disagree, one path drops a unit that another path still counts —
// exactly how a still-playing attempt carried through a pending takeover used to
// disappear from the count on the next sweep.
func (e *streamEntry) expired(now time.Time) bool {
	return !now.Before(e.liveUntil())
}

// recordCarry keeps the liveness of the claim a takeover is about to freeze.
// Consecutive takeovers keep the oldest still-carrying attempt: the transient
// frozen state of an earlier takeover is not a playing attempt again.
func (e *streamEntry) recordCarry() {
	if !e.liveClaim() {
		return
	}
	e.carryHeartbeat = e.LastHeartbeat
	e.carryItemID = e.ItemID
	e.carryIdentity = e.Claim
	e.carryStopped = false
}

// clearCarriedLiveness drops the carried liveness proof. It leaves the pending
// reservation deadline alone so a state restored from an anchor can still carry
// the negotiation window it was given.
func (e *streamEntry) clearCarriedLiveness() {
	e.carryHeartbeat = time.Time{}
	e.carryItemID = ""
	e.carryIdentity = playbackSessionIdentity{}
}

// clearCarry drops the carried liveness once the unit has a new owner or the old
// playback ended, and closes the pending takeover window: the new owner's own
// liveness replaces it. A restored anchor is handled separately (see
// ReleaseReservation), because it may legitimately restore a pending state.
func (e *streamEntry) clearCarry() {
	e.clearCarriedLiveness()
	e.carryStopped = false
	e.pendingUntil = time.Time{}
}

func (e *streamEntry) liveClaim() bool {
	return !e.Claim.empty() && e.ClaimVersion == e.Version
}

// rememberAnchor records the entry's current state as the state a future failed
// takeover must restore. It is called on every ownership transition that gives
// the unit a claim which is valid at the unit's current version, and when a
// pending reservation first creates the unit (so taking that pending unit over
// and failing can still give it back).
func (e *streamEntry) rememberAnchor() {
	e.anchor = snapshotStreamEntry(e)
}

// acceptsNewAttempt reports whether identity may take over a frozen claim.
//
// A frozen claim belongs to the attempt a newer reservation replaced. The
// reservation's PlaySessionId is positive proof of the new attempt, because a
// same-item replay keeps both the item ID and the device SessionId; two
// different PlaySessionIds are the replay itself. Without that binding, only a
// direct contradiction with the frozen claim (a shared identity field with a
// different value) proves a later attempt. A matching identity is the
// superseded attempt, and an identity with disjoint or missing fields is merely
// unproven — "not the old session" is not the same as "the new one", so it is
// treated conservatively as the superseded attempt too.
func (e *streamEntry) acceptsNewAttempt(identity playbackSessionIdentity) bool {
	if identity.empty() {
		return false
	}
	if e.ReservedPlaySessionID != "" {
		return identity.PlaySessionID == e.ReservedPlaySessionID
	}
	return e.Claim.conflicts(identity)
}

// reservedFor reports whether identity carries the PlaySessionId the current
// reservation handed to the client. Unbound reservations return false.
func (e *streamEntry) reservedFor(identity playbackSessionIdentity) bool {
	return e.ReservedPlaySessionID != "" && identity.PlaySessionID == e.ReservedPlaySessionID
}

// boundReservation reports whether the current reservation proved the
// identity of its own attempt by handing a PlaySessionId to the client.
func (e *streamEntry) boundReservation() bool {
	return e.Reserved && e.ReservedPlaySessionID != ""
}

// reservationProvesOtherAttempt reports whether identity cannot belong to the
// attempt the current reservation bound with a PlaySessionId. A bound
// reservation only accepts that exact PlaySessionId: an anonymous event and an
// identity that merely omits the PlaySessionId are equally unproven, so they
// must not refresh the unit. Unbound reservations return false and keep the
// conservative claim-contradiction rules elsewhere. Whether such an event may
// still write the item's local progress is the progress owner's decision.
func (e *streamEntry) reservationProvesOtherAttempt(identity playbackSessionIdentity) bool {
	return e.boundReservation() && !e.reservedFor(identity)
}

// playbackSlotSnapshot is one complete state of a unit: the state an anchor
// holds, and therefore the state a failed takeover writes back. Restoring it is
// what makes a failed takeover harmless: the takeover replaced the item, bumped
// the version and cleared the virtual PlaySessionId, so the previous attempt's
// claim (ClaimVersion) became frozen and its Progress events were rejected.
// Writing back only Reserved would not revive that claim, because ClaimVersion
// != Version still.
type playbackSlotSnapshot struct {
	version               uint64
	itemID                string
	lastHeartbeat         time.Time
	claim                 playbackSessionIdentity
	claimVersion          uint64
	reserved              bool
	reservedPlaySessionID string
}

// snapshotStreamEntry captures every field a takeover can change or that the
// ownership rules read.
func snapshotStreamEntry(entry *streamEntry) *playbackSlotSnapshot {
	return &playbackSlotSnapshot{
		version:               entry.Version,
		itemID:                entry.ItemID,
		lastHeartbeat:         entry.LastHeartbeat,
		claim:                 entry.Claim,
		claimVersion:          entry.ClaimVersion,
		reserved:              entry.Reserved,
		reservedPlaySessionID: entry.ReservedPlaySessionID,
	}
}

// restoreTo writes the anchor state back onto entry.
//
// Restoring Version is the load-bearing part: it makes the previous attempt's
// claim live again (ClaimVersion == Version), so its Progress events refresh the
// unit again. Because version numbers are never
// reused, restoring the older Version also keeps the isolation rule intact: a
// reservation older than the restored version still cannot act on the unit.
//
// The heartbeat only ever moves forward. The takeover refreshed it while the
// previous attempt kept playing (its own rejected Progress events could not
// refresh anything), and moving it back would let a running playback expire
// before its next heartbeat arrives — the silent accounting bypass this restore
// exists to prevent.
func (s *playbackSlotSnapshot) restoreTo(entry *streamEntry) {
	entry.Version = s.version
	entry.ItemID = s.itemID
	entry.Claim = s.claim
	entry.ClaimVersion = s.claimVersion
	entry.Reserved = s.reserved
	entry.ReservedPlaySessionID = s.reservedPlaySessionID
	if s.lastHeartbeat.After(entry.LastHeartbeat) {
		entry.LastHeartbeat = s.lastHeartbeat
	}
}

// playbackSlotReservation is the token returned to PlaybackInfo for the unit it
// reserved. The zero value means "no unit": no limit configured, admin, or the
// limiter is absent, and releasing it is a no-op.
//
// restore is set when this reservation took over an existing unit instead of
// creating one, and is that unit's anchor: the last state that actually held a
// valid claim, not the transient state this takeover found. Releasing such a
// reservation writes the anchor back rather than deleting the unit, so a chain
// of failed takeovers restores the attempt that was really playing (see
// ReleaseReservation and streamEntry.anchor).
type playbackSlotReservation struct {
	userID   string
	serverID string
	version  uint64
	restore  *playbackSlotSnapshot
}

func (r playbackSlotReservation) valid() bool { return r.version != 0 }

// playbackEventKind classifies a session event for the ownership rules.
type playbackEventKind int

const (
	playbackEventStarted playbackEventKind = iota
	playbackEventProgress
	playbackEventStopped
)

// playbackSessionVerdict is how one session event relates to the user's unit.
//
// Tracked reports that a live unit exists for user+server, so the caller should
// trust the remaining fields; Accepted reports that the event refreshed or took
// the unit, and Release that this Stopped event ended it (already applied by the
// limiter).
//
// LocalProgress reports whether the event may write the item's local watch
// state. The limiter deliberately leaves it false: a concurrency unit covers one
// user on one server and says nothing about which item's progress an event owns
// (B-1, design §5.1). The progress owner (progress_owner.go) decides that per
// item, and the handlers set this field from its commit result. Every slot
// decision below is unchanged by that split.
type playbackSessionVerdict struct {
	Tracked       bool
	Accepted      bool
	Release       bool
	LocalProgress bool
}

// untrackedVerdict is returned when there is no unit to protect. It reports no
// slot decision; local progress is not this function's question.
func untrackedVerdict() playbackSessionVerdict {
	return playbackSessionVerdict{}
}

type PlaybackLimiter struct {
	mu      sync.Mutex
	streams map[streamKey]*streamEntry
	// handoffs holds the capacity units claimed by external-player (handoff)
	// links. It is keyed like streams so both protocols share one capacity
	// count; see playback_limiter_handoff.go for the slot lifecycle.
	handoffs map[streamKey]*handoffSlot
	// mediaStreams holds actual media deliveries. It shares the same key and
	// capacity count with session units and handoffs; see
	// playback_limiter_media_stream.go.
	mediaStreams map[streamKey]*mediaStreamSlot
	nextVersion  uint64
	// nowFn is the injectable clock. Production leaves it nil (clockNow falls
	// back to time.Now); tests set it so liveness, pending and cleanup deadlines
	// are deterministic instead of racing the wall clock.
	nowFn func() time.Time
}

func NewPlaybackLimiter() *PlaybackLimiter {
	return &PlaybackLimiter{
		streams:      make(map[streamKey]*streamEntry),
		handoffs:     make(map[streamKey]*handoffSlot),
		mediaStreams: make(map[streamKey]*mediaStreamSlot),
	}
}

func (l *PlaybackLimiter) bumpVersionLocked() uint64 {
	l.nextVersion++
	return l.nextVersion
}

// activeCountLocked counts the capacity units of one server: the union of the
// normal session units and the external-player handoff units, so a user playing
// through both protocols is still one unit on that server.
func (l *PlaybackLimiter) activeCountLocked(serverID string, now time.Time) int {
	count := 0
	for key, entry := range l.streams {
		if key.ServerID == serverID && !entry.expired(now) {
			count++
		}
	}
	for key, slot := range l.handoffs {
		if key.ServerID != serverID || !slot.live(now) {
			continue
		}
		// The same key may also carry a live stream unit; count it once.
		if entry, ok := l.streams[key]; ok && !entry.expired(now) {
			continue
		}
		count++
	}
	for key, slot := range l.mediaStreams {
		if key.ServerID != serverID || !slot.live(now) {
			continue
		}
		if entry, ok := l.streams[key]; ok && !entry.expired(now) {
			continue
		}
		if handoff, ok := l.handoffs[key]; ok && handoff.live(now) {
			continue
		}
		count++
	}
	return count
}

// dropExpiredLocked removes the unit for key when its heartbeat elapsed, so the
// caller evaluates the request as a new stream instead of refreshing a unit the
// capacity count already excludes.
func (l *PlaybackLimiter) dropExpiredLocked(key streamKey, now time.Time) *streamEntry {
	entry, ok := l.streams[key]
	if !ok {
		return nil
	}
	if entry.expired(now) {
		delete(l.streams, key)
		return nil
	}
	return entry
}

// TryReserve reserves a capacity unit for a PlaybackInfo response and returns
// the reservation token that later failure cleanup must present.
//
// Same user on same server keeps a single unit (existing semantics): the unit
// is updated and a new Version freezes any claim of the previous attempt, so a
// late stop/progress of that attempt can no longer act on the unit. The
// capacity check only runs for a user who does not already hold the unit, and
// expired units are removed first.
//
// Taking a unit over also carries the unit's anchor — the last state that
// actually held a valid claim — in the reservation, so that a failed negotiation
// can give the unit back to the attempt that was really playing instead of
// deleting another attempt's slot (P1-3) or rebuilding an interrupted negotiation
// that never started.
func (l *PlaybackLimiter) TryReserve(userID, serverID, itemID string, maxConcurrent int) (playbackSlotReservation, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// maxConcurrent <= 0 keeps the documented "no limit" behaviour: nothing is
	// tracked, so there is no unit to leak and no ownership to enforce.
	if maxConcurrent <= 0 {
		return playbackSlotReservation{}, true
	}

	now := l.clockNow()
	key := streamKey{UserID: userID, ServerID: serverID}
	if entry := l.dropExpiredLocked(key, now); entry != nil {
		// Taking the unit over freezes the attempt that holds it. If a claim is
		// live right now, that attempt is the one a failed release must give the
		// unit back to, so refresh the anchor from it. Otherwise the unit already
		// belongs to an earlier, pending takeover: keep that anchor instead of
		// snapshotting this negotiation's own predecessor, which never played.
		// A hand-built unit may have no anchor yet; the current state is then the
		// best available fallback and matches the single-takeover behaviour.
		if entry.liveClaim() || entry.anchor == nil {
			entry.rememberAnchor()
		}
		// Keep the still-playing attempt's liveness while this takeover waits for
		// its own start: the claim is frozen below, but the user is demonstrably
		// still consuming this server's capacity (P1-1). The carried heartbeat is
		// the anchor's live playback's latest proof; a failed release restores it
		// together with the anchor instead of an older snapshot heartbeat.
		entry.recordCarry()
		version := l.bumpVersionLocked()
		entry.Version = version
		entry.ItemID = itemID
		entry.LastHeartbeat = now
		entry.Reserved = true
		// The new reservation has not returned a PlaySessionId yet; the previous
		// attempt's binding must not survive into it.
		entry.ReservedPlaySessionID = ""
		entry.pendingUntil = now.Add(playbackPendingReservationTimeout)
		return playbackSlotReservation{userID: userID, serverID: serverID, version: version, restore: entry.anchor}, true
	}

	// A live handoff slot on this exact key is already counted, so the same unit
	// is reused instead of being refused as one unit over the limit.
	if l.liveHandoffLocked(key, now) == nil && l.liveMediaStreamLocked(key, now) == nil && l.activeCountLocked(serverID, now) >= maxConcurrent {
		return playbackSlotReservation{}, false
	}
	version := l.bumpVersionLocked()
	entry := &streamEntry{ItemID: itemID, LastHeartbeat: now, Version: version, Reserved: true, pendingUntil: now.Add(playbackPendingReservationTimeout)}
	// This reservation created the unit, so its own failure release deletes it.
	// The anchor still describes the pending reservation: if a later takeover
	// fails before this one ever starts, the unit goes back to this reservation
	// instead of disappearing.
	entry.rememberAnchor()
	l.streams[key] = entry
	return playbackSlotReservation{userID: userID, serverID: serverID, version: version}, true
}

// TryStart is the legacy stream-path entry point. It keeps the historical
// bool-only contract: like EnsureStreamSlot it never bumps the version of an
// existing unit, so repeated requests cannot invalidate a Started claim.
//
// No production path calls it any more (review B-3): per-resource stream
// requests reach the limiter through switchPlaybackSlot — on a cross-server
// switch, and when a strict request activates a pending candidate — never
// through this helper. It is kept together with its test coverage as the
// historical bool-only contract, not as the live entry point.
func (l *PlaybackLimiter) TryStart(userID string, serverID string, itemID string, maxConcurrent int) bool {
	_, ok := l.EnsureStreamSlot(userID, serverID, itemID, maxConcurrent, playbackSessionIdentity{})
	return ok
}

// EnsureStreamSlot registers or touches the unit of the server a request is
// about to stream from. It returns the unit's version before this request (0
// when no unit existed) and whether the request is allowed.
//
// Real call sites (review B-3): a stream request that switches to another
// upstream server (media_stream.go switchPlaybackSlot) and the first strict
// request that activates a pending candidate (playback_candidate.go). A request
// served by the same server as the current unit — every HLS segment, range
// request and subtitle fetch — does not call it at all, so those requests
// neither refresh nor release the unit.
//
// The heartbeat therefore comes from the Sessions events
// (ClaimStarted/TouchProgress/StoppedRelease) and from the PlaybackInfo
// reservation. A client that sends no Progress event keeps its slot for
// playbackHeartbeatTimeout (3 minutes) after its last event and then loses it;
// that is the documented boundary of this design, not a refresh this function
// performs.
//
// It must be idempotent: a cross-server switch can repeat for every request of
// that source. A request for a different item than the unit currently holds
// starts a new playback attempt and therefore bumps the version and drops the
// old claim; otherwise the version and claim are kept so a Started claim
// survives.
func (l *PlaybackLimiter) EnsureStreamSlot(userID string, serverID string, itemID string, maxConcurrent int, identity playbackSessionIdentity) (previousVersion uint64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if maxConcurrent <= 0 {
		return 0, true
	}

	now := l.clockNow()
	key := streamKey{UserID: userID, ServerID: serverID}
	if entry := l.dropExpiredLocked(key, now); entry != nil {
		previousVersion = entry.Version
		sameItem := entry.ItemID == "" || itemID == "" || entry.ItemID == itemID

		if entry.liveClaim() {
			if identity.empty() {
				// Anonymous per-resource request: only a same-item touch. It must
				// not adopt the claim or reassign the item of an identified attempt.
				if sameItem {
					entry.LastHeartbeat = now
				}
				return previousVersion, true
			}
			if !entry.Claim.matches(identity) {
				// Belongs to another (or a superseded) attempt. Serve the bytes but
				// leave the unit and its claim untouched.
				return previousVersion, true
			}
			entry.LastHeartbeat = now
			if !sameItem {
				// The same identified play session moved on to another item, which
				// is a new attempt that must freeze any earlier event of the unit.
				version := l.bumpVersionLocked()
				entry.Version = version
				entry.ItemID = itemID
				entry.ClaimVersion = version
			}
			entry.Reserved = false
			entry.clearCarry()
			// The claim is live at the unit's version again (possibly after the
			// same play session moved to another item): this is the state a later
			// failed takeover must restore.
			entry.rememberAnchor()
			return previousVersion, true
		}

		if !entry.Claim.empty() {
			// The claim was frozen by a newer reservation (or the same play
			// session restarted with a new PlaySessionId). A request that still
			// matches the old claim is a late segment and may not reclaim it.
			if identity.empty() || entry.Claim.matches(identity) {
				return previousVersion, true
			}
			// A segment may take the unit over only when it carries the
			// PlaySessionId the reservation handed out. Without that proof a
			// same-item replay cannot be told apart from a stale segment, so the
			// unit stays with the reservation instead of being recaptured.
			if sameItem && entry.reservedFor(identity) {
				entry.Claim = identity
				entry.ClaimVersion = entry.Version
				entry.LastHeartbeat = now
				entry.Reserved = false
				entry.clearCarry()
				entry.rememberAnchor()
			}
			return previousVersion, true
		}

		if entry.Reserved && !sameItem {
			// Fresh reservation for another item: this is a late segment of the
			// playback attempt the reservation replaced.
			return previousVersion, true
		}
		if entry.Reserved && entry.ReservedPlaySessionID != "" && !entry.reservedFor(identity) {
			// Same item, but not the PlaySessionId the reservation returned: a
			// stale segment of the replaced attempt. Serve it without handing it
			// ownership of the reservation's unit.
			return previousVersion, true
		}

		entry.LastHeartbeat = now
		if !identity.empty() {
			entry.Claim = identity
			entry.ClaimVersion = entry.Version
			entry.Reserved = false
			entry.clearCarry()
		}
		if !sameItem {
			// A stream-only attempt (no PlaybackInfo reservation) started on
			// another item: bump the version so its earlier events go stale.
			version := l.bumpVersionLocked()
			entry.Version = version
			entry.ItemID = itemID
			if !identity.empty() {
				entry.ClaimVersion = version
			}
		}
		if !identity.empty() {
			entry.rememberAnchor()
		}
		return previousVersion, true
	}

	// A live handoff slot on this exact key is already counted, so the same unit
	// is reused instead of being refused as one unit over the limit.
	if l.liveHandoffLocked(key, now) == nil && l.liveMediaStreamLocked(key, now) == nil && l.activeCountLocked(serverID, now) >= maxConcurrent {
		return 0, false
	}
	version := l.bumpVersionLocked()
	entry := &streamEntry{ItemID: itemID, LastHeartbeat: now, Version: version}
	if !identity.empty() {
		entry.Claim = identity
		entry.ClaimVersion = version
	}
	entry.rememberAnchor()
	l.streams[key] = entry
	return 0, true
}

// BindReservationPlaySession records the PlaySessionId the reservation's
// PlaybackInfo response handed to the client. It is positive proof of the
// current playback attempt and survives the same-item replay case, where the
// item ID and the device SessionId are identical to the superseded attempt.
// It is a no-op for an invalid reservation or one a later reservation replaced.
func (l *PlaybackLimiter) BindReservationPlaySession(reservation playbackSlotReservation, playSessionID string) {
	if l == nil || !reservation.valid() || playSessionID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	key := streamKey{UserID: reservation.userID, ServerID: reservation.serverID}
	entry, ok := l.streams[key]
	if !ok || entry.Version != reservation.version {
		return
	}
	entry.ReservedPlaySessionID = playSessionID
}

// ReleaseReservation releases the unit a PlaybackInfo call reserved. It acts
// only on the exact reservation it was given: when a later reservation already
// replaced this one, the older failure cleanup leaves the newer unit alone
// (W05).
//
// A reservation that created its unit deletes it: nothing was playing before and
// nothing will play now. A reservation that took an existing unit over restores
// the unit's anchor instead — the last state that actually held a valid claim.
// Deleting that unit made a failure in a *new* negotiation erase the capacity
// slot of the attempt that is still playing, so the user stopped being counted
// and later Progress events were treated as untracked until the next
// PlaybackInfo — a silent bypass of the concurrency limit (P1-3). Restoring the
// takeover's own transient snapshot instead froze the original claim as soon as
// two negotiations overlapped (acceptance §3).
//
// The version check is what makes the restore idempotent and conservative. After
// a restore the entry carries the snapshot's version again, which never equals
// the releasing reservation's version, so a repeated release is a no-op. When
// the unit is gone (released or expired) or was taken over again by a later
// reservation, entry.Version does not match either and nothing is written: the
// current owner — or the heartbeat timeout — decides the unit's fate, and a
// restore never resurrects or overwrites a newer attempt.
//
// A chain of takeovers therefore restores the last attempt that actually held a
// valid claim, in whatever order the failures arrive, instead of unwinding one
// step per release. A middle release whose unit was already taken over again is
// a no-op and cannot restore its step; the last release writes back the anchor
// its takeover carried, which is the last really playing owner — negotiations
// that never started are skipped rather than restored over it. When the later
// takeover did start playing, its version no longer matches the failed
// reservation, so the release stays a no-op and the new owner keeps the unit.
//
// The restore writes back the old playback's latest effective state, not just the
// snapshot: the carried heartbeat is the freshest proof the frozen attempt kept
// playing while the negotiation was pending, so it must survive the release.
// And if that attempt's own Stopped event ended it during the pending window, the
// release deletes the unit instead — restoring the anchor would resurrect a claim
// whose playback already ended and keep an unused capacity slot counted.
func (l *PlaybackLimiter) ReleaseReservation(reservation playbackSlotReservation) bool {
	if l == nil || !reservation.valid() {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	key := streamKey{UserID: reservation.userID, ServerID: reservation.serverID}
	entry, ok := l.streams[key]
	if !ok || entry.Version != reservation.version {
		return false
	}
	if anchor := reservation.restore; anchor != nil {
		if entry.carryStopped {
			// The attempt the takeover froze ended while the reservation was
			// pending. Restoring its anchor would revive a claim whose playback
			// already stopped: the unit would stay counted for a heartbeat window
			// nobody is using, and the next attempt's Progress could be accepted
			// by a claim it does not belong to. Nothing is playing and this
			// negotiation failed, so release the unit.
			delete(l.streams, key)
			return true
		}
		// Restore the anchor (the last state that actually held a live claim) and
		// keep the liveness the frozen attempt proved while the takeover was
		// pending. The anchor's snapshot heartbeat is the takeover-time value;
		// probing Progress events refresh only the carried heartbeat, so dropping
		// it would expire a playback that is demonstrably still running.
		carriedHeartbeat := entry.carryHeartbeat
		anchor.restoreTo(entry)
		if carriedHeartbeat.After(entry.LastHeartbeat) {
			entry.LastHeartbeat = carriedHeartbeat
		}
		entry.clearCarriedLiveness()
		entry.carryStopped = false
		// The pending window belonged to the failed reservation; the restored
		// claim's own heartbeat is its liveness proof again.
		entry.pendingUntil = time.Time{}
		return true
	}
	delete(l.streams, key)
	return true
}

// ClaimStarted applies a Sessions/Playing start to the unit: it records the
// playback identity so later progress/stop events can prove ownership. An
// explicit start may also re-claim a unit whose claim was frozen by a newer
// reservation (the client re-announcing the same playback after a
// renegotiation). A live claim can only be refreshed by the same identity.
func (l *PlaybackLimiter) ClaimStarted(userID, serverID, itemID string, identity playbackSessionIdentity) playbackSessionVerdict {
	return l.trackSessionEvent(userID, serverID, itemID, identity, playbackEventStarted)
}

// TouchProgress applies a Sessions/Playing/Progress event. Progress is weaker
// evidence than Started: it may claim an unclaimed unit, but it never
// re-claims a frozen claim, so a late progress of a superseded same-item replay
// cannot refresh the new unit.
func (l *PlaybackLimiter) TouchProgress(userID, serverID, itemID string, identity playbackSessionIdentity) playbackSessionVerdict {
	return l.trackSessionEvent(userID, serverID, itemID, identity, playbackEventProgress)
}

// StoppedRelease applies a Sessions/Playing/Stopped event. The unit is released
// only when the event provably ends the attempt holding it:
//   - a live claim is released only by the same identity;
//   - a frozen (superseded) claim is never released by the old identity;
//   - an anonymous event (client without SessionId/PlaySessionId) is released
//     only when the unit has no claim history at all, which keeps legacy
//     clients working without letting an unattributable event delete a claimed
//     unit. When a client cannot identify itself, the unit expires through the
//     heartbeat timeout instead.
func (l *PlaybackLimiter) StoppedRelease(userID, serverID, itemID string, identity playbackSessionIdentity) playbackSessionVerdict {
	return l.trackSessionEvent(userID, serverID, itemID, identity, playbackEventStopped)
}

// carryEventLocked applies the liveness rule of a frozen attempt while a
// takeover reservation is pending (P1-1). The claim itself stays frozen: this
// only keeps the capacity count honest while the old playback demonstrably
// continues. Progress refreshes the carried heartbeat; Stopped ends it. An event
// that does not provably belong to the frozen attempt (different item, missing
// or contradictory identity) is left to the ownership rules below.
func (l *PlaybackLimiter) carryEventLocked(entry *streamEntry, itemID string, identity playbackSessionIdentity, kind playbackEventKind, now time.Time) (bool, playbackSessionVerdict) {
	if entry == nil || entry.carryHeartbeat.IsZero() || kind == playbackEventStarted {
		return false, playbackSessionVerdict{}
	}
	if itemID != "" && entry.carryItemID != "" && itemID != entry.carryItemID {
		return false, playbackSessionVerdict{}
	}
	if !entry.carryIdentity.empty() {
		// A verified old attempt: only its own identity proves the liveness. An
		// anonymous event is exactly the unattributable case the ownership rules
		// already treat conservatively.
		if identity.empty() || !entry.carryIdentity.matches(identity) {
			return false, playbackSessionVerdict{}
		}
	}
	verdict := playbackSessionVerdict{Tracked: true}
	if kind == playbackEventProgress {
		entry.carryHeartbeat = now
		return true, verdict
	}
	// Stopped from the frozen attempt: the old playback really ended, so its
	// liveness stops now and a failed takeover must not revive its claim. The
	// unit stays counted only while the pending reservation itself is alive.
	entry.clearCarriedLiveness()
	entry.carryStopped = true
	return true, verdict
}

// trackSessionEvent applies the ownership rules shared by the session events.
func (l *PlaybackLimiter) trackSessionEvent(userID, serverID, itemID string, identity playbackSessionIdentity, kind playbackEventKind) playbackSessionVerdict {
	if l == nil {
		return untrackedVerdict()
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.clockNow()
	key := streamKey{UserID: userID, ServerID: serverID}
	entry := l.dropExpiredLocked(key, now)
	if entry == nil {
		// A delivery-only unit has no session reservation behind it. A verified
		// stop still explicitly ends its reconnect grace; an open response
		// remains counted until its last read finishes.
		if kind == playbackEventStopped && l.retireMediaStreamLocked(key, itemID) {
			return playbackSessionVerdict{Tracked: true, Accepted: true, Release: true}
		}
		// No unit to protect (no limit, admins, or an expired unit). Nothing is
		// released here; local progress is decided by the progress owner.
		return untrackedVerdict()
	}

	verdict := playbackSessionVerdict{Tracked: true}
	// A frozen claim whose attempt is still playing keeps proving the unit is in
	// use. Refresh that liveness (never ownership) before the ownership rules
	// below, which would otherwise return without touching any heartbeat (P1-1).
	if handled, carryVerdict := l.carryEventLocked(entry, itemID, identity, kind, now); handled {
		if kind == playbackEventStopped {
			l.retireMediaStreamLocked(key, itemID)
		}
		return carryVerdict
	}
	itemMatches := entry.ItemID == "" || itemID == "" || entry.ItemID == itemID

	if !itemMatches {
		// The event belongs to another item than the unit's current attempt.
		// A stop must never release it (the current item is still playing).
		if kind == playbackEventStopped {
			return verdict
		}
		// Only a live claim that matches the event may keep the unit alive and
		// move it to the new item. A late event of a superseded same-user
		// attempt (or of an unattributable client) must not refresh the unit
		// that the newer attempt now holds — item ID alone is not ownership.
		if identity.empty() || !entry.liveClaim() || !entry.Claim.matches(identity) {
			return verdict
		}
		version := l.bumpVersionLocked()
		entry.Version = version
		entry.ItemID = itemID
		entry.ClaimVersion = version
		entry.LastHeartbeat = now
		entry.clearCarry()
		entry.rememberAnchor()
		verdict.Accepted = true
		return verdict
	}

	liveClaim := entry.liveClaim()
	claimHistory := !entry.Claim.empty()

	switch kind {
	case playbackEventStarted:
		if liveClaim && !entry.Claim.matches(identity) {
			// Another attempt already claimed this unit: an anonymous or
			// different-identity start cannot take it over.
			return verdict
		}
		if !claimHistory && entry.reservationProvesOtherAttempt(identity) {
			// The reservation is already bound to the PlaySessionId it handed
			// out, so a start carrying any other identity (including one missing
			// the PlaySessionId) is the attempt the reservation replaced. It must
			// not become the first claimant of the new reservation.
			return verdict
		}
		if claimHistory && !liveClaim {
			// A newer reservation froze the previous attempt's claim. Only a
			// start that proves it belongs to the current attempt may re-claim
			// the unit; a late start of the superseded attempt on the same item
			// (a replay keeps the item, a new PlaySessionId) must not.
			if !entry.acceptsNewAttempt(identity) {
				return verdict
			}
		}
		if !identity.empty() {
			entry.Claim = identity
			entry.ClaimVersion = entry.Version
			entry.Reserved = false
			entry.clearCarry()
		}
		entry.LastHeartbeat = now
		// A start that was accepted is the new effective owner: a later failed
		// takeover must restore this state, not the attempt it replaced.
		entry.rememberAnchor()
		verdict.Accepted = true
		return verdict

	case playbackEventProgress:
		if liveClaim {
			if !identity.empty() && entry.Claim.matches(identity) {
				entry.LastHeartbeat = now
				entry.Reserved = false
				entry.clearCarry()
				entry.rememberAnchor()
				verdict.Accepted = true
				return verdict
			}
			return verdict
		}
		if claimHistory {
			// The claim was frozen by a newer reservation. Progress is weaker
			// evidence than a start, so it never takes the unit back: a late
			// progress of a superseded same-item replay would otherwise refresh
			// and re-own the new reservation.
			return verdict
		}
		if entry.reservationProvesOtherAttempt(identity) {
			// A bound reservation may only be claimed by its own PlaySessionId.
			// Without claim history the frozen claim cannot be consulted, so the
			// binding is the only available evidence; a different or partial
			// identity is the superseded attempt and must not become the first
			// claimant (and must not refresh the unit).
			return verdict
		}
		entry.LastHeartbeat = now
		if !identity.empty() {
			entry.Claim = identity
			entry.ClaimVersion = entry.Version
			entry.Reserved = false
			entry.clearCarry()
		}
		entry.rememberAnchor()
		verdict.Accepted = true
		return verdict

	default: // playbackEventStopped
		if liveClaim {
			if !identity.empty() && entry.Claim.matches(identity) {
				delete(l.streams, key)
				l.retireMediaStreamLocked(key, itemID)
				verdict.Accepted = true
				verdict.Release = true
				return verdict
			}
			return verdict
		}
		if claimHistory {
			// A frozen claim never proves that this stop owns the current
			// reservation, whether it matches the old attempt (same-item replay)
			// or is a different identity. This also covers an unattributable
			// stop on a unit some earlier attempt claimed. Keep the unit and let
			// the heartbeat timeout reclaim it.
			return verdict
		}
		if entry.boundReservation() && !entry.reservedFor(identity) {
			// The reservation handed out a PlaySessionId, so only that attempt
			// can end it. An anonymous (legacy) or different identity may be the
			// superseded attempt; keep the unit for the heartbeat timeout rather
			// than deleting a reservation it cannot prove it owns. Whether the
			// stop may still write the local position is the progress owner's
			// decision, not this check's.
			return verdict
		}
		delete(l.streams, key)
		l.retireMediaStreamLocked(key, itemID)
		verdict.Accepted = true
		verdict.Release = true
		return verdict
	}
}

// ReleaseSwitchedSource releases the unit of the server a stream request just
// switched away from. refVersion is the target unit's version before this
// request (0 when the target had no unit).
//
// It must never blindly delete: a per-resource request may be a late segment of
// an older playback. The unit is released only when it belongs to the same item,
// is not newer than the target unit, and either carries the PlaySessionId its
// current reservation bound or has a live claim matching the request (or no
// claim at all). A frozen claim is never enough, even when the late segment
// matches it: a newer reservation may have frozen it while still keeping the
// item, and deleting the source unit then would drop the new attempt's slot.
// A request with no identity leaves the older unit to heartbeat expiry rather
// than risking a newer session's unit.
func (l *PlaybackLimiter) ReleaseSwitchedSource(userID, serverID, itemID string, identity playbackSessionIdentity, refVersion uint64) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	key := streamKey{UserID: userID, ServerID: serverID}
	entry, ok := l.streams[key]
	if !ok {
		return false
	}
	if entry.ItemID != "" && itemID != "" && entry.ItemID != itemID {
		return false
	}
	if refVersion == 0 || entry.Version > refVersion {
		return false
	}
	// The current reservation's own PlaySessionId proves the current attempt
	// even if an older claim is still recorded. Otherwise a frozen claim belongs
	// to a superseded attempt and cannot authorize deleting the unit.
	if entry.reservedFor(identity) {
		delete(l.streams, key)
		return true
	}
	if !entry.liveClaim() && (!entry.Claim.empty() || entry.ClaimVersion != 0) {
		return false
	}
	if identity.empty() {
		if !entry.Claim.empty() || entry.ClaimVersion != 0 {
			return false
		}
	} else if !entry.Claim.matches(identity) {
		return false
	}
	delete(l.streams, key)
	return true
}

// playbackTrackingCap lets an unlimited server record ownership through the
// same lifetime rules without limiting its number of concurrent users.
func playbackTrackingCap(limit int) int {
	if limit <= 0 {
		return int(^uint(0) >> 1)
	}
	return limit
}

// HasActiveUnit reports whether the user currently holds a counted playback unit
// on this server. It is used by compatibility cleanup endpoints that must not act
// on another account's (or an already finished) session.
func (l *PlaybackLimiter) HasActiveUnit(userID, serverID string) bool {
	if l == nil || userID == "" || serverID == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.dropExpiredLocked(streamKey{UserID: userID, ServerID: serverID}, l.clockNow()) != nil
}

// OwnsPlaySession reports whether playSessionID names the current attempt of the
// user's counted unit on this server (the reservation's PlaySessionId or the
// accepted claim). A cleanup carrying another session must not be forwarded.
func (l *PlaybackLimiter) OwnsPlaySession(userID, serverID, playSessionID string) bool {
	if l == nil || userID == "" || serverID == "" || playSessionID == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.dropExpiredLocked(streamKey{UserID: userID, ServerID: serverID}, l.clockNow())
	if entry == nil {
		return false
	}
	if entry.ReservedPlaySessionID != "" && entry.ReservedPlaySessionID == playSessionID {
		return true
	}
	return entry.Claim.PlaySessionID != "" && entry.Claim.PlaySessionID == playSessionID
}

// Heartbeat refreshes a unit without any session identity (legacy helper). Like
// an anonymous progress event it only refreshes a unit without a live claim;
// session handlers use TouchProgress instead.
func (l *PlaybackLimiter) Heartbeat(userID string, serverID string) {
	_ = l.trackSessionEvent(userID, serverID, "", playbackSessionIdentity{}, playbackEventProgress)
}

// Stop releases a unit without any session identity (legacy helper). Session
// handlers use StoppedRelease, which proves ownership before deleting.
func (l *PlaybackLimiter) Stop(userID string, serverID string) {
	_ = l.trackSessionEvent(userID, serverID, "", playbackSessionIdentity{}, playbackEventStopped)
}

// CountForServer returns the number of active (non-expired) streams on a server.
func (l *PlaybackLimiter) CountForServer(serverID string) int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.activeCountLocked(serverID, l.clockNow())
}

// pruneExpiredStreamsLocked drops every unit whose liveness proof elapsed.
// Callers hold l.mu.
func (l *PlaybackLimiter) pruneExpiredStreamsLocked(now time.Time) {
	for key, entry := range l.streams {
		if entry.expired(now) {
			delete(l.streams, key)
		}
	}
}

// Cleanup removes all expired stream units and handoff slots.
//
// It uses the same liveness predicate as capacity counting and request-time
// eviction (streamEntry.expired), so a unit kept alive by a carried heartbeat or
// a pending reservation is not deleted just because its own LastHeartbeat is old.
// Reading LastHeartbeat alone here used to drop a still-playing attempt that a
// takeover was carrying, which silently freed its capacity slot on the next
// 30-minute sweep.
func (l *PlaybackLimiter) Cleanup() {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.clockNow()
	l.pruneExpiredStreamsLocked(now)
	l.pruneHandoffsLocked(now)
	l.pruneMediaStreamsLocked(now)
}
