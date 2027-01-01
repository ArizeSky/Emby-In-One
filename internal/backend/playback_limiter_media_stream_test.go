package backend

import (
	"testing"
	"time"
)

func TestPlaybackLimiterMediaStreamEnforcesAndCountsDelivery(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	limiter := NewPlaybackLimiter()
	limiter.nowFn = func() time.Time { return now }

	first, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("first media stream was rejected on an idle server")
	}
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d with one admitted stream, want 1", got)
	}
	if _, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1); ok {
		t.Fatal("second user's media stream was admitted over the limit")
	}
	if _, ok := limiter.TryReserve("bob", "server", "item-b", 1); ok {
		t.Fatal("second user's PlaybackInfo was admitted over a live media stream")
	}

	// An open response stays counted even before its first write and after the
	// ordinary session heartbeat window. A long transfer cannot lose its slot.
	now = now.Add(playbackHeartbeatTimeout + time.Minute)
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d while the response is still open, want 1", got)
	}
	if _, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1); ok {
		t.Fatal("second user was admitted while the first response was still open")
	}

	first.Activity()
	first.Release()
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d after confirmed delivery, want reconnect grace", got)
	}
	if _, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1); ok {
		t.Fatal("second user was admitted during the confirmed reconnect grace")
	}

	now = now.Add(mediaStreamReconnectGrace)
	if got := limiter.CountForServer("server"); got != 0 {
		t.Fatalf("CountForServer = %d after reconnect grace elapsed, want 0", got)
	}
	second, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1)
	if !ok {
		t.Fatal("second user was not admitted after the first stream's grace elapsed")
	}
	second.Release()
}

func TestPlaybackLimiterMediaStreamWithoutBytesReleasesImmediately(t *testing.T) {
	limiter := NewPlaybackLimiter()
	first, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("first media stream rejected")
	}
	first.Release()
	if got := limiter.CountForServer("server"); got != 0 {
		t.Fatalf("unconfirmed delivery left CountForServer = %d, want 0", got)
	}
	second, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1)
	if !ok {
		t.Fatal("second user rejected after unconfirmed first attempt ended")
	}
	second.Release()
}

func TestPlaybackLimiterMediaStreamSharesOneUnitPerAccountAndServer(t *testing.T) {
	limiter := NewPlaybackLimiter()
	reservation, ok := limiter.TryReserve("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("alice's PlaybackInfo reservation was rejected on an idle server")
	}

	// Actual delivery joins the same account's reserved unit. It must neither be
	// refused against its own occupation nor make the account count twice.
	media, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("alice's media stream was rejected against her own reservation")
	}
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d with reservation and delivery active, want 1", got)
	}
	if _, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1); ok {
		t.Fatal("bob's media stream was admitted while alice's unit was live")
	}

	// Releasing the reservation after delivery started must not free the unit
	// while the actual response is still open.
	limiter.ReleaseReservation(reservation)
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d after reservation release during delivery, want 1", got)
	}

	// The same account may obtain a new reservation while its delivery is in
	// flight. Both paths still share one counted unit and other accounts remain
	// excluded.
	next, ok := limiter.TryReserve("alice", "server", "item-b", 1)
	if !ok {
		t.Fatal("alice's next reservation was rejected against her own delivery")
	}
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d with re-reservation and delivery active, want 1", got)
	}
	if _, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1); ok {
		t.Fatal("bob was admitted while alice held both paths")
	}
	media.Release()
	limiter.ReleaseReservation(next)
}

func TestPlaybackLimiterMediaStreamActivityAndStaleLease(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	limiter := NewPlaybackLimiter()
	limiter.nowFn = func() time.Time { return now }

	first, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("first stream rejected")
	}
	first.Release()

	second, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("reconnect within grace rejected")
	}
	now = now.Add(time.Minute)
	second.Activity()

	// The old lease belongs to a removed slot and cannot confirm or release the
	// replacement acquired later.
	first.Activity()
	if first.Release() {
		t.Fatal("stale lease reported that it released the replacement slot")
	}
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d after stale lease operations, want 1", got)
	}

	second.Release()
	now = now.Add(mediaStreamReconnectGrace - time.Second)
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d one second before refreshed grace expiry, want 1", got)
	}
	now = now.Add(time.Second)
	if got := limiter.CountForServer("server"); got != 0 {
		t.Fatalf("CountForServer = %d at refreshed grace expiry, want 0", got)
	}
}

func TestPlaybackLimiterVerifiedStopEndsMediaGrace(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	limiter := NewPlaybackLimiter()
	limiter.nowFn = func() time.Time { return now }

	reservation, ok := limiter.TryReserve("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("reservation rejected")
	}
	limiter.BindReservationPlaySession(reservation, "play-a")
	identity := playbackSessionIdentity{SessionID: "tv", PlaySessionID: "play-a"}
	if verdict := limiter.ClaimStarted("alice", "server", "item-a", identity); !verdict.Accepted {
		t.Fatalf("start rejected: %#v", verdict)
	}
	media, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("media delivery rejected")
	}
	media.Activity()
	media.Release()
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d before stop, want 1", got)
	}
	if verdict := limiter.StoppedRelease("alice", "server", "item-a", identity); !verdict.Release {
		t.Fatalf("verified stop did not release: %#v", verdict)
	}
	if got := limiter.CountForServer("server"); got != 0 {
		t.Fatalf("CountForServer = %d after verified stop, want 0", got)
	}
	next, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1)
	if !ok {
		t.Fatal("next user was not admitted after the verified stop")
	}
	next.Release()
}

func TestPlaybackLimiterVerifiedStopKeepsOnlyInFlightDeliveryCounted(t *testing.T) {
	limiter := NewPlaybackLimiter()
	reservation, ok := limiter.TryReserve("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("reservation rejected")
	}
	limiter.BindReservationPlaySession(reservation, "play-a")
	identity := playbackSessionIdentity{SessionID: "tv", PlaySessionID: "play-a"}
	limiter.ClaimStarted("alice", "server", "item-a", identity)
	media, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("media delivery rejected")
	}
	if verdict := limiter.StoppedRelease("alice", "server", "item-a", identity); !verdict.Release {
		t.Fatalf("verified stop did not release session: %#v", verdict)
	}
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d while stopped response is still open, want 1", got)
	}
	if _, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1); ok {
		t.Fatal("bob was admitted while alice's response was still transmitting")
	}
	if _, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1); ok {
		t.Fatal("a new request revived delivery that the verified stop retired")
	}
	media.Release()
	if got := limiter.CountForServer("server"); got != 0 {
		t.Fatalf("CountForServer = %d after stopped response closed, want 0", got)
	}
	bob, ok := limiter.beginMediaStreamRead("bob", "server", "item-b", 1)
	if !ok {
		t.Fatal("bob was not admitted after the stopped response closed")
	}
	bob.Release()
}

func TestPlaybackLimiterDeliveryOnlyStopEndsGraceForSameItem(t *testing.T) {
	limiter := NewPlaybackLimiter()
	media, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("delivery-only request rejected")
	}
	media.Activity()
	media.Release()

	if verdict := limiter.StoppedRelease("alice", "server", "item-old", playbackSessionIdentity{}); verdict.Release {
		t.Fatalf("stop for another item released the delivery: %#v", verdict)
	}
	if got := limiter.CountForServer("server"); got != 1 {
		t.Fatalf("CountForServer = %d after unrelated stop, want 1", got)
	}
	if verdict := limiter.StoppedRelease("alice", "server", "item-a", playbackSessionIdentity{}); !verdict.Release {
		t.Fatalf("matching stop did not release delivery-only grace: %#v", verdict)
	}
	if got := limiter.CountForServer("server"); got != 0 {
		t.Fatalf("CountForServer = %d after matching stop, want 0", got)
	}
}

func TestPlaybackLimiterSnapshotIncludesMediaStream(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	limiter := NewPlaybackLimiter()
	limiter.nowFn = func() time.Time { return now }

	lease, ok := limiter.beginMediaStreamRead("alice", "server", "item-a", 1)
	if !ok {
		t.Fatal("stream rejected")
	}
	units, snapshotNow := limiter.Snapshot()
	if !snapshotNow.Equal(now) || len(units) != 1 || units[0].MediaStream == nil {
		t.Fatalf("Snapshot = %#v at %v, want one media-stream unit", units, snapshotNow)
	}
	media := units[0].MediaStream
	if media.ItemID != "item-a" || media.InFlight != 1 || media.Confirmed || !media.ExpiresAt.IsZero() {
		t.Fatalf("in-flight snapshot = %#v", media)
	}

	now = now.Add(time.Minute)
	lease.Activity()
	lease.Release()
	units, _ = limiter.Snapshot()
	if len(units) != 1 || units[0].MediaStream == nil {
		t.Fatalf("Snapshot after delivery = %#v, want one media-stream unit", units)
	}
	media = units[0].MediaStream
	if !media.Confirmed || media.InFlight != 0 || !media.ExpiresAt.Equal(now.Add(mediaStreamReconnectGrace)) {
		t.Fatalf("confirmed snapshot = %#v", media)
	}
}
