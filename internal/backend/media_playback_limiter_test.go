package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// playbackLimiterConfig is singleUpstreamConfig with a per-server concurrency limit.
// maxConcurrent only applies to non-admin users, so these tests always authenticate
// as a regular account.
func playbackLimiterConfig(url string) string {
	return `server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "proxy"
timeouts:
  api: 30000
  global: 15000
  login: 10000
  healthCheck: 10000
  healthInterval: 60000
proxies: []
upstream:
  - name: "A"
    url: ` + strconv.Quote(url) + `
    username: "u1"
    password: "p1"
    maxConcurrent: 1
`
}

// FIX-10: TryStart runs before any upstream request, and the "all instances failed"
// branch answered 502 without ever releasing the slot it had just taken. The client
// retries PlaybackInfo on failure, so each failed attempt burned one more slot on a
// server that had already accepted the user, keeping them locked out for the full
// three-minute heartbeat timeout.
func TestPlaybackInfoFailureReleasesConcurrencySlot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		default:
			// Every item request fails, so base stays nil and the handler answers 502.
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		userToken := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)

		rr := doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualItem+"/PlaybackInfo", nil, userToken)
		if rr.Code != http.StatusBadGateway {
			t.Fatalf("playback info status = %d, want 502 (body=%s)", rr.Code, rr.Body.String())
		}
		if got := app.PlaybackLimiter.CountForServer(serverID); got != 0 {
			t.Fatalf("concurrency slot leaked: CountForServer = %d, want 0 after a failed PlaybackInfo", got)
		}

		// A retry must behave identically rather than accumulating slots.
		rr = doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualItem+"/PlaybackInfo", nil, userToken)
		if rr.Code != http.StatusBadGateway {
			t.Fatalf("retry status = %d, want 502", rr.Code)
		}
		if got := app.PlaybackLimiter.CountForServer(serverID); got != 0 {
			t.Fatalf("concurrency slot leaked on retry: CountForServer = %d, want 0", got)
		}
	})
}

// The success path must still hold the slot: releasing it unconditionally would turn
// the concurrency limit into a no-op.
func TestPlaybackInfoSuccessKeepsConcurrencySlot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-a/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources":  []map[string]any{{"Id": "ms-1", "Container": "mp4"}},
				"PlaySessionId": "play-1",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		userToken := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)

		rr := doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualItem+"/PlaybackInfo", nil, userToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("playback info status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
		}
		if got := app.PlaybackLimiter.CountForServer(serverID); got != 1 {
			t.Fatalf("CountForServer = %d, want 1 while a stream is active", got)
		}
	})
}

// P1-3 end to end: device A holds the only slot of the upstream. Device B (here:
// the same signed-in user on another device) asks for PlaybackInfo on the same
// user+server, which reuses and freezes A's unit; the upstream answer fails, so
// PlaybackInfo releases the reservation it just took. The release must give A's
// unit back: A is still playing, and deleting the unit both stopped counting it
// (another user could take the last slot of a server that is actually full) and
// dropped its claim, so its Progress could no longer write the local position
// until the next PlaybackInfo.
func TestPlaybackInfoFailedTakeoverKeepsPlayingSlot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-a/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources":  []map[string]any{{"Id": "ms-a", "Container": "mp4"}},
				"PlaySessionId": "play-a",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-b/PlaybackInfo":
			// The takeover negotiation fails: nothing will play, so it releases.
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		userToken := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		virtualA := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		virtualB := app.IDStore.GetOrCreateVirtualID("item-b", serverID)
		key := streamKey{UserID: userID, ServerID: serverID}

		// Device A reserves, starts and holds the only slot. The client keeps the
		// virtual PlaySessionId the response hands out, so that is the identity the
		// later events carry.
		rrInfo := doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualA+"/PlaybackInfo", nil, userToken)
		if rrInfo.Code != http.StatusOK {
			t.Fatalf("device A playback info status = %d, body=%s", rrInfo.Code, rrInfo.Body.String())
		}
		var info map[string]any
		if err := json.Unmarshal(rrInfo.Body.Bytes(), &info); err != nil {
			t.Fatalf("decode device A playback info: %v", err)
		}
		virtualPlaySession, _ := info["PlaySessionId"].(string)
		if virtualPlaySession == "" {
			t.Fatalf("device A playback info carried no PlaySessionId: %#v", info)
		}
		owner := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: virtualPlaySession}
		progress := func(position int64) *httptest.ResponseRecorder {
			body := map[string]any{
				"ItemId": virtualA, "SessionId": owner.SessionID, "PlaySessionId": owner.PlaySessionID,
				"PositionTicks": position, "RunTimeTicks": 100000,
			}
			return doAuthJSON(t, handler, http.MethodPost, "/Sessions/Playing/Progress", body, userToken)
		}
		start := map[string]any{"ItemId": virtualA, "SessionId": owner.SessionID, "PlaySessionId": owner.PlaySessionID}
		if rr := doAuthJSON(t, handler, http.MethodPost, "/Sessions/Playing", start, userToken); rr.Code != http.StatusNoContent {
			t.Fatalf("device A started status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if rr := progress(5000); rr.Code != http.StatusNoContent {
			t.Fatalf("device A progress status = %d, body=%s", rr.Code, rr.Body.String())
		}
		before := *app.PlaybackLimiter.streams[key]
		if !before.liveClaim() {
			t.Fatalf("device A does not own its unit: %#v", before)
		}

		// Device B's takeover negotiation fails and releases its reservation.
		if rr := doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualB+"/PlaybackInfo", nil, userToken); rr.Code != http.StatusBadGateway {
			t.Fatalf("device B playback info status = %d, want 502 (body=%s)", rr.Code, rr.Body.String())
		}

		// The slot is still A's: same unit, same version, live claim, still counted.
		restored := app.PlaybackLimiter.streams[key]
		if restored == nil {
			t.Fatal("the failed takeover deleted the unit device A is playing on")
		}
		if !restored.liveClaim() || !restored.Claim.matches(owner) {
			t.Fatalf("device A's claim did not survive the failed takeover: %#v", restored)
		}
		if restored.Version != before.Version || restored.ItemID != before.ItemID {
			t.Fatalf("restored unit = %#v, want version %d and item %q", restored, before.Version, before.ItemID)
		}
		if got := app.PlaybackLimiter.CountForServer(serverID); got != 1 {
			t.Fatalf("CountForServer = %d after the failed takeover, want 1", got)
		}

		// The capacity limit still holds for everybody else: the upstream is full.
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		if rr := doJSONRequest(t, handler, http.MethodPost, "/admin/api/users",
			map[string]any{"username": "other", "password": "other123"}, adminToken); rr.Code != http.StatusCreated {
			t.Fatalf("create second user: status=%d body=%s", rr.Code, rr.Body.String())
		}
		otherToken := loginTokenAs(t, handler, "other", "other123")
		if rr := doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualB+"/PlaybackInfo", nil, otherToken); rr.Code != http.StatusTooManyRequests {
			t.Fatalf("second user status = %d, want 429: the playing user stopped being counted (body=%s)", rr.Code, rr.Body.String())
		}

		// A's progress still refreshes the unit and reaches the local watch store.
		if rr := progress(9000); rr.Code != http.StatusNoContent {
			t.Fatalf("device A progress after the failed takeover status = %d, body=%s", rr.Code, rr.Body.String())
		}
		watch, err := app.WatchStore.GetProgress(userID, virtualA)
		if err != nil || watch == nil {
			t.Fatalf("device A progress after the failed takeover was dropped: progress=%#v err=%v", watch, err)
		}
		if watch.PositionTicks != 9000 {
			t.Fatalf("local position = %d, want 9000", watch.PositionTicks)
		}
	})
}
