package backend

import (
	"sync"
	"time"
)

// B-1: per-item local progress ownership, separate from the concurrency slots.
//
// PlaybackLimiter owns the concurrency slots: one unit per (user, server) with
// reservations, versions, claims, heartbeats and failure recovery. It must not
// decide whether an event may write the local watch state of an *item*: a user
// who plays item X on one device and item Y on another still owns the progress
// of X, although both attempts share the same concurrency unit (design §5.1).
//
// This file owns that second, independent question: which playback attempt may
// write the local progress of one logical item. The tracker keeps one state per
// (local user, logical item) and one record per playback attempt, and orders
// attempts by the admission order of their started event — the order in which
// the proxy accepted the start requests, never the order of the upstream
// answers and never a client clock (design §5.2).
//
// Attempt identity uses the full playbackSessionIdentity plus, on the strict
// path, the attempt ID. A same-device replay keeps the SessionId and starts a
// new PlaySessionId; that is a new attempt, not a refresh of the old one
// (design §5.2/§5.4). Missing one identity field is accepted only when exactly
// one existing attempt is compatible and no field contradicts it; two disjoint
// observations never describe the same attempt.
//
// State is in-memory only: across a restart no attempt is known, so the first
// authenticated progress of an item may establish a provisional record (design
// §5.4), which an identified start then supersedes.
//
// The tracker holds a single commit lock. WithCommit runs the ownership check,
// the WatchStore write and the LastSeen/tombstone bookkeeping under it, so a
// check cannot pass and then lose the item to a newer owner before its write
// (design §5.5). No HTTP, metadata or image work runs inside that lock.

const (
	// maxProgressOwnerAttempts bounds the registry of active and recently
	// closed attempts (design §5.4). Because a closed attempt is a tombstone,
	// the bound covers both.
	maxProgressOwnerAttempts = 1024

	// maxFinalWriteAttempts bounds how often one stop may retry its final
	// position after the store refused the write (design §5.5). The item's
	// ownership stays with the attempt between those attempts, so the bound is
	// also the longest a failed final position can block a newer start's claim.
	maxFinalWriteAttempts = 8

	// progressOwnerIdleTTL expires an attempt whose last accepted event is
	// older than this. A closed attempt freezes LastSeen when it stops, so its
	// tombstone lives exactly this long and a later Progress never extends it.
	progressOwnerIdleTTL = 10 * time.Minute
)

// progressAttemptState is the lifecycle of one attempt in the registry.
type progressAttemptState int

const (
	// progressAttemptPending is a started event that passed the identity,
	// permission and attribution checks and owns an admission order, but whose
	// upstream request has not been accepted yet. A pending attempt never owns
	// local progress (design §5.2), which is why a PlaybackInfo negotiation or a
	// start still in flight cannot take an item over.
	progressAttemptPending progressAttemptState = iota
	// progressAttemptStarted is an attempt the upstream accepted (or whose
	// outcome is unknown but delivered) and which is the owner of its item.
	progressAttemptStarted
	// progressAttemptStopping is the transient state of a stop that is
	// committing its final position under the commit lock.
	progressAttemptStopping
	// progressAttemptFinalPending allows retrying a failed final write after playback ended.
	progressAttemptFinalPending
	// progressAttemptClosed is a stopped attempt. It stays as a tombstone so a
	// late Progress cannot resurrect it or overwrite the final position.
	progressAttemptClosed
	// progressAttemptSuperseded is an attempt a newer confirmed start replaced.
	// It can never take its item back: the old device has to start a new
	// playback to obtain a new admission order (design §5.3).
	progressAttemptSuperseded
)

func (s progressAttemptState) String() string {
	switch s {
	case progressAttemptPending:
		return "pending"
	case progressAttemptStarted:
		return "started"
	case progressAttemptStopping:
		return "stopping"
	case progressAttemptFinalPending:
		return "final-pending"
	case progressAttemptClosed:
		return "closed"
	case progressAttemptSuperseded:
		return "superseded"
	default:
		return "unknown"
	}
}

// progressItemKey is the unit of local progress ownership: one local user and
// one logical item. ItemID is the canonical representative of the item's
// verified alias family:
// two published IDs the ID store proved to be the same media item must share one
// ownership record, otherwise each of them can be taken over independently and
// the older playback overwrites the newer one on its own alias (design §5.4).
type progressItemKey struct {
	UserID string
	ItemID string
}

// progressAttemptID identifies one tracked attempt.
type progressAttemptID uint64

// progressAttempt is one playback attempt of one logical item.
type progressAttempt struct {
	ID              progressAttemptID
	Item            progressItemKey
	Identity        playbackSessionIdentity
	StrictAttemptID string
	// AdmissionSeq is allocated when the started event passed the local checks
	// and before the upstream request is sent. It is the only ordering value
	// used for ownership.
	AdmissionSeq uint64
	// StartSeq is the confirmed start order: AdmissionSeq once the upstream
	// accepted the start (2xx) or the outcome is unknown but delivered. A
	// refused start confirms nothing. Zero means "no start has been confirmed",
	// which is also the provisional record of design §5.4.
	StartSeq uint64
	State    progressAttemptState
	LastSeen time.Time
	// Stopped records that this attempt already committed its final position.
	// A failed write never sets it (design §5.5).
	Stopped bool
	// FinalFailures counts the failed final-position writes of this attempt. When
	// it reaches maxFinalWriteAttempts the attempt is closed anyway: the retry is
	// bounded, and a store that keeps failing must not keep the item's ownership
	// open forever.
	FinalFailures int
	FinalUpdate   *sessionWatchUpdate
}

func (a *progressAttempt) identified() bool {
	return a != nil && (a.StrictAttemptID != "" || !a.Identity.empty())
}

// acceptsProgress reports whether the attempt is the active progress owner of a
// started playback. A pending (negotiating) attempt and a closed tombstone do
// not.
func (a *progressAttempt) acceptsProgress() bool {
	return a != nil && a.State == progressAttemptStarted
}

// acceptsStop reports whether a stop may still commit this attempt's final
// position. A closed or superseded attempt already had its chance.
func (a *progressAttempt) acceptsStop() bool {
	return a != nil && (a.State == progressAttemptPending || a.State == progressAttemptStarted || a.State == progressAttemptFinalPending)
}

// observe enriches the attempt with identity fields the event proves and the
// attempt did not know yet. A known field is never overwritten: a different
// value is a contradiction, not an update.
func (a *progressAttempt) observe(identity playbackSessionIdentity) {
	if a.Identity.SessionID == "" {
		a.Identity.SessionID = identity.SessionID
	}
	if a.Identity.PlaySessionID == "" {
		a.Identity.PlaySessionID = identity.PlaySessionID
	}
}

// progressItemState is the per (user, item) state: the current owner, the
// highest confirmed start order ever seen for the item, and every attempt the
// registry still remembers.
type progressItemState struct {
	OwnerStartSeq uint64
	OwnerAttempt  progressAttemptID
	Attempts      map[progressAttemptID]*progressAttempt
}

func (item *progressItemState) hasIdentified() bool {
	for _, att := range item.Attempts {
		if att.identified() {
			return true
		}
	}
	return false
}

// progressOwnerTracker keeps the local progress ownership of every item. All
// methods are safe on a nil receiver: a minimal App has no tracker and keeps
// the plain receive-order behaviour.
type progressOwnerTracker struct {
	mu       sync.Mutex
	attempts map[progressAttemptID]*progressAttempt
	items    map[progressItemKey]*progressItemState
	nextID   progressAttemptID
	nextSeq  uint64
	// refused counts attempts the registry refused because it was full. The
	// caller reports it as progress-owner-capacity; no protected owner is ever
	// evicted to make room (design §5.4).
	refused uint64
	// abandonedFinal counts final positions dropped because the bounded retry
	// was exhausted. The caller reports it like a capacity refusal.
	abandonedFinal uint64
	now            func() time.Time
	// Without an ID store the tracker uses the item ID directly.
	identities *IDStore
}

// sessionEventTracker is the historical name of the App field that holds the
// progress-owner tracker. It is kept as an alias so the App field, the
// constructor and the existing activity-gate helpers keep their names while the
// semantics move to per-attempt ownership.
type sessionEventTracker = progressOwnerTracker

func (t *progressOwnerTracker) nowLocked() time.Time {
	if t.now == nil {
		return time.Now()
	}
	return t.now()
}

func (t *progressOwnerTracker) initLocked() {
	if t.attempts == nil {
		t.attempts = map[progressAttemptID]*progressAttempt{}
	}
	if t.items == nil {
		t.items = map[progressItemKey]*progressItemState{}
	}
}

// evictLocked drops every attempt whose idle lifetime elapsed, then the item
// states that are left without attempts. Expired cleanup is the only eviction:
// an active owner is never removed to make room for a new attempt.
func (t *progressOwnerTracker) evictLocked(now time.Time) {
	t.initLocked()
	for _, att := range t.attempts {
		if now.Sub(att.LastSeen) >= progressOwnerIdleTTL {
			t.deleteAttemptLocked(att)
		}
	}
}

func (t *progressOwnerTracker) deleteAttemptLocked(att *progressAttempt) {
	delete(t.attempts, att.ID)
	item := t.items[att.Item]
	if item == nil {
		return
	}
	delete(item.Attempts, att.ID)
	if item.OwnerAttempt == att.ID {
		item.OwnerAttempt = 0
	}
	if len(item.Attempts) == 0 {
		delete(t.items, att.Item)
	}
}

func (t *progressOwnerTracker) ensureItemLocked(key progressItemKey) *progressItemState {
	item := t.items[key]
	if item == nil {
		item = &progressItemState{Attempts: map[progressAttemptID]*progressAttempt{}}
		t.items[key] = item
	}
	return item
}

// itemForLocked resolves the ownership key of one (user, item) and folds the
// record of every alias-family member into that key. A family that grew after
// two independent records were created therefore ends up with exactly one
// record: the newer confirmed start owns it and the older attempt is
// superseded, which is what makes a playback that started on one published ID
// unable to overwrite a newer playback of the same media item on another.
func (t *progressOwnerTracker) itemForLocked(userID, itemID string) (progressItemKey, *progressItemState) {
	plain := progressItemKey{UserID: userID, ItemID: itemID}
	if t.identities == nil || itemID == "" {
		return plain, t.items[plain]
	}
	family := t.familyLocked(itemID)
	if len(family) == 0 || family[0] == "" || family[0] == itemID && len(family) == 1 {
		return plain, t.items[plain]
	}
	key := progressItemKey{UserID: userID, ItemID: family[0]}
	target := t.items[key]
	for _, member := range family {
		if member == "" || member == key.ItemID {
			continue
		}
		source := progressItemKey{UserID: userID, ItemID: member}
		if t.items[source] == nil {
			continue
		}
		if target == nil {
			target = &progressItemState{Attempts: map[progressAttemptID]*progressAttempt{}}
			t.items[key] = target
		}
		t.absorbItemLocked(key, target, source)
	}
	return key, t.items[key]
}

// absorbItemLocked folds one alias member's ownership record into the family's
// record. Attempts keep the admission and start order they were given; the newer
// confirmed start becomes the owner of the merged item and the older one is
// superseded, so neither can write over the other afterwards.
func (t *progressOwnerTracker) absorbItemLocked(key progressItemKey, target *progressItemState, source progressItemKey) {
	src := t.items[source]
	if src == nil || src == target {
		return
	}
	delete(t.items, source)
	for id, att := range src.Attempts {
		att.Item = key
		target.Attempts[id] = att
	}
	if src.OwnerStartSeq > target.OwnerStartSeq {
		target.OwnerStartSeq = src.OwnerStartSeq
	}
	candidates := make([]*progressAttempt, 0, 2)
	if att := t.attempts[target.OwnerAttempt]; att != nil {
		candidates = append(candidates, att)
	}
	if att := t.attempts[src.OwnerAttempt]; att != nil {
		candidates = append(candidates, att)
	}
	best := newestProgressAttempt(candidates)
	if best == nil {
		return
	}
	for _, att := range candidates {
		if att != best && (att.acceptsProgress() || att.State == progressAttemptFinalPending) && attemptNewer(best, att) {
			att.State = progressAttemptSuperseded
			att.FinalUpdate = nil
		}
	}
	target.OwnerAttempt = best.ID
	if best.StartSeq > target.OwnerStartSeq {
		target.OwnerStartSeq = best.StartSeq
	}
}

func (t *progressOwnerTracker) nextSeqLocked() uint64 {
	t.nextSeq++
	return t.nextSeq
}

func (t *progressOwnerTracker) registerAttemptLocked(key progressItemKey, identity playbackSessionIdentity, strictAttemptID string, state progressAttemptState, now time.Time) *progressAttempt {
	item := t.ensureItemLocked(key)
	t.nextID++
	att := &progressAttempt{
		ID:              t.nextID,
		Item:            key,
		Identity:        identity,
		StrictAttemptID: strictAttemptID,
		AdmissionSeq:    t.nextSeqLocked(),
		State:           state,
		LastSeen:        now,
	}
	t.attempts[att.ID] = att
	item.Attempts[att.ID] = att
	return att
}

// ownerAttemptLocked returns the current owner of the item, if any.
func (t *progressOwnerTracker) ownerAttemptLocked(item *progressItemState) *progressAttempt {
	if item == nil || item.OwnerAttempt == 0 {
		return nil
	}
	return t.attempts[item.OwnerAttempt]
}

// setOwnerLocked makes att the owner of its item and supersedes the attempt it
// replaces. The item's confirmed start order only ever grows.
func (t *progressOwnerTracker) setOwnerLocked(item *progressItemState, att *progressAttempt) {
	if item == nil || att == nil {
		return
	}
	if item.OwnerAttempt != 0 && item.OwnerAttempt != att.ID {
		if previous := t.attempts[item.OwnerAttempt]; previous != nil {
			previous.State = progressAttemptSuperseded
			previous.FinalUpdate = nil
		}
	}
	item.OwnerAttempt = att.ID
	if att.StartSeq > item.OwnerStartSeq {
		item.OwnerStartSeq = att.StartSeq
	}
}

// finalWriteAbandons reports how many final positions were dropped because the
// bounded retry was exhausted.
func (t *progressOwnerTracker) finalWriteAbandons() uint64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.abandonedFinal
}

func (t *progressOwnerTracker) capacityRefusals() uint64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refused
}

// progressIdentityMatch classifies how an observed identity relates to a stored
// attempt identity.
type progressIdentityMatch int

const (
	// progressIdentityNone means the observation contradicts the attempt or
	// shares no field with it: it is not evidence about that attempt.
	progressIdentityNone progressIdentityMatch = iota
	// progressIdentitySame means the same fields are present on both sides with
	// the same values.
	progressIdentitySame
	// progressIdentityWeak means no field contradicts, one shared field is
	// equal, and one side is missing a field the other carries. It is accepted
	// only when it matches exactly one attempt.
	progressIdentityWeak
	// progressIdentityReplay is the same-device replay: the same SessionId with
	// a different PlaySessionId. It is a different attempt, never a refresh.
	progressIdentityReplay
)

// matchProgressIdentity compares a stored attempt identity with an observed
// one. Disjoint observations (one side only has a SessionId, the other only a
// PlaySessionId) never match: nothing observed by both sides proves that they
// describe the same playback.
func matchProgressIdentity(stored, observed playbackSessionIdentity) progressIdentityMatch {
	if stored.empty() || observed.empty() {
		return progressIdentityNone
	}
	sameSession := stored.SessionID != "" && observed.SessionID != ""
	samePlaySession := stored.PlaySessionID != "" && observed.PlaySessionID != ""
	if sameSession && stored.SessionID != observed.SessionID {
		return progressIdentityNone
	}
	if samePlaySession && stored.PlaySessionID != observed.PlaySessionID {
		if sameSession && stored.SessionID == observed.SessionID {
			return progressIdentityReplay
		}
		return progressIdentityNone
	}
	if !sameSession && !samePlaySession {
		return progressIdentityNone
	}
	if sameSession && samePlaySession {
		return progressIdentitySame
	}
	// One side is missing a field the other carries: compatible, but only a
	// unique match proves the attempt.
	return progressIdentityWeak
}

// attemptNewer orders attempts by confirmed start order, then admission order.
func attemptNewer(a, b *progressAttempt) bool {
	if a.StartSeq != b.StartSeq {
		return a.StartSeq > b.StartSeq
	}
	if a.AdmissionSeq != b.AdmissionSeq {
		return a.AdmissionSeq > b.AdmissionSeq
	}
	return a.ID > b.ID
}

func newestProgressAttempt(attempts []*progressAttempt) *progressAttempt {
	var best *progressAttempt
	for _, att := range attempts {
		if best == nil || attemptNewer(att, best) {
			best = att
		}
	}
	return best
}

// progressAdmission is the registry place a started event reserved before its
// upstream request (design §5.2).
type progressAdmission struct {
	item    progressItemKey
	attempt progressAttemptID
	seq     uint64
	// registered is false for an anonymous start (no identity: the historical
	// receive-order path) and for a start whose identity belongs to an attempt
	// that already stopped or was superseded. ConfirmStart and AbortStart then
	// do nothing.
	registered bool
	// refused records a capacity refusal; the caller reports it as
	// progress-owner-capacity.
	refused bool
}

// AdmitStart reserves the admission order of a Started event.
//
// It must be called after the event passed the identity, permission and
// attribution checks and before the upstream request is sent, so the ownership
// order is the order in which the proxy accepted the start requests and not the
// order in which the upstream answers arrive. A start that is refused upstream
// confirms nothing (AbortStart); a duplicate start of a live attempt reuses that
// attempt and its own admission order and therefore adds neither a second owner
// nor a second sequence.
func (t *progressOwnerTracker) AdmitStart(userID, itemID string, identity playbackSessionIdentity, strictAttemptID string) progressAdmission {
	if t == nil || userID == "" || itemID == "" || (identity.empty() && strictAttemptID == "") {
		return progressAdmission{}
	}
	unlock := t.lockFamily()
	defer unlock()
	t.initLocked()
	now := t.nowLocked()
	t.evictLocked(now)

	key, item := t.itemForLocked(userID, itemID)
	if att := t.matchingStartAttemptLocked(item, identity, strictAttemptID); att != nil {
		if att.State == progressAttemptPending || att.acceptsProgress() {
			// Duplicate start of a live attempt: reuse it and its admission
			// order.
			att.LastSeen = now
			return progressAdmission{item: key, attempt: att.ID, seq: att.AdmissionSeq, registered: att.AdmissionSeq != 0}
		}
		// The identity belongs to an attempt that already stopped or was
		// superseded: a repeated start must not resurrect it.
		return progressAdmission{item: key, attempt: att.ID}
	}
	if len(t.attempts) >= maxProgressOwnerAttempts {
		t.refused++
		return progressAdmission{item: key, refused: true}
	}
	att := t.registerAttemptLocked(key, identity, strictAttemptID, progressAttemptPending, now)
	return progressAdmission{item: key, attempt: att.ID, seq: att.AdmissionSeq, registered: true}
}

// matchingStartAttemptLocked resolves a started event to an existing attempt.
// It reuses an attempt only when the identity positively describes it (the same
// fields with the same values) or when exactly one attempt is a compatible weak
// match. A replay and an ambiguous weak match become a new attempt instead of
// silently inheriting an old one.
func (t *progressOwnerTracker) matchingStartAttemptLocked(item *progressItemState, identity playbackSessionIdentity, strictAttemptID string) *progressAttempt {
	if item == nil {
		return nil
	}
	if strictAttemptID != "" {
		for _, att := range item.Attempts {
			if att.StrictAttemptID == strictAttemptID {
				return att
			}
		}
		// The strict attempt ID is the strongest identity: when it matches no
		// attempt of the item, the start describes a new attempt even if some
		// legacy attempt shares a field.
		return nil
	}
	if identity.empty() {
		return nil
	}
	var same, weak []*progressAttempt
	for _, att := range item.Attempts {
		switch matchProgressIdentity(att.Identity, identity) {
		case progressIdentitySame:
			same = append(same, att)
		case progressIdentityWeak:
			weak = append(weak, att)
		}
	}
	if len(same) > 0 {
		return newestProgressAttempt(same)
	}
	if len(weak) == 1 {
		return weak[0]
	}
	return nil
}

// ConfirmStart confirms a started event whose upstream request was accepted
// (2xx) or whose outcome is unknown but delivered (transport failure). The
// attempt's StartSeq becomes its admission order and, when it is higher than the
// item's current owner start order, the attempt takes ownership. A late answer
// for an older admission therefore never displaces a newer confirmed start.
func (t *progressOwnerTracker) ConfirmStart(admission progressAdmission) {
	if t == nil || !admission.registered {
		return
	}
	unlock := t.lockFamily()
	defer unlock()
	t.initLocked()
	att := t.attempts[admission.attempt]
	if att == nil || att.AdmissionSeq != admission.seq || (att.State != progressAttemptPending && !att.acceptsProgress()) {
		return
	}
	now := t.nowLocked()
	if att.StartSeq == 0 {
		att.StartSeq = att.AdmissionSeq
	}
	if att.State == progressAttemptPending {
		att.State = progressAttemptStarted
	}
	if att.LastSeen.Before(now) {
		att.LastSeen = now
	}
	// The alias family may have grown since admission. Canonicalizing here (under
	// the same lock as the ownership decision) means a merge cannot leave this
	// attempt on an abandoned key where its start order is invisible to the
	// family's newer owner.
	key, item := t.itemForLocked(att.Item.UserID, att.Item.ItemID)
	if item == nil {
		return
	}
	if _, ok := item.Attempts[att.ID]; !ok {
		att.Item = key
		item.Attempts[att.ID] = att
	}
	if att.StartSeq > item.OwnerStartSeq {
		t.setOwnerLocked(item, att)
	}
}

// AbortStart releases the registry place of a started event that never happened
// upstream: an explicit refusal, a preparation failure, or an upstream that is
// not reachable. Only the still-pending attempt is dropped; anything already
// confirmed stays an ownership fact.
func (t *progressOwnerTracker) AbortStart(admission progressAdmission) {
	if t == nil || !admission.registered {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	att := t.attempts[admission.attempt]
	if att == nil || att.AdmissionSeq != admission.seq {
		return
	}
	if att.State != progressAttemptPending || att.StartSeq != 0 {
		return
	}
	t.deleteAttemptLocked(att)
}

// progressOwnerEvent is one session event as the progress-owner rules see it.
type progressOwnerEvent struct {
	Kind            playbackEventKind
	Identity        playbackSessionIdentity
	StrictAttemptID string
	RetryFinal      bool // upstream already acknowledged this stop
	Update          *sessionWatchUpdate
}

func (ev progressOwnerEvent) identified() bool {
	return ev.StrictAttemptID != "" || !ev.Identity.empty()
}

// resolveAttemptLocked maps an event to the attempt it describes. An exact
// identity match wins; a weak match (one identity field missing on either side)
// is accepted only when it is unique among every attempt the item still
// remembers.
//
// The current owner does not break that tie. Two compatible attempts are exactly
// the same-device replay case, where the older playback's late event carries only
// the shared SessionId; preferring the owner would attribute that event to the
// new PlaySessionId and let it close or overwrite the live playback (design
// §5.4).
func (t *progressOwnerTracker) resolveAttemptLocked(item *progressItemState, ev progressOwnerEvent) *progressAttempt {
	if item == nil {
		return nil
	}
	if ev.StrictAttemptID != "" {
		for _, att := range item.Attempts {
			if att.StrictAttemptID == ev.StrictAttemptID {
				return att
			}
		}
		return nil
	}
	if ev.Identity.empty() {
		return nil
	}
	var same, weak []*progressAttempt
	for _, att := range item.Attempts {
		switch matchProgressIdentity(att.Identity, ev.Identity) {
		case progressIdentitySame:
			same = append(same, att)
		case progressIdentityWeak:
			weak = append(weak, att)
		}
	}
	if len(same) > 0 {
		return newestProgressAttempt(same)
	}
	if len(weak) == 1 {
		return weak[0]
	}
	return nil
}

// stopMayWriteLocked reports whether a matched attempt may still commit the
// item's final position. Closing the attempt (its playback ended) and writing the
// position are two different facts: an attempt that lost the item to a newer
// start — the start admitted first but confirmed last, or a family member whose
// sibling started later — ended, but the position it carries is stale (design
// §5.3).
//
// A live owner always may. Without a live owner, an attempt that carries the
// newest confirmed start order may: its stop is then the only remaining evidence
// of the final position.
func (t *progressOwnerTracker) stopMayWriteLocked(item *progressItemState, att *progressAttempt) bool {
	if item == nil || att == nil || !att.acceptsStop() {
		return false
	}
	if item.OwnerAttempt == att.ID {
		return true
	}
	return item.OwnerAttempt == 0 && att.StartSeq != 0 && att.StartSeq >= item.OwnerStartSeq
}

// commitWriteLocked runs the store write and, only when it succeeded, records
// the attempt as seen so a failed write is never remembered as written.
func (t *progressOwnerTracker) commitWriteLocked(att *progressAttempt, write func() bool) bool {
	if write == nil {
		return true
	}
	if !write() {
		return false
	}
	if att != nil && att.acceptsProgress() {
		att.LastSeen = t.nowLocked()
	}
	return true
}

// commitStopWriteLocked runs the final-position write of a stopped attempt. A
// nil write means the caller only takes part in the ownership rules (the
// PlayingItems DELETE compatibility stop carries no position); it closes the
// attempt without pretending a final position was saved.
func (t *progressOwnerTracker) commitStopWriteLocked(att *progressAttempt, write func() bool) bool {
	if write == nil {
		return true
	}
	if !write() {
		return false
	}
	att.Stopped = true
	return true
}

func runProgressWrite(write func() bool) bool {
	if write == nil {
		return true
	}
	return write()
}

// progressCommitOutcome is what one local progress commit did. The three cases
// are deliberately distinct: a stale event must stay a silent no-op, while a
// store failure of an event that does own the item has to reach the client as a
// retryable error instead of looking like an accepted stop (design §5.5).
type progressCommitOutcome int

const (
	// progressCommitIgnored means the event did not own the item's local
	// progress: it is stale, superseded, or not confirmed yet. Nothing was
	// written and nothing will be.
	progressCommitIgnored progressCommitOutcome = iota
	// progressCommitWritten means the event owned the item and the store write
	// succeeded, or there was nothing to write.
	progressCommitWritten
	// progressCommitWriteFailed means the event still owns the item but the
	// store refused the write. The final position stays retryable.
	progressCommitWriteFailed
	progressCommitFinalAbandoned
)

func (o progressCommitOutcome) writeFailed() bool {
	return o == progressCommitWriteFailed || o == progressCommitFinalAbandoned
}

// WithCommit is the boolean form of WithCommitOutcome: it reports whether the
// event owned the item's progress and its write succeeded.
func (t *progressOwnerTracker) WithCommit(userID, itemID string, ev progressOwnerEvent, write func() bool) bool {
	return t.WithCommitOutcome(userID, itemID, ev, write) == progressCommitWritten
}

// WithCommitOutcome runs one local progress commit for (userID, itemID) under
// the tracker's single commit lock: the ownership check, the WatchStore write and
// the LastSeen/tombstone bookkeeping cannot interleave with another event of the
// same item (design §5.5). write must only touch the WatchStore — no HTTP,
// metadata or image work runs inside the lock.
//
// A nil write evaluates the decision and advances the attempt lifecycle without
// touching the store.
func (t *progressOwnerTracker) WithCommitOutcome(userID, itemID string, ev progressOwnerEvent, write func() bool) progressCommitOutcome {
	if write == nil {
		return t.withCommitAliases(userID, itemID, ev, nil)
	}
	return t.withCommitAliases(userID, itemID, ev, func([]string, *sessionWatchUpdate) bool { return write() })
}

// withCommitAliases supplies the leased family to the WatchStore transaction.
func (t *progressOwnerTracker) withCommitAliases(userID, itemID string, ev progressOwnerEvent, persist func([]string, *sessionWatchUpdate) bool) progressCommitOutcome {
	if t == nil || userID == "" || itemID == "" {
		if persist == nil || persist(nil, ev.Update) {
			return progressCommitWritten
		}
		return progressCommitWriteFailed
	}
	unlock := t.lockFamily()
	defer unlock()
	var write func(*sessionWatchUpdate) bool
	if persist != nil {
		write = func(update *sessionWatchUpdate) bool { return persist(t.familyLocked(itemID), update) }
	}
	return t.withCommitLocked(userID, itemID, ev, write)
}

func (t *progressOwnerTracker) withCommitLocked(userID, itemID string, ev progressOwnerEvent, persist func(*sessionWatchUpdate) bool) progressCommitOutcome {
	update := ev.Update
	var write func() bool
	if persist != nil {
		write = func() bool { return persist(update) }
	}
	t.initLocked()
	now := t.nowLocked()
	t.evictLocked(now)
	key, item := t.itemForLocked(userID, itemID)

	if !ev.identified() {
		// No identity at all: keep the historical receive-order behaviour while
		// the item has no identified attempt, and never take over from one.
		if item != nil && item.hasIdentified() {
			return progressCommitIgnored
		}
		if runProgressWrite(write) {
			return progressCommitWritten
		}
		return progressCommitWriteFailed
	}

	att := t.resolveAttemptLocked(item, ev)
	switch ev.Kind {
	case playbackEventStarted:
		// A started event writes the position it reports only for the attempt
		// that actually owns the item. A start whose confirmation lost the race
		// to a newer start stays a start fact without touching the store.
		if att == nil || !att.acceptsProgress() || att.StartSeq == 0 {
			return progressCommitIgnored
		}
		if item == nil || item.OwnerAttempt != att.ID {
			return progressCommitIgnored
		}
		if t.commitWriteLocked(att, write) {
			att.observe(ev.Identity)
			return progressCommitWritten
		}
		return progressCommitWriteFailed

	case playbackEventProgress:
		if att != nil {
			if !att.acceptsProgress() || item == nil || item.OwnerAttempt != att.ID {
				return progressCommitIgnored
			}
			if t.commitWriteLocked(att, write) {
				att.observe(ev.Identity)
				return progressCommitWritten
			}
			return progressCommitWriteFailed
		}
		// Provisional recovery (design §5.4): the first authenticated progress
		// of an item with no attempt history may establish a record, but only
		// while the item has no active owner and no closed tombstone. That
		// record cannot prove the order before the restart; it only guarantees
		// that it is not taken over by another weak progress afterwards.
		if item != nil && len(item.Attempts) > 0 {
			return progressCommitIgnored
		}
		if write == nil {
			return progressCommitWritten
		}
		if len(t.attempts) >= maxProgressOwnerAttempts {
			t.refused++
			return progressCommitIgnored
		}
		provisional := t.registerAttemptLocked(key, ev.Identity, ev.StrictAttemptID, progressAttemptStarted, now)
		item = t.ensureItemLocked(key)
		t.setOwnerLocked(item, provisional)
		if t.commitWriteLocked(provisional, write) {
			return progressCommitWritten
		}
		return progressCommitWriteFailed

	case playbackEventStopped:
		if att != nil && att.State == progressAttemptClosed && att.FinalFailures >= maxFinalWriteAttempts {
			return progressCommitFinalAbandoned
		}
		if ev.RetryFinal && (att == nil || att.State != progressAttemptFinalPending) {
			return progressCommitIgnored
		}
		if att != nil {
			if att.State == progressAttemptFinalPending && write == nil {
				return progressCommitIgnored
			}
			if !att.acceptsStop() {
				return progressCommitIgnored
			}
			// The playback ended. Closing the attempt and writing its position are
			// separate facts: an attempt that no longer owns the item closes, but
			// its stale position must not land on the newer playback.
			if !t.stopMayWriteLocked(item, att) {
				att.State = progressAttemptClosed
				att.FinalUpdate = nil
				att.LastSeen = now
				return progressCommitIgnored
			}
			if att.FinalUpdate != nil {
				update = att.FinalUpdate
			}
			return t.commitStopLocked(att, update, write, now)
		}
		// No attempt matches this stop. It may still commit the final position
		// once — an item the proxy never saw start, or a restart — but only
		// while no active owner exists: a stale stop must never overwrite the
		// position of the playback that runs now.
		if owner := t.ownerAttemptLocked(item); owner != nil && owner.acceptsStop() {
			return progressCommitIgnored
		}
		if len(t.attempts) >= maxProgressOwnerAttempts {
			t.refused++
			return progressCommitIgnored
		}
		closed := t.registerAttemptLocked(key, ev.Identity, ev.StrictAttemptID, progressAttemptStopping, now)
		item = t.ensureItemLocked(key)
		t.setOwnerLocked(item, closed)
		return t.commitStopLocked(closed, update, write, now)
	}
	return progressCommitIgnored
}

// commitStopLocked runs the final-position write of one stopped attempt and
// closes it only when that write succeeded.
//
// A failed write leaves the attempt waiting for persistence, so the same stop
// can commit the position again once the store recovers; the retry is bounded by
// maxFinalWriteAttempts, after which the attempt is closed anyway and the drop is
// counted. A stop that carries no position (the PlayingItems DELETE
// compatibility path) has nothing to retry and closes immediately.
func (t *progressOwnerTracker) commitStopLocked(att *progressAttempt, update *sessionWatchUpdate, write func() bool, now time.Time) progressCommitOutcome {
	att.State = progressAttemptStopping
	if t.commitStopWriteLocked(att, write) {
		att.State = progressAttemptClosed
		att.FinalUpdate = nil
		att.LastSeen = now
		return progressCommitWritten
	}
	att.FinalFailures++
	att.LastSeen = now
	if att.FinalFailures >= maxFinalWriteAttempts {
		// Bounded: a store that keeps failing must not hold the item's ownership
		// open forever. The drop is counted so the caller can report it.
		att.State = progressAttemptClosed
		att.FinalUpdate = nil
		t.abandonedFinal++
		return progressCommitFinalAbandoned
	}
	// The pending stop retains ownership for a retry until a newer start wins.
	att.State = progressAttemptFinalPending
	att.FinalUpdate = update
	return progressCommitWriteFailed
}

// StartSession registers a legacy started playback for (user, item) without the
// admission/confirmation split. The legacy handlers no longer call it: their
// Started events go through AdmitStart and ConfirmStart so the admission order
// is taken before the upstream request. It remains the receive-order helper for
// callers that only know the device SessionId (the upstream-activity gate and
// its tests).
func (t *progressOwnerTracker) StartSession(userID, itemID, sessionID string) {
	if t == nil || userID == "" || itemID == "" || sessionID == "" {
		return
	}
	unlock := t.lockFamily()
	defer unlock()
	t.initLocked()
	now := t.nowLocked()
	t.evictLocked(now)

	key, item := t.itemForLocked(userID, itemID)
	identity := playbackSessionIdentity{SessionID: sessionID}
	var att *progressAttempt
	if item != nil {
		att = t.matchingStartAttemptLocked(item, identity, "")
	}
	if att != nil && att.State != progressAttemptPending && !att.acceptsProgress() {
		return
	}
	if att == nil {
		if len(t.attempts) >= maxProgressOwnerAttempts {
			t.refused++
			return
		}
		att = t.registerAttemptLocked(key, identity, "", progressAttemptStarted, now)
	}
	att.State = progressAttemptStarted
	if att.StartSeq == 0 {
		att.StartSeq = att.AdmissionSeq
	}
	if att.LastSeen.Before(now) {
		att.LastSeen = now
	}
	t.setOwnerLocked(t.ensureItemLocked(key), att)
}

// AcceptEvent reports whether a legacy, SessionId-only event may still be
// attributed to the item's current playback. It is the read-only successor of
// the pre-B-1 receive-order gate and is only used for the upstream-activity
// statistics decision: an item the tracker knows nothing about keeps the
// historical behaviour, an event that contradicts the identified attempt (or
// that matches nothing while other attempts exist) is stale.
func (t *progressOwnerTracker) AcceptEvent(userID, itemID, sessionID string) bool {
	if t == nil || sessionID == "" {
		return true
	}
	unlock := t.lockFamily()
	defer unlock()
	t.initLocked()
	_, item := t.itemForLocked(userID, itemID)
	if item == nil {
		return true
	}
	observed := playbackSessionIdentity{SessionID: sessionID}
	// The live owner decides: an event that does not describe it belongs to a
	// superseded attempt, even if some older attempt would match it.
	if owner := t.ownerAttemptLocked(item); owner != nil && owner.identified() {
		switch matchProgressIdentity(owner.Identity, observed) {
		case progressIdentitySame, progressIdentityWeak:
			return true
		}
		return false
	}
	for _, att := range item.Attempts {
		if !att.identified() {
			continue
		}
		switch matchProgressIdentity(att.Identity, observed) {
		case progressIdentitySame, progressIdentityWeak:
			return true
		}
	}
	return len(item.Attempts) == 0
}
