package backend

import "testing"

// P1-3: device A is playing and counted. Device B's PlaybackInfo for the same
// user+server takes that unit over (same-user renegotiation reuses the unit and
// freezes A's claim). When B's negotiation fails, the reservation release must
// not delete the unit: A keeps playing but is no longer counted, and its later
// Progress events are rejected as untracked, so the concurrency limit is
// silently bypassed until the next PlaybackInfo. The release has to restore the
// pre-takeover state instead — restoring only Reserved would not be enough,
// because the takeover also bumped Version and replacing the item, so A's claim
// (ClaimVersion) would stay frozen and its Progress events would keep being
// rejected by the slot rules. (Whether such an event still writes the item's
// local progress is the separate progress-owner question, B-1.)
func TestPlaybackLimiterTakeoverReleaseRestoresPlayingUnit(t *testing.T) {
	l := NewPlaybackLimiter()
	key := streamKey{UserID: "u", ServerID: "s"}
	owner := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: "play-a"}

	first, ok := l.TryReserve("u", "s", "item-a", 4)
	if !ok {
		t.Fatal("device A reservation rejected")
	}
	l.BindReservationPlaySession(first, owner.PlaySessionID)
	if verdict := l.ClaimStarted("u", "s", "item-a", owner); !verdict.Accepted || verdict.LocalProgress {
		t.Fatalf("device A could not claim its unit: %#v", verdict)
	}
	entry := l.streams[key]
	if entry == nil || !entry.liveClaim() || !entry.Claim.matches(owner) {
		t.Fatalf("device A does not own the unit: %#v", entry)
	}
	before := *entry
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d, want 1 while device A plays", got)
	}

	// Device B negotiates the same user+server: the unit is reused, its version
	// bumped and A's claim frozen for the duration of B's negotiation.
	takeover, ok := l.TryReserve("u", "s", "item-b", 4)
	if !ok {
		t.Fatal("takeover reservation rejected: the same user must not stack")
	}
	if l.streams[key].liveClaim() {
		t.Fatal("takeover did not freeze device A's claim")
	}

	// B's negotiation fails: PlaybackInfo releases its reservation.
	if !l.ReleaseReservation(takeover) {
		t.Fatal("release of the takeover reservation was refused")
	}

	// (a) the unit survives and is still counted.
	restored := l.streams[key]
	if restored == nil {
		t.Fatal("takeover release deleted the unit device A is still playing on")
	}
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d after the takeover release, want 1", got)
	}
	// (b) device A owns the unit again: its claim is live and its progress may
	// write the local watch state.
	if !restored.liveClaim() {
		t.Fatalf("device A's claim stayed frozen after the restore: %#v", restored)
	}
	if !restored.Claim.matches(owner) {
		t.Fatalf("restored claim = %#v, want device A's identity", restored.Claim)
	}
	verdict := l.TouchProgress("u", "s", "item-a", owner)
	if !verdict.Tracked || !verdict.Accepted || verdict.LocalProgress {
		t.Fatalf("device A's progress was rejected after the restore: %#v", verdict)
	}
	// (c) the fields the takeover replaced are back at their previous values.
	if restored.ItemID != before.ItemID {
		t.Fatalf("restored item = %q, want %q", restored.ItemID, before.ItemID)
	}
	if restored.Version != before.Version {
		t.Fatalf("restored version = %d, want %d (the pre-takeover version)", restored.Version, before.Version)
	}
	if restored.ClaimVersion != before.ClaimVersion {
		t.Fatalf("restored claim version = %d, want %d", restored.ClaimVersion, before.ClaimVersion)
	}
	if restored.Reserved != before.Reserved {
		t.Fatalf("restored reserved flag = %v, want %v", restored.Reserved, before.Reserved)
	}
	if restored.ReservedPlaySessionID != before.ReservedPlaySessionID {
		t.Fatalf("restored reserved PlaySessionId = %q, want %q", restored.ReservedPlaySessionID, before.ReservedPlaySessionID)
	}
	// The restore must not shorten the unit's life: the takeover refreshed the
	// heartbeat while device A kept playing, so it may only move forward.
	if restored.LastHeartbeat.Before(before.LastHeartbeat) {
		t.Fatalf("restored heartbeat = %v, older than the pre-takeover %v", restored.LastHeartbeat, before.LastHeartbeat)
	}

	// The release is idempotent: repeating it must not delete or otherwise
	// disturb the restored unit.
	if l.ReleaseReservation(takeover) {
		t.Fatal("a released takeover reservation acted twice")
	}
	again := l.streams[key]
	if again == nil {
		t.Fatal("the repeated release deleted the restored unit")
	}
	if !again.liveClaim() || again.ItemID != before.ItemID || again.Version != before.Version {
		t.Fatalf("the repeated release changed the restored unit: %#v", again)
	}
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d after the repeated release, want 1", got)
	}
}

// P1 (acceptance §3): two consecutive takeovers that both fail must restore the
// last attempt that actually started playing, not the intermediate one that never
// did. A plays; B negotiates and takes the unit over; C negotiates and takes it
// over from B; B fails first (its version is already superseded, so its release
// is ignored) and C fails last. C's snapshot describes B's pending reservation,
// which never started, so writing it back leaves A's claim frozen at a version
// the unit no longer carries: A's Progress is rejected and it can no longer write
// local watch state. The restore must therefore come from the last state that
// held a valid claim, skipping negotiations that never started.
func TestPlaybackLimiterConsecutiveFailedTakeoversRestoreOriginalOwner(t *testing.T) {
	l := NewPlaybackLimiter()
	key := streamKey{UserID: "u", ServerID: "s"}
	owner := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: "play-a"}

	first, ok := l.TryReserve("u", "s", "item-a", 1)
	if !ok {
		t.Fatal("device A reservation rejected")
	}
	l.BindReservationPlaySession(first, owner.PlaySessionID)
	if verdict := l.ClaimStarted("u", "s", "item-a", owner); !verdict.Accepted || verdict.LocalProgress {
		t.Fatalf("device A could not claim its unit: %#v", verdict)
	}
	playing := *l.streams[key]

	// B and C negotiate the same user+server while A keeps playing. Each one
	// takes the unit over and freezes the claim it finds.
	takeoverB, ok := l.TryReserve("u", "s", "item-b", 1)
	if !ok {
		t.Fatal("device B takeover rejected")
	}
	takeoverC, ok := l.TryReserve("u", "s", "item-c", 1)
	if !ok {
		t.Fatal("device C takeover rejected")
	}

	// B's negotiation fails first: the unit has already moved on to C, so the
	// version check must ignore this release.
	if l.ReleaseReservation(takeoverB) {
		t.Fatal("a superseded takeover release acted on the unit")
	}
	// C's negotiation fails last. Both new negotiations are dead, so A must own
	// the unit again.
	if !l.ReleaseReservation(takeoverC) {
		t.Fatal("release of the last failed takeover was refused")
	}

	entry := l.streams[key]
	if entry == nil {
		t.Fatal("the failed takeovers deleted the unit device A is still playing on")
	}
	if !entry.liveClaim() {
		t.Fatalf("device A's claim stayed frozen after the failed takeovers: %#v", entry)
	}
	if !entry.Claim.matches(owner) {
		t.Fatalf("restored claim = %#v, want device A's identity", entry.Claim)
	}
	if entry.ItemID != playing.ItemID || entry.Version != playing.Version || entry.ClaimVersion != playing.ClaimVersion {
		t.Fatalf("restored state = {item:%q version:%d claimVersion:%d}, want device A's {%q %d %d}",
			entry.ItemID, entry.Version, entry.ClaimVersion, playing.ItemID, playing.Version, playing.ClaimVersion)
	}
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d after the failed takeovers, want 1", got)
	}
	verdict := l.TouchProgress("u", "s", "item-a", owner)
	if !verdict.Tracked || !verdict.Accepted || verdict.LocalProgress {
		t.Fatalf("device A's progress was rejected after the failed takeovers: %#v", verdict)
	}

	// The successful release is idempotent and must not disturb the restored
	// unit a second time.
	if l.ReleaseReservation(takeoverC) {
		t.Fatal("a released takeover reservation acted twice")
	}
	if again := l.streams[key]; again == nil || !again.liveClaim() || !again.Claim.matches(owner) {
		t.Fatalf("the repeated release changed the restored unit: %#v", again)
	}
}

// The other half of the chain contract: a takeover that *did* start playing must
// not be undone by the late failure release of a negotiation it replaced. C
// takes the unit over, binds its PlaySessionId and starts; only then does B's
// failed negotiation report back. Version isolation keeps C as the owner, and
// the anchor a failed release restores must never be written over it.
func TestPlaybackLimiterSuccessfulTakeoverSurvivesLateFailedRelease(t *testing.T) {
	l := NewPlaybackLimiter()
	key := streamKey{UserID: "u", ServerID: "s"}
	ownerA := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: "play-a"}
	ownerC := playbackSessionIdentity{SessionID: "device-c", PlaySessionID: "play-c"}

	first, ok := l.TryReserve("u", "s", "item-a", 1)
	if !ok {
		t.Fatal("device A reservation rejected")
	}
	l.BindReservationPlaySession(first, ownerA.PlaySessionID)
	if verdict := l.ClaimStarted("u", "s", "item-a", ownerA); !verdict.Accepted {
		t.Fatalf("device A could not claim its unit: %#v", verdict)
	}

	// B negotiates and fails later; C takes the unit over and starts playing.
	takeoverB, ok := l.TryReserve("u", "s", "item-b", 1)
	if !ok {
		t.Fatal("device B takeover rejected")
	}
	takeoverC, ok := l.TryReserve("u", "s", "item-c", 1)
	if !ok {
		t.Fatal("device C takeover rejected")
	}
	l.BindReservationPlaySession(takeoverC, ownerC.PlaySessionID)
	if verdict := l.ClaimStarted("u", "s", "item-c", ownerC); !verdict.Accepted || verdict.LocalProgress {
		t.Fatalf("device C could not claim the unit it reserved: %#v", verdict)
	}

	// B's late failure release: C owns the unit now, so this must be a no-op.
	if l.ReleaseReservation(takeoverB) {
		t.Fatal("a late failed release acted on the unit a newer successful negotiation owns")
	}
	entry := l.streams[key]
	if entry == nil {
		t.Fatal("the late failed release deleted device C's unit")
	}
	if !entry.liveClaim() || !entry.Claim.matches(ownerC) {
		t.Fatalf("device C lost the unit to a late failed release: %#v", entry)
	}
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d, want 1", got)
	}
	if verdict := l.TouchProgress("u", "s", "item-c", ownerC); !verdict.Accepted || verdict.LocalProgress {
		t.Fatalf("device C's progress was rejected after the late failed release: %#v", verdict)
	}
	// Device A's superseded claim stays frozen: it must not write local state.
	if verdict := l.TouchProgress("u", "s", "item-a", ownerA); verdict.Accepted || verdict.LocalProgress {
		t.Fatalf("the superseded attempt wrote local progress over device C: %#v", verdict)
	}
	// C's own stop still ends the unit.
	if verdict := l.StoppedRelease("u", "s", "item-c", ownerC); !verdict.Accepted || !verdict.Release {
		t.Fatalf("device C's stop was refused: %#v", verdict)
	}
	if l.streams[key] != nil {
		t.Fatal("device C's stop did not release the unit")
	}
}

// The fresh-unit half of the contract must not regress: a reservation that
// created the unit owns it, so its failure release deletes it and frees the
// capacity for the next user (FIX-10). A consumed token must not delete a unit
// another negotiation created afterwards.
func TestPlaybackLimiterNewUnitReservationReleaseDeletes(t *testing.T) {
	l := NewPlaybackLimiter()
	key := streamKey{UserID: "u", ServerID: "s"}

	reservation, ok := l.TryReserve("u", "s", "item-a", 1)
	if !ok {
		t.Fatal("first reservation rejected")
	}
	if !l.ReleaseReservation(reservation) {
		t.Fatal("release of a fresh-unit reservation was refused")
	}
	if entry := l.streams[key]; entry != nil {
		t.Fatalf("fresh-unit release kept the unit: %#v", entry)
	}
	if got := l.CountForServer("s"); got != 0 {
		t.Fatalf("CountForServer = %d after the release, want 0", got)
	}

	replacement, ok := l.TryReserve("u", "s", "item-b", 1)
	if !ok {
		t.Fatal("replacement reservation rejected")
	}
	if l.ReleaseReservation(reservation) {
		t.Fatal("a consumed reservation token released the replacement unit")
	}
	if l.streams[key] == nil {
		t.Fatal("a consumed reservation token deleted the replacement unit")
	}
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d, want 1", got)
	}
	if !l.ReleaseReservation(replacement) {
		t.Fatal("replacement release was refused")
	}
}

// The restore puts the unit's version back to its pre-takeover value, so version
// isolation still holds: a reservation older than that version cannot release
// the restored unit.
func TestPlaybackLimiterOlderReservationCannotReleaseRestoredUnit(t *testing.T) {
	l := NewPlaybackLimiter()
	key := streamKey{UserID: "u", ServerID: "s"}
	owner := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play-a"}

	// An earlier PlaybackInfo of the same user is still outstanding; its
	// reservation predates everything below.
	stale, ok := l.TryReserve("u", "s", "item-a", 4)
	if !ok {
		t.Fatal("first reservation rejected")
	}
	// A later negotiation takes the unit over and is the attempt that plays.
	playing, ok := l.TryReserve("u", "s", "item-a", 4)
	if !ok {
		t.Fatal("second reservation rejected")
	}
	if verdict := l.ClaimStarted("u", "s", "item-a", owner); !verdict.Accepted {
		t.Fatalf("playing attempt did not claim the unit: %#v", verdict)
	}
	if !l.streams[key].liveClaim() {
		t.Fatalf("playing attempt does not own the unit: %#v", l.streams[key])
	}

	// A third negotiation takes the unit over and fails, restoring the playing
	// attempt's state and its pre-takeover version.
	failed, ok := l.TryReserve("u", "s", "item-b", 4)
	if !ok {
		t.Fatal("third reservation rejected")
	}
	if !l.ReleaseReservation(failed) {
		t.Fatal("release of the failed takeover was refused")
	}
	entry := l.streams[key]
	if entry == nil || !entry.liveClaim() || !entry.Claim.matches(owner) {
		t.Fatalf("restored unit is not the playing attempt: %#v", entry)
	}
	if entry.Version != playing.version {
		t.Fatalf("restored version = %d, want the pre-takeover version %d", entry.Version, playing.version)
	}

	// The outstanding older reservation cannot release the restored unit.
	if l.ReleaseReservation(stale) {
		t.Fatal("a reservation older than the restored version released the unit")
	}
	if l.streams[key] == nil {
		t.Fatal("a reservation older than the restored version deleted the unit")
	}
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d after the stale release, want 1", got)
	}
	if verdict := l.TouchProgress("u", "s", "item-a", owner); !verdict.Accepted || verdict.LocalProgress {
		t.Fatalf("the playing attempt lost its live claim: %#v", verdict)
	}
}
