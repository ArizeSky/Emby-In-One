package backend

import (
	"testing"
	"time"
)

// Counting one capacity unit for both protocols: a user who starts a handoff
// while the Web player holds the unit must not be refused, and must not consume a
// second unit either. Other users still see that unit while either side holds it.
func TestPlaybackLimiterHandoffReusesStreamCapacity(t *testing.T) {
	l := NewPlaybackLimiter()
	key := streamKey{UserID: "u", ServerID: "s"}

	reservation, ok := l.TryReserve("u", "s", "item-a", 1)
	if !ok {
		t.Fatal("initial reservation rejected for an empty server")
	}
	l.BindReservationPlaySession(reservation, "play-a")
	if verdict := l.ClaimStarted("u", "s", "item-a", playbackSessionIdentity{SessionID: "web", PlaySessionID: "play-a"}); !verdict.Accepted {
		t.Fatalf("web player could not claim its unit: %#v", verdict)
	}

	// The same user switches to an external player: the unit is reused, not
	// stacked, even though the server limit is 1.
	handoff, ok := l.beginHandoffRead(key, "handoff-a", 1)
	if !ok {
		t.Fatal("handoff was refused the unit its own account already holds")
	}
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d, want 1 while web and handoff share the user", got)
	}

	// The Web player stops: only its own record is released, the handoff keeps the
	// unit counted.
	l.StoppedRelease("u", "s", "item-a", playbackSessionIdentity{SessionID: "web", PlaySessionID: "play-a"})
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d after web stop, want the handoff's unit", got)
	}

	// Another user must still be refused: the unit is occupied by the handoff.
	if _, ok := l.TryReserve("other", "s", "item-b", 1); ok {
		t.Fatal("another user was allowed while the handoff holds the only unit")
	}
	if _, ok := l.beginHandoffRead(streamKey{UserID: "other", ServerID: "s"}, "handoff-b", 1); ok {
		t.Fatal("another user's handoff was allowed while the unit is held")
	}

	// The handoff never produced a readable response: the last attempt ending
	// releases the pre-occupation immediately.
	handoff.Release()
	if got := l.CountForServer("s"); got != 0 {
		t.Fatalf("CountForServer = %d after an unconfirmed handoff ended, want 0", got)
	}
	if _, ok := l.TryReserve("other", "s", "item-b", 1); !ok {
		t.Fatal("unit was not given back after the failed handoff")
	}
}

// A confirmed handoff keeps its unit for the reconnect grace after the last GET,
// and state from a stale lease never deletes a slot that was replaced meanwhile.
func TestPlaybackLimiterHandoffGraceAndStaleLease(t *testing.T) {
	l := NewPlaybackLimiter()
	key := streamKey{UserID: "u", ServerID: "s"}

	first, ok := l.beginHandoffRead(key, "handoff-a", 4)
	if !ok {
		t.Fatal("first handoff rejected")
	}
	if second, ok := l.beginHandoffRead(key, "handoff-b", 4); ok || second != nil {
		t.Fatal("a second link on the same user and server was allowed")
	}
	if same, ok := l.beginHandoffRead(key, "handoff-a", 4); !ok {
		t.Fatal("a second range of the same link was refused")
	} else {
		first.Release()
		same.Release()
	}
	// Nothing was ever confirmed: the slot is gone.
	if got := l.CountForServer("s"); got != 0 {
		t.Fatalf("CountForServer = %d after unconfirmed ranges, want 0", got)
	}

	confirmed, ok := l.beginHandoffRead(key, "handoff-a", 4)
	if !ok {
		t.Fatal("confirmed handoff rejected")
	}
	confirmed.Confirm()
	confirmed.Release()
	if got := l.CountForServer("s"); got != 1 {
		t.Fatalf("CountForServer = %d after a confirmed handoff, want the reconnect grace", got)
	}

	// Replace the slot with another link directly and prove the old lease cannot
	// touch it: late failure/cancel must not delete a newer occupation.
	stale, ok := l.beginHandoffRead(key, "handoff-a", 4)
	if !ok {
		t.Fatal("reconnect within the grace was refused")
	}
	l.mu.Lock()
	delete(l.handoffs, key)
	l.handoffs[key] = &handoffSlot{HandoffID: "handoff-new", LastActivity: time.Now(), Confirmed: true, Refs: 1}
	l.mu.Unlock()
	stale.Release()
	l.mu.Lock()
	slot := l.handoffs[key]
	l.mu.Unlock()
	if slot == nil || slot.HandoffID != "handoff-new" {
		t.Fatal("a stale lease deleted the current holder's slot")
	}
}

// After the grace elapses the slot no longer counts, so another user can use the
// server again and the same user may open a new link.
func TestPlaybackLimiterHandoffGraceExpiry(t *testing.T) {
	l := NewPlaybackLimiter()
	key := streamKey{UserID: "u", ServerID: "s"}
	lease, ok := l.beginHandoffRead(key, "handoff-a", 1)
	if !ok {
		t.Fatal("handoff rejected")
	}
	lease.Confirm()
	lease.Release()
	l.mu.Lock()
	l.handoffs[key].LastActivity = time.Now().Add(-handoffReconnectGrace - time.Second)
	l.mu.Unlock()
	if got := l.CountForServer("s"); got != 0 {
		t.Fatalf("CountForServer = %d after the grace, want 0", got)
	}
	if _, ok := l.beginHandoffRead(streamKey{UserID: "other", ServerID: "s"}, "handoff-b", 1); !ok {
		t.Fatal("another user was refused after the grace expired")
	}
	if _, ok := l.TryReserve("other", "s", "item-b", 1); !ok {
		t.Fatal("another user's PlaybackInfo was refused after the grace expired")
	}
}
