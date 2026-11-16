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
// (ClaimVersion) would stay frozen and its local progress would still be
// dropped.
func TestPlaybackLimiterTakeoverReleaseRestoresPlayingUnit(t *testing.T) {
	l := NewPlaybackLimiter()
	key := streamKey{UserID: "u", ServerID: "s"}
	owner := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: "play-a"}

	first, ok := l.TryReserve("u", "s", "item-a", 4)
	if !ok {
		t.Fatal("device A reservation rejected")
	}
	l.BindReservationPlaySession(first, owner.PlaySessionID)
	if verdict := l.ClaimStarted("u", "s", "item-a", owner); !verdict.Accepted || !verdict.LocalProgress {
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
	if !verdict.Tracked || !verdict.Accepted || !verdict.LocalProgress {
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
	if verdict := l.TouchProgress("u", "s", "item-a", owner); !verdict.Accepted || !verdict.LocalProgress {
		t.Fatalf("the playing attempt lost its live claim: %#v", verdict)
	}
}
