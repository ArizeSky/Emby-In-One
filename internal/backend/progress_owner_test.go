// progress_owner_test.go covers B-1: the concurrency-slot verdict and the
// per-item local progress ownership are separate decisions.
//
// Every case asserts both sides: the local position in the WatchStore and the
// slot state (owner, version, heartbeat, release count) or, for registry-level
// cases, the progress-owner state (owner attempt, start order, attempt
// lifecycle).
package backend

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// progressOwnerUpstream is a dumb upstream that accepts every playback report.
func progressOwnerUpstream(t *testing.T) string {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	return upstream.URL
}

// progressOwnerApp is an App wired for handler-level progress-owner tests: one
// regular user, one upstream server with maxConcurrent=1, and two virtual items.
type progressOwnerApp struct {
	app      *App
	handler  http.Handler
	token    string
	userID   string
	serverID string
	itemX    string
	itemY    string
}

func newProgressOwnerApp(t *testing.T, upstreamURL string) *progressOwnerApp {
	t.Helper()
	fixture := &progressOwnerApp{}
	withTempAppConfig(t, playbackLimiterConfig(upstreamURL), func(app *App, handler http.Handler) {
		fixture.app = app
		fixture.handler = handler
		fixture.token = createRegularUser(t, handler)
		fixture.userID = watchUserID(t, app, "child")
		fixture.serverID = app.Upstream.Clients()[0].ID
		fixture.itemX = app.IDStore.GetOrCreateVirtualID("item-x", fixture.serverID)
		fixture.itemY = app.IDStore.GetOrCreateVirtualID("item-y", fixture.serverID)
	})
	if fixture.app == nil {
		t.Fatal("progress-owner fixture was not initialized")
	}
	return fixture
}

// reserveAndBind plays the PlaybackInfo part of a real negotiation: it reserves
// the (user, server) concurrency unit for an item and binds the PlaySessionId the
// response would hand to the client.
func (f *progressOwnerApp) reserveAndBind(t *testing.T, item string, playSessionID string) {
	t.Helper()
	reservation, ok := f.app.PlaybackLimiter.TryReserve(f.userID, f.serverID, item, 1)
	if !ok {
		t.Fatalf("PlaybackInfo reservation for %s was rejected", item)
	}
	if playSessionID != "" {
		f.app.PlaybackLimiter.BindReservationPlaySession(reservation, playSessionID)
	}
}

func progressOwnerBody(item string, identity playbackSessionIdentity, position int64) map[string]any {
	body := map[string]any{"ItemId": item, "RunTimeTicks": 100000}
	if identity.SessionID != "" {
		body["SessionId"] = identity.SessionID
	}
	if identity.PlaySessionID != "" {
		body["PlaySessionId"] = identity.PlaySessionID
	}
	if position >= 0 {
		body["PositionTicks"] = position
	}
	return body
}

func (f *progressOwnerApp) sessionEvent(t *testing.T, path, item string, identity playbackSessionIdentity, position int64) *httptest.ResponseRecorder {
	t.Helper()
	rr := doAuthJSON(t, f.handler, http.MethodPost, path, progressOwnerBody(item, identity, position), f.token)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("%s %s: status = %d, body=%s", path, item, rr.Code, rr.Body.String())
	}
	return rr
}

func (f *progressOwnerApp) started(t *testing.T, item string, identity playbackSessionIdentity, position int64) {
	t.Helper()
	f.sessionEvent(t, "/Sessions/Playing", item, identity, position)
}

func (f *progressOwnerApp) progress(t *testing.T, item string, identity playbackSessionIdentity, position int64) {
	t.Helper()
	f.sessionEvent(t, "/Sessions/Playing/Progress", item, identity, position)
}

func (f *progressOwnerApp) stopped(t *testing.T, item string, identity playbackSessionIdentity, position int64) {
	t.Helper()
	f.sessionEvent(t, "/Sessions/Playing/Stopped", item, identity, position)
}

// storedPosition reads the local position of an item; -1 means no record.
func (f *progressOwnerApp) storedPosition(t *testing.T, item string) int64 {
	t.Helper()
	progress, err := f.app.WatchStore.GetProgress(f.userID, item)
	if err != nil {
		t.Fatalf("read local progress of %s: %v", item, err)
	}
	if progress == nil {
		return -1
	}
	return progress.PositionTicks
}

// slot copies the concurrency unit of the fixture user under the limiter lock.
func (f *progressOwnerApp) slot(t *testing.T) (streamEntry, bool) {
	t.Helper()
	f.app.PlaybackLimiter.mu.Lock()
	defer f.app.PlaybackLimiter.mu.Unlock()
	entry := f.app.PlaybackLimiter.streams[streamKey{UserID: f.userID, ServerID: f.serverID}]
	if entry == nil {
		return streamEntry{}, false
	}
	return *entry, true
}

func (f *progressOwnerApp) slotCount(t *testing.T) int {
	t.Helper()
	return f.app.PlaybackLimiter.CountForServer(f.serverID)
}

// ownerState copies the progress-owner state of one item under the tracker lock:
// the owner attempt, the item's highest confirmed start order and a copy of each
// remembered attempt.
type progressOwnerState struct {
	owner    progressAttemptID
	seq      uint64
	attempts []progressAttempt
	found    bool
}

func (s progressOwnerState) ownerAttempt() *progressAttempt {
	for i := range s.attempts {
		if s.attempts[i].ID == s.owner {
			return &s.attempts[i]
		}
	}
	return nil
}

func (f *progressOwnerApp) ownerState(t *testing.T, item string) progressOwnerState {
	t.Helper()
	tracker := f.app.sessionEvents
	if tracker == nil {
		t.Fatal("app has no progress-owner tracker")
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	state := tracker.items[progressItemKey{UserID: f.userID, ItemID: item}]
	if state == nil {
		return progressOwnerState{}
	}
	result := progressOwnerState{owner: state.OwnerAttempt, seq: state.OwnerStartSeq, found: true}
	for _, attempt := range state.Attempts {
		result.attempts = append(result.attempts, *attempt)
	}
	return result
}

// TestProgressOwnerCrossItemProgressSurvivesSlotTakeover is the regression B-1
// fixes: the same user plays item X on device A and item Y on device B. Both
// starts share the single (user, server) concurrency unit, but X and Y are two
// local progress keys, so A's later progress of X must still be stored.
func TestProgressOwnerCrossItemProgressSurvivesSlotTakeover(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	deviceA := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: "play-x"}
	deviceB := playbackSessionIdentity{SessionID: "device-b", PlaySessionID: "play-y"}

	// Device A negotiates and starts item X: it owns the unit and X's progress.
	f.reserveAndBind(t, f.itemX, deviceA.PlaySessionID)
	f.started(t, f.itemX, deviceA, 1000)
	slot, ok := f.slot(t)
	if !ok || !slot.liveClaim() || !slot.Claim.matches(deviceA) || slot.ItemID != f.itemX {
		t.Fatalf("device A does not own the unit after its start: %#v", slot)
	}
	versionBefore := slot.Version
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("slot count = %d, want 1 while device A plays", got)
	}
	if got := f.storedPosition(t, f.itemX); got != 1000 {
		t.Fatalf("X position = %d, want 1000", got)
	}
	xBefore := f.ownerState(t, f.itemX)
	if !xBefore.found || len(xBefore.attempts) != 1 {
		t.Fatalf("X attempt state = %#v", xBefore)
	}

	// Device B negotiates item Y on the same server: the same user reuses the
	// unit, so the takeover bumps the version and B's start becomes its claim.
	f.reserveAndBind(t, f.itemY, deviceB.PlaySessionID)
	f.started(t, f.itemY, deviceB, 2000)
	slot, ok = f.slot(t)
	if !ok || !slot.liveClaim() || !slot.Claim.matches(deviceB) || slot.ItemID != f.itemY {
		t.Fatalf("the unit did not move to device B's item: %#v", slot)
	}
	if slot.Version == versionBefore {
		t.Fatalf("the takeover kept the old slot version %d", slot.Version)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("slot count = %d after the second item, want 1 (one unit per user+server)", got)
	}
	if got := f.storedPosition(t, f.itemY); got != 2000 {
		t.Fatalf("Y position = %d, want 2000", got)
	}
	heartbeat := slot.LastHeartbeat

	// The regression: device A's progress of item X still reaches the store even
	// though the concurrency unit now belongs to device B and item Y.
	f.progress(t, f.itemX, deviceA, 2500)
	if got := f.storedPosition(t, f.itemX); got != 2500 {
		t.Fatalf("X position = %d after device A's progress, want 2500", got)
	}
	xAfter := f.ownerState(t, f.itemX)
	if xAfter.owner != xBefore.owner || xAfter.seq != xBefore.seq || len(xAfter.attempts) != 1 {
		t.Fatalf("X ownership changed on the other item's progress: before=%#v after=%#v", xBefore, xAfter)
	}
	if owner := xAfter.ownerAttempt(); owner == nil || !owner.LastSeen.After(xBefore.attempts[0].LastSeen) {
		t.Fatalf("X's attempt was not refreshed by its own progress: %#v", xAfter.attempts)
	}

	// Writing X's progress is not a slot claim: the unit keeps device B's claim,
	// its version, its heartbeat and its release count.
	slot, ok = f.slot(t)
	if !ok || !slot.liveClaim() || !slot.Claim.matches(deviceB) || slot.ItemID != f.itemY {
		t.Fatalf("X's progress took the concurrency unit over: %#v", slot)
	}
	if !slot.LastHeartbeat.Equal(heartbeat) {
		t.Fatalf("X's progress refreshed the unit that item Y owns: %v != %v", slot.LastHeartbeat, heartbeat)
	}
	if slot.Version != versionBefore+1 {
		t.Fatalf("slot version = %d, want one takeover after %d", slot.Version, versionBefore)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("slot count = %d after X's progress, want 1", got)
	}
}

// TestProgressOwnerSameItemNewStartSupersedes: device B's start supersedes
// device A's on the same item. A's late progress and stop are ignored (locally
// and at the slot), and the stored position stays B's.
func TestProgressOwnerSameItemNewStartSupersedes(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	deviceA := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: "play-a"}
	deviceB := playbackSessionIdentity{SessionID: "device-b", PlaySessionID: "play-b"}

	f.reserveAndBind(t, f.itemX, deviceA.PlaySessionID)
	f.started(t, f.itemX, deviceA, 1000)
	ownerA := f.ownerState(t, f.itemX)
	if !ownerA.found || len(ownerA.attempts) != 1 {
		t.Fatalf("device A attempt state = %#v", ownerA)
	}

	// A same-item renegotiation for device B freezes A's slot claim; B's start
	// claims the unit and takes the item's progress over.
	f.reserveAndBind(t, f.itemX, deviceB.PlaySessionID)
	f.started(t, f.itemX, deviceB, 2000)
	slot, ok := f.slot(t)
	if !ok || !slot.liveClaim() || !slot.Claim.matches(deviceB) {
		t.Fatalf("device B does not own the unit: %#v", slot)
	}
	if got := f.storedPosition(t, f.itemX); got != 2000 {
		t.Fatalf("position = %d after device B's start, want 2000", got)
	}
	ownerB := f.ownerState(t, f.itemX)
	if ownerB.owner == ownerA.owner || ownerB.seq <= ownerA.seq || len(ownerB.attempts) != 2 {
		t.Fatalf("device B did not become the progress owner: A=%#v B=%#v", ownerA, ownerB)
	}
	heartbeat := slot.LastHeartbeat

	// Device A's late progress is not the owner's: no local write and no slot
	// refresh.
	f.progress(t, f.itemX, deviceA, 3000)
	if got := f.storedPosition(t, f.itemX); got != 2000 {
		t.Fatalf("superseded progress moved the position to %d, want 2000", got)
	}
	slot, ok = f.slot(t)
	if !ok || !slot.LastHeartbeat.Equal(heartbeat) || !slot.Claim.matches(deviceB) {
		t.Fatalf("superseded progress refreshed the unit: %#v", slot)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("slot count = %d after the superseded progress, want 1", got)
	}

	// Device A's late stop is ignored too: it must not overwrite the final
	// position and must not release device B's unit.
	f.stopped(t, f.itemX, deviceA, 3500)
	if got := f.storedPosition(t, f.itemX); got != 2000 {
		t.Fatalf("superseded stop moved the position to %d, want 2000", got)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("superseded stop released the new unit: count=%d", got)
	}

	// Device B's own progress and stop still work, and B's stop is the single
	// release.
	f.progress(t, f.itemX, deviceB, 4000)
	if got := f.storedPosition(t, f.itemX); got != 4000 {
		t.Fatalf("owner progress = %d, want 4000", got)
	}
	f.stopped(t, f.itemX, deviceB, 4500)
	if got := f.storedPosition(t, f.itemX); got != 4500 {
		t.Fatalf("final position = %d, want 4500", got)
	}
	if got := f.slotCount(t); got != 0 {
		t.Fatalf("slot count = %d after the owner's stop, want 0", got)
	}
	final := f.ownerState(t, f.itemX)
	if owner := final.ownerAttempt(); owner == nil || owner.State != progressAttemptClosed || !owner.Stopped {
		t.Fatalf("owner attempt after the stop = %#v", owner)
	}
}

// TestProgressOwnerSameDeviceReplayIsNewAttempt: the same device replaying the
// same item keeps the SessionId and gets a new PlaySessionId. That is a new
// attempt, and the old attempt's late progress is ignored.
func TestProgressOwnerSameDeviceReplayIsNewAttempt(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	first := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play-1"}
	replay := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play-2"}

	f.reserveAndBind(t, f.itemX, first.PlaySessionID)
	f.started(t, f.itemX, first, 500)
	before := f.ownerState(t, f.itemX)

	// The replay negotiates again (same item, same device, new PlaySessionId).
	f.reserveAndBind(t, f.itemX, replay.PlaySessionID)
	f.started(t, f.itemX, replay, 700)
	if got := f.storedPosition(t, f.itemX); got != 700 {
		t.Fatalf("position = %d after the replay, want 700", got)
	}
	after := f.ownerState(t, f.itemX)
	if after.owner == before.owner || after.seq <= before.seq || len(after.attempts) != 2 {
		t.Fatalf("the replay did not create a new owner: before=%#v after=%#v", before, after)
	}
	slot, ok := f.slot(t)
	if !ok || !slot.Claim.matches(replay) || !slot.liveClaim() {
		t.Fatalf("the replay did not own the slot: %#v", slot)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("slot count = %d after the replay, want 1", got)
	}

	// The old attempt's late progress is not the same attempt any more.
	f.progress(t, f.itemX, first, 900)
	if got := f.storedPosition(t, f.itemX); got != 700 {
		t.Fatalf("old attempt moved the position to %d, want 700", got)
	}
	// The replay is still the owner.
	f.progress(t, f.itemX, replay, 1000)
	if got := f.storedPosition(t, f.itemX); got != 1000 {
		t.Fatalf("replay progress = %d, want 1000", got)
	}
}

// TestProgressOwnerLateStartAnswerCannotStealOwnership: the admission order is
// taken before the upstream request, so a slow 2xx of an older start cannot take
// the item from a newer start that was confirmed first.
func TestProgressOwnerLateStartAnswerCannotStealOwnership(t *testing.T) {
	var starts atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodPost && r.URL.Path == "/Sessions/Playing":
			if starts.Add(1) == 1 {
				once.Do(func() { close(firstStarted) })
				<-releaseFirst
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(upstream.Close)
	f := newProgressOwnerApp(t, upstream.URL)
	deviceA := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: "play-a"}
	deviceB := playbackSessionIdentity{SessionID: "device-b", PlaySessionID: "play-b"}

	f.reserveAndBind(t, f.itemX, deviceA.PlaySessionID)
	payload, err := json.Marshal(progressOwnerBody(f.itemX, deviceA, 999))
	if err != nil {
		t.Fatalf("marshal start body: %v", err)
	}
	slowRequest := httptest.NewRequest(http.MethodPost, "/Sessions/Playing", bytes.NewReader(payload))
	slowRequest.Header.Set("Content-Type", "application/json")
	slowRequest.Header.Set("X-Emby-Token", f.token)
	slowResponse := httptest.NewRecorder()
	slowDone := make(chan struct{})
	go func() {
		f.handler.ServeHTTP(slowResponse, slowRequest)
		close(slowDone)
	}()
	<-firstStarted

	// Device B starts while device A's answer is still in flight. B's admission
	// order is the later one and its start is the first to be confirmed.
	f.reserveAndBind(t, f.itemX, deviceB.PlaySessionID)
	f.started(t, f.itemX, deviceB, 2000)
	if got := f.storedPosition(t, f.itemX); got != 2000 {
		t.Fatalf("position = %d after device B's start, want 2000", got)
	}

	close(releaseFirst)
	<-slowDone
	if slowResponse.Code != http.StatusNoContent {
		t.Fatalf("the slow start answered %d, want 204", slowResponse.Code)
	}
	// Device A's late 2xx confirmed an older admission order: it must not take the
	// item's progress over, so the stored position stays B's.
	if got := f.storedPosition(t, f.itemX); got != 2000 {
		t.Fatalf("the late start moved the position to %d, want 2000", got)
	}
	state := f.ownerState(t, f.itemX)
	owner := state.ownerAttempt()
	if owner == nil || !owner.Identity.matches(deviceB) {
		t.Fatalf("the late start took the progress ownership: %#v", state)
	}
	if len(state.attempts) != 2 {
		t.Fatalf("attempt count = %d, want both starts tracked", len(state.attempts))
	}
	slot, ok := f.slot(t)
	if !ok || !slot.liveClaim() || !slot.Claim.matches(deviceB) {
		t.Fatalf("the late start answered its slot decision on the newer unit: %#v", slot)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("slot count = %d, want 1", got)
	}
}

// TestProgressOwnerDuplicateStartReusesAttempt: a repeated Started of the same
// attempt creates neither a second owner nor a second slot claim.
func TestProgressOwnerDuplicateStartReusesAttempt(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	identity := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play"}

	f.reserveAndBind(t, f.itemX, identity.PlaySessionID)
	f.started(t, f.itemX, identity, 100)
	before := f.ownerState(t, f.itemX)
	slotBefore, ok := f.slot(t)
	if !ok {
		t.Fatal("the first start did not create the unit")
	}
	heartbeat := slotBefore.LastHeartbeat

	f.started(t, f.itemX, identity, 200)
	after := f.ownerState(t, f.itemX)
	if after.owner != before.owner || after.seq != before.seq || len(after.attempts) != 1 {
		t.Fatalf("the duplicate start created another owner: before=%#v after=%#v", before, after)
	}
	if got := f.storedPosition(t, f.itemX); got != 200 {
		t.Fatalf("position = %d after the duplicate start, want 200 (same attempt)", got)
	}
	slotAfter, ok := f.slot(t)
	if !ok || slotAfter.Version != slotBefore.Version || !slotAfter.Claim.matches(identity) {
		t.Fatalf("the duplicate start changed the slot: before=%#v after=%#v", slotBefore, slotAfter)
	}
	if slotAfter.LastHeartbeat.Before(heartbeat) {
		t.Fatalf("the duplicate start moved the heartbeat back: %v < %v", slotAfter.LastHeartbeat, heartbeat)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("slot count = %d after the duplicate start, want 1", got)
	}
}

// TestProgressOwnerPendingStartDoesNotOwnProgress: a start that passed the local
// checks but has no upstream answer yet owns nothing, and an accepted start of
// the same attempt then owns it.
func TestProgressOwnerPendingStartDoesNotOwnProgress(t *testing.T) {
	tracker := newSessionEventTracker()
	identity := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play"}
	admission := tracker.AdmitStart("user", "item", identity, "")
	if !admission.registered {
		t.Fatal("the pending start was not admitted")
	}

	wrote := false
	if tracker.WithCommit("user", "item", progressOwnerEvent{Kind: playbackEventStarted, Identity: identity}, func() bool {
		wrote = true
		return true
	}) {
		t.Fatal("a pending start wrote its position")
	}
	if tracker.WithCommit("user", "item", progressOwnerEvent{Kind: playbackEventProgress, Identity: identity}, func() bool {
		wrote = true
		return true
	}) {
		t.Fatal("a pending attempt owned a progress event")
	}
	if wrote {
		t.Fatal("a pending attempt reached the store")
	}
	tracker.mu.Lock()
	item := tracker.items[progressItemKey{UserID: "user", ItemID: "item"}]
	pendingOwner := uint64(0)
	pendingSeq := uint64(0)
	if item != nil {
		pendingOwner, pendingSeq = uint64(item.OwnerAttempt), item.OwnerStartSeq
	}
	tracker.mu.Unlock()
	if pendingOwner != 0 || pendingSeq != 0 {
		t.Fatalf("pending state owns progress: owner=%d seq=%d", pendingOwner, pendingSeq)
	}

	tracker.ConfirmStart(admission)
	if !tracker.WithCommit("user", "item", progressOwnerEvent{Kind: playbackEventStarted, Identity: identity}, func() bool {
		wrote = true
		return true
	}) {
		t.Fatal("the confirmed start did not own its position")
	}
	if !wrote {
		t.Fatal("the confirmed start did not reach the store")
	}
}

// TestProgressOwnerPlaybackInfoReservationRegistersNothing: a PlaybackInfo
// reservation is a concurrency-slot claim only. It creates no progress attempt,
// so it cannot become the item's progress owner.
func TestProgressOwnerPlaybackInfoReservationRegistersNothing(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	identity := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play"}

	f.reserveAndBind(t, f.itemX, identity.PlaySessionID)
	slot, ok := f.slot(t)
	if !ok || !slot.Reserved || !slot.reservedFor(identity) {
		t.Fatalf("the reservation did not claim the slot: %#v", slot)
	}
	if state := f.ownerState(t, f.itemX); state.found || len(state.attempts) != 0 {
		t.Fatalf("PlaybackInfo registered a progress attempt: %#v", state)
	}
	if got := f.storedPosition(t, f.itemX); got != -1 {
		t.Fatalf("PlaybackInfo wrote a local position: %d", got)
	}
}

// TestProgressOwnerStoppedCommitsOnce: the stop writes the final position once,
// closes the attempt and releases the unit; later events cannot move the
// position or resurrect anything.
func TestProgressOwnerStoppedCommitsOnce(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	identity := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play"}

	f.reserveAndBind(t, f.itemX, identity.PlaySessionID)
	f.started(t, f.itemX, identity, 1000)
	f.stopped(t, f.itemX, identity, 1200)
	if got := f.storedPosition(t, f.itemX); got != 1200 {
		t.Fatalf("final position = %d, want 1200", got)
	}
	state := f.ownerState(t, f.itemX)
	owner := state.ownerAttempt()
	if owner == nil || owner.State != progressAttemptClosed || !owner.Stopped {
		t.Fatalf("the stop did not close the owning attempt: %#v", owner)
	}
	if got := f.slotCount(t); got != 0 {
		t.Fatalf("slot count = %d after the owning stop, want 0", got)
	}

	// A late progress of the closed attempt cannot move the final position and
	// does not reclaim the unit.
	f.progress(t, f.itemX, identity, 1500)
	if got := f.storedPosition(t, f.itemX); got != 1200 {
		t.Fatalf("late progress moved the final position to %d, want 1200", got)
	}
	if got := f.slotCount(t); got != 0 {
		t.Fatalf("late progress reclaimed the released unit: count=%d", got)
	}
	// A duplicate stop does not rewrite the final position either.
	f.stopped(t, f.itemX, identity, 1800)
	if got := f.storedPosition(t, f.itemX); got != 1200 {
		t.Fatalf("duplicate stop moved the final position to %d, want 1200", got)
	}
	if got := f.slotCount(t); got != 0 {
		t.Fatalf("duplicate stop changed the released unit: count=%d", got)
	}
}

// TestProgressOwnerAnonymousProgressKeepsReceiveOrder: an event without any
// identity keeps the historical receive order while no identified attempt
// exists, and can never take the item over from one.
func TestProgressOwnerAnonymousProgressKeepsReceiveOrder(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	anonymous := playbackSessionIdentity{}

	f.progress(t, f.itemX, anonymous, 100)
	if got := f.storedPosition(t, f.itemX); got != 100 {
		t.Fatalf("first anonymous progress = %d, want 100", got)
	}
	f.progress(t, f.itemX, anonymous, 200)
	if got := f.storedPosition(t, f.itemX); got != 200 {
		t.Fatalf("anonymous receive order was not kept: %d, want 200", got)
	}
	if _, ok := f.slot(t); ok {
		t.Fatal("an anonymous progress claimed a concurrency unit")
	}

	// An identified start becomes the item's progress owner.
	identity := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play"}
	f.reserveAndBind(t, f.itemX, identity.PlaySessionID)
	f.started(t, f.itemX, identity, 300)
	if got := f.storedPosition(t, f.itemX); got != 300 {
		t.Fatalf("identified start position = %d, want 300", got)
	}
	slot, ok := f.slot(t)
	if !ok || !slot.liveClaim() || !slot.Claim.matches(identity) {
		t.Fatalf("the identified start did not own the unit: %#v", slot)
	}
	heartbeat := slot.LastHeartbeat

	f.progress(t, f.itemX, anonymous, 400)
	if got := f.storedPosition(t, f.itemX); got != 300 {
		t.Fatalf("anonymous progress took an identified owner's item over: %d, want 300", got)
	}
	slot, ok = f.slot(t)
	if !ok || !slot.LastHeartbeat.Equal(heartbeat) || !slot.Claim.matches(identity) {
		t.Fatalf("anonymous progress changed the identified unit: %#v", slot)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("slot count = %d, want 1", got)
	}
}

// TestProgressOwnerRegistryCapacityKeepsActiveOwner: the bounded registry never
// evicts an active owner to make room. Capacity pressure refuses the new attempt
// and reports it instead.
func TestProgressOwnerRegistryCapacityKeepsActiveOwner(t *testing.T) {
	tracker := newSessionEventTracker()
	ownerIdentity := playbackSessionIdentity{SessionID: "owner", PlaySessionID: "owner-play"}
	owner := tracker.AdmitStart("user", "active-item", ownerIdentity, "")
	tracker.ConfirmStart(owner)
	if !tracker.WithCommit("user", "active-item", progressOwnerEvent{Kind: playbackEventProgress, Identity: ownerIdentity}, func() bool { return true }) {
		t.Fatal("the active owner's first progress was rejected")
	}

	filled := 0
	for i := 0; i < maxProgressOwnerAttempts+10; i++ {
		admission := tracker.AdmitStart("user", "item-"+strconv.Itoa(i), playbackSessionIdentity{SessionID: "session-" + strconv.Itoa(i)}, "")
		if !admission.registered {
			if !admission.refused {
				t.Fatalf("admission %d was dropped without reporting the capacity refusal", i)
			}
			break
		}
		tracker.ConfirmStart(admission)
		filled++
	}
	if filled == 0 {
		t.Fatal("the registry refused every new attempt")
	}
	if got := tracker.capacityRefusals(); got == 0 {
		t.Fatal("the capacity refusal was not reported")
	}

	// The active owner is still the owner and still writes its progress.
	if !tracker.WithCommit("user", "active-item", progressOwnerEvent{Kind: playbackEventProgress, Identity: ownerIdentity}, func() bool { return true }) {
		t.Fatal("filling the registry evicted the active owner")
	}
	tracker.mu.Lock()
	item := tracker.items[progressItemKey{UserID: "user", ItemID: "active-item"}]
	attemptCount := len(tracker.attempts)
	ownerAttempt := (*progressAttempt)(nil)
	if item != nil {
		ownerAttempt = tracker.attempts[item.OwnerAttempt]
	}
	tracker.mu.Unlock()
	if attemptCount != maxProgressOwnerAttempts {
		t.Fatalf("registry holds %d attempts, want the bound %d", attemptCount, maxProgressOwnerAttempts)
	}
	if ownerAttempt == nil || !ownerAttempt.acceptsProgress() || !ownerAttempt.Identity.matches(ownerIdentity) {
		t.Fatalf("the active owner was not preserved: %#v", ownerAttempt)
	}

	// A new attempt is refused, never admitted by evicting the owner.
	refused := tracker.AdmitStart("user", "another-item", playbackSessionIdentity{SessionID: "another"}, "")
	if refused.registered || !refused.refused {
		t.Fatalf("registry admitted a new attempt while full: %#v", refused)
	}
	// Expired attempts are evicted first: after the idle TTL the new attempt fits
	// without touching the owner (which was refreshed by its own progress last).
	tracker.mu.Lock()
	for _, attempt := range tracker.attempts {
		if attempt.Item.ItemID != "active-item" {
			attempt.LastSeen = time.Now().Add(-progressOwnerIdleTTL - time.Minute)
		}
	}
	tracker.mu.Unlock()
	tracker.now = time.Now
	admission := tracker.AdmitStart("user", "another-item", playbackSessionIdentity{SessionID: "another"}, "")
	if !admission.registered {
		t.Fatal("an evictable expired registry did not accept a new attempt")
	}
}

// TestProgressOwnerPlayingItemsDeleteStopClosesAttempt: the legacy stop
// compatibility route (DELETE /Users/{userId}/PlayingItems/{itemId}) takes part
// in the same progress-owner rules: it closes the owning attempt without
// inventing a position, so a later event cannot move the stored position.
func TestProgressOwnerPlayingItemsDeleteStopClosesAttempt(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	identity := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play"}

	f.reserveAndBind(t, f.itemX, identity.PlaySessionID)
	f.started(t, f.itemX, identity, 1000)
	slotBefore, ok := f.slot(t)
	if !ok || !slotBefore.liveClaim() {
		t.Fatalf("the start did not own the unit: %#v", slotBefore)
	}

	path := "/Users/" + f.app.Auth.ProxyUserID() + "/PlayingItems/" + f.itemX +
		"?PlaySessionId=" + url.QueryEscape(identity.PlaySessionID)
	rr := doAuthJSON(t, f.handler, http.MethodDelete, path, nil, f.token)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("PlayingItems DELETE status = %d, body=%s", rr.Code, rr.Body.String())
	}
	state := f.ownerState(t, f.itemX)
	owner := state.ownerAttempt()
	if owner == nil || owner.State != progressAttemptClosed {
		t.Fatalf("the DELETE did not close the owning attempt: %#v", owner)
	}
	if owner.Stopped {
		t.Fatal("the DELETE pretended a final position was saved")
	}
	if got := f.storedPosition(t, f.itemX); got != 1000 {
		t.Fatalf("the DELETE invented a position: %d, want 1000", got)
	}
	// The DELETE route owns no slot decision of its own: the unit it never
	// released is still the start's, unchanged.
	slotAfter, ok := f.slot(t)
	if !ok || slotAfter.Version != slotBefore.Version || !slotAfter.Claim.matches(identity) {
		t.Fatalf("the DELETE route changed the slot: before=%#v after=%#v", slotBefore, slotAfter)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("slot count = %d after the DELETE, want 1", got)
	}

	// The closed attempt no longer owns progress: a late progress leaves the
	// stored position and the unit alone.
	f.progress(t, f.itemX, identity, 1500)
	if got := f.storedPosition(t, f.itemX); got != 1000 {
		t.Fatalf("late progress after the DELETE moved the position to %d", got)
	}
	if got := f.slotCount(t); got != 1 {
		t.Fatalf("late progress after the DELETE changed the slot count: %d", got)
	}
	// A late stop still releases the unit by the limiter's own rules (the event
	// proves it owns the claim), but it cannot write the closed attempt's
	// position: the two decisions stay separate.
	f.stopped(t, f.itemX, identity, 1800)
	if got := f.storedPosition(t, f.itemX); got != 1000 {
		t.Fatalf("late stop after the DELETE moved the position to %d", got)
	}
	if got := f.slotCount(t); got != 0 {
		t.Fatalf("slot count = %d after the owning stop, want 0", got)
	}
}

// TestProgressOwnerCommitLockFencesCheckAndWrite: the ownership check, the store
// write and the bookkeeping run under one lock, so a second event of the same
// item cannot enter its write while the first one is still committing.
func TestProgressOwnerCommitLockFencesCheckAndWrite(t *testing.T) {
	tracker := newSessionEventTracker()
	identity := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play"}
	admission := tracker.AdmitStart("user", "item", identity, "")
	tracker.ConfirmStart(admission)

	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	firstDone := make(chan bool, 1)
	go func() {
		firstDone <- tracker.WithCommit("user", "item", progressOwnerEvent{Kind: playbackEventProgress, Identity: identity}, func() bool {
			close(writeStarted)
			<-releaseWrite
			return true
		})
	}()
	<-writeStarted

	secondEntered := make(chan struct{}, 1)
	secondDone := make(chan bool, 1)
	go func() {
		secondDone <- tracker.WithCommit("user", "item", progressOwnerEvent{Kind: playbackEventProgress, Identity: identity}, func() bool {
			secondEntered <- struct{}{}
			return true
		})
	}()
	select {
	case <-secondEntered:
		t.Fatal("a second commit entered its write while the first still held the commit lock")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseWrite)
	if !<-firstDone {
		t.Fatal("the first commit failed")
	}
	if !<-secondDone {
		t.Fatal("the second commit failed")
	}
	select {
	case <-secondEntered:
	default:
		t.Fatal("the second commit never ran after the lock was released")
	}
}
