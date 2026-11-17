// session_watch_event_test.go covers S9 (playback fields govern what changes, a
// missing/invalid position never overwrites the stored value, explicit 0 is a
// real position) and the B-1 per-item progress ownership that replaced the
// receive-order session gate.
package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func s9RequestBody(fields map[string]any) map[string]any {
	body := map[string]any{"ItemId": "item-1"}
	for k, v := range fields {
		body[k] = v
	}
	return body
}

func s9App(t *testing.T) (*App, string) {
	t.Helper()
	ws := newTestWatchStore(t)
	app := &App{WatchStore: ws, sessionEvents: newSessionEventTracker()}
	return app, "user-1"
}

func s9Request(userID string) *http.Request {
	req := httptest.NewRequest("POST", "/Sessions/Playing/Progress", nil)
	req = req.WithContext(context.WithValue(req.Context(), requestContextKey{}, &RequestContext{ProxyUser: &tokenInfo{Role: "user", UserID: userID}}))
	return req
}

func s9Progress(t *testing.T, app *App, userID string) *WatchProgress {
	t.Helper()
	p, err := app.WatchStore.GetProgress(userID, "item-1")
	if err != nil {
		t.Fatalf("GetProgress: %v", err)
	}
	return p
}

// s9Record drives the real local-progress commit path (ownership check + store
// write under the commit lock) for one event.
func s9Record(t *testing.T, app *App, req *http.Request, userID string, fields map[string]any, kind playbackEventKind, identity playbackSessionIdentity) bool {
	t.Helper()
	return app.recordSessionToWatchStore(req, "item-1", s9RequestBody(fields), "", kind, identity, "")
}

// TestMissingPositionDoesNotOverwriteSeed: a progress event without
// PositionTicks keeps the stored value instead of resetting it to zero.
func TestMissingPositionDoesNotOverwriteSeed(t *testing.T) {
	app, user := s9App(t)
	req := s9Request(user)
	mustSetPosition(t, app, user, 5000)

	s9Record(t, app, req, user, map[string]any{
		"RunTimeTicks": int64(3_600_000_000),
	}, playbackEventProgress, playbackSessionIdentity{})
	if got := s9Progress(t, app, user); got == nil || got.PositionTicks != 5000 {
		t.Fatalf("missing position must keep the stored value, got %#v", got)
	}
}

func mustSetPosition(t *testing.T, app *App, user string, position int64) {
	t.Helper()
	if err := app.WatchStore.RecordProgress(&WatchProgress{
		ProxyUserID: user, VirtualItemID: "item-1", PositionTicks: position,
	}); err != nil {
		t.Fatalf("seed position: %v", err)
	}
}

// TestExplicitZeroPositionApplies: an explicit 0 is a real position (rewind /
// restart), not an absent field.
func TestExplicitZeroPositionApplies(t *testing.T) {
	app, user := s9App(t)
	req := s9Request(user)
	mustSetPosition(t, app, user, 5000)

	s9Record(t, app, req, user, map[string]any{
		"PositionTicks": float64(0),
	}, playbackEventProgress, playbackSessionIdentity{})
	if got := s9Progress(t, app, user); got == nil || got.PositionTicks != 0 {
		t.Fatalf("explicit 0 must apply, got %#v", got)
	}
}

// TestNegativePositionRejected validates shape over value: a negative or
// malformed value is absent data, not "position 0".
func TestNegativePositionRejected(t *testing.T) {
	app, user := s9App(t)
	req := s9Request(user)
	mustSetPosition(t, app, user, 5000)

	s9Record(t, app, req, user, map[string]any{
		"PositionTicks": "not a number",
	}, playbackEventProgress, playbackSessionIdentity{})
	if got := s9Progress(t, app, user); got == nil || got.PositionTicks != 5000 {
		t.Fatalf("malformed position must be ignored, got %#v", got)
	}
	s9Record(t, app, req, user, map[string]any{
		"PositionTicks": -42,
	}, playbackEventProgress, playbackSessionIdentity{})
	if got := s9Progress(t, app, user); got == nil || got.PositionTicks != 5000 {
		t.Fatalf("negative position must be ignored, got %#v", got)
	}
}

// TestStoppedNearEndCompletes: a valid stop >= 90% of runtime still marks the
// item played and resets the position (existing rule, S9 keeps it).
func TestStoppedNearEndCompletes(t *testing.T) {
	app, user := s9App(t)
	req := s9Request(user)
	if err := app.WatchStore.RecordProgress(&WatchProgress{
		ProxyUserID: user, VirtualItemID: "item-1",
		PositionTicks: 950, RuntimeTicks: 1000,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	s9Record(t, app, req, user, map[string]any{
		"PositionTicks": float64(950),
		"RunTimeTicks":  float64(1000),
	}, playbackEventStopped, playbackSessionIdentity{})
	got := s9Progress(t, app, user)
	if got == nil || !got.Played || got.PositionTicks != 0 {
		t.Fatalf("stop near end must complete: %#v", got)
	}
}

// TestStoppedWithoutPositionKeepsState: a Stopped event with no position ends
// the playback but must not zero the stored position (plan S9).
func TestStoppedWithoutPositionKeepsState(t *testing.T) {
	app, user := s9App(t)
	req := s9Request(user)
	mustSetPosition(t, app, user, 500)

	s9Record(t, app, req, user, nil, playbackEventStopped, playbackSessionIdentity{})
	if got := s9Progress(t, app, user); got == nil || got.PositionTicks != 500 {
		t.Fatalf("stop without position must keep the stored position: %#v", got)
	}
}

// TestSupersededSessionGate: a newer confirmed start owns the item; a late
// progress event still carrying the old identity is dropped, and the new
// owner's event applies.
func TestSupersededSessionGate(t *testing.T) {
	app, user := s9App(t)
	req := s9Request(user)
	mustSetPosition(t, app, user, 500)

	first := app.sessionEvents.AdmitStart(user, "item-1", playbackSessionIdentity{SessionID: "sess-A"}, "")
	app.sessionEvents.ConfirmStart(first)
	if !app.sessionEvents.AcceptEvent(user, "item-1", "sess-A") {
		t.Fatal("the live session must pass")
	}
	if !s9Record(t, app, req, user, map[string]any{"SessionId": "sess-A", "PositionTicks": float64(400)}, playbackEventProgress, playbackSessionIdentity{SessionID: "sess-A"}) {
		t.Fatal("the live session's progress must be written")
	}
	if got := s9Progress(t, app, user); got == nil || got.PositionTicks != 400 {
		t.Fatalf("live session event must apply: %#v", got)
	}

	second := app.sessionEvents.AdmitStart(user, "item-1", playbackSessionIdentity{SessionID: "sess-B"}, "")
	app.sessionEvents.ConfirmStart(second)
	if app.sessionEvents.AcceptEvent(user, "item-1", "sess-A") {
		t.Fatal("a superseded session must be refused")
	}
	if s9Record(t, app, req, user, map[string]any{"SessionId": "sess-A", "PositionTicks": float64(0)}, playbackEventProgress, playbackSessionIdentity{SessionID: "sess-A"}) {
		t.Fatal("a superseded session's progress must not be written")
	}
	if got := s9Progress(t, app, user); got == nil || got.PositionTicks != 400 {
		t.Fatalf("late event from superseded session must not overwrite: %#v", got)
	}
	if !s9Record(t, app, req, user, map[string]any{"SessionId": "sess-B", "PositionTicks": float64(120)}, playbackEventProgress, playbackSessionIdentity{SessionID: "sess-B"}) {
		t.Fatal("the new owner's progress must be written")
	}
	if got := s9Progress(t, app, user); got == nil || got.PositionTicks != 120 {
		t.Fatalf("live session event must apply: %#v", got)
	}
}

// TestProgressOwnerTrackerExpiryAndBound: attempts expire after the idle TTL,
// and the bounded registry refuses a new attempt instead of evicting an active
// owner.
func TestProgressOwnerTrackerExpiryAndBound(t *testing.T) {
	now := time.Now()
	tracker := newSessionEventTracker()
	tracker.now = func() time.Time { return now }

	first := tracker.AdmitStart("u", "item", playbackSessionIdentity{SessionID: "s1"}, "")
	tracker.ConfirmStart(first)
	now = now.Add(progressOwnerIdleTTL + time.Minute)
	// After the TTL the expired attempt is gone, so a progress event may establish
	// a fresh provisional record.
	if !tracker.WithCommit("u", "item", progressOwnerEvent{Kind: playbackEventProgress, Identity: playbackSessionIdentity{SessionID: "s2"}}, func() bool { return true }) {
		t.Fatal("after the idle TTL a new progress record must be accepted")
	}

	filled := 0
	for i := 0; i < maxProgressOwnerAttempts+10; i++ {
		admission := tracker.AdmitStart("u", "item-"+strconv.Itoa(i), playbackSessionIdentity{SessionID: "sess-" + strconv.Itoa(i)}, "")
		if !admission.registered {
			if !admission.refused {
				t.Fatalf("refused admission %d did not report the capacity refusal", i)
			}
			break
		}
		tracker.ConfirmStart(admission)
		filled++
	}
	tracker.mu.Lock()
	count := len(tracker.attempts)
	tracker.mu.Unlock()
	if count != maxProgressOwnerAttempts {
		t.Fatalf("registry holds %d attempts, want the bound %d", count, maxProgressOwnerAttempts)
	}
	if filled == 0 {
		t.Fatal("the registry refused every attempt")
	}
	// The attempt of the first item still owns its progress: filling the registry
	// never evicts a protected owner.
	if !tracker.WithCommit("u", "item", progressOwnerEvent{Kind: playbackEventProgress, Identity: playbackSessionIdentity{SessionID: "s2"}}, func() bool { return true }) {
		t.Fatal("filling the registry dropped an active owner's progress")
	}
}
