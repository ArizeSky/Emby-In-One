package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// Emby client compatibility: session logout and the legacy PlayingItems
// progress/stop aliases (plan §B1). Every request goes through App.Handler() and
// real middleware; all upstream traffic terminates in isolated fake servers.

// sessionCompatUpstream records the session events a fake Emby receives.
type sessionCompatUpstream struct {
	mu     sync.Mutex
	paths  []string
	bodies []map[string]any
	status int // forced status for session-event POSTs (0 = 204)
	server *httptest.Server
}

func newSessionCompatUpstream(t *testing.T) *sessionCompatUpstream {
	t.Helper()
	stub := &sessionCompatUpstream{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			writeJSON(w, http.StatusOK, map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/Sessions/Playing") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			stub.mu.Lock()
			stub.paths = append(stub.paths, r.URL.Path)
			stub.bodies = append(stub.bodies, body)
			status := stub.status
			stub.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *sessionCompatUpstream) recorded() ([]string, []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	paths := append([]string(nil), s.paths...)
	bodies := make([]map[string]any, len(s.bodies))
	copy(bodies, s.bodies)
	return paths, bodies
}

func (s *sessionCompatUpstream) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paths = nil
	s.bodies = nil
}

func (s *sessionCompatUpstream) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	hits := 0
	for _, recorded := range s.paths {
		if recorded == path {
			hits++
		}
	}
	return hits
}

// sessionCompatItemFixture creates the one-copy item and its source relation the
// native translation expects.
func sessionCompatItemFixture(t *testing.T, app *App) (userID, serverID, virtualItem, virtualSource string) {
	t.Helper()
	userID = watchUserID(t, app, "child")
	serverID = app.Upstream.Clients()[0].ID
	virtualItem = app.IDStore.GetOrCreateVirtualID("item-a", serverID)
	virtualSource = app.IDStore.GetOrCreateVirtualID("ms-a", serverID)
	app.IDStore.RegisterResourceParent("source", serverID, "ms-a", "item-a")
	return userID, serverID, virtualItem, virtualSource
}

func TestSessionCompatLogoutRevokesOnlyCurrentCredential(t *testing.T) {
	stub := newSessionCompatUpstream(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		firstToken := createRegularUser(t, handler)
		secondToken := loginTokenAs(t, handler, "child", "child123")
		if firstToken == secondToken {
			t.Fatal("two logins returned the same proxy token")
		}
		userID := watchUserID(t, app, "child")

		request := doAuthJSON(t, handler, http.MethodPost, "/Sessions/Logout", nil, firstToken)
		if request.Code != http.StatusNoContent || request.Body.Len() != 0 {
			t.Fatalf("logout status=%d body=%q, want empty 204", request.Code, request.Body.String())
		}
		// The revoked credential no longer authenticates any API request.
		if revoked := doAuthJSON(t, handler, http.MethodGet, "/Users/"+userID, nil, firstToken); revoked.Code != http.StatusUnauthorized {
			t.Fatalf("revoked credential status=%d, want 401", revoked.Code)
		}
		// The same user's other login keeps working.
		if other := doAuthJSON(t, handler, http.MethodGet, "/Users/"+userID, nil, secondToken); other.Code != http.StatusOK {
			t.Fatalf("other login status=%d body=%s, want 200", other.Code, other.Body.String())
		}
		// Strict playback / resource capabilities revalidate their parent session
		// on every request, so the revoked session can no longer authorize one.
		if app.validateStrictParentSession(firstToken) != nil {
			t.Fatal("revoked session still validates a strict playback parent")
		}
		if app.validateStrictParentSession(secondToken) == nil {
			t.Fatal("live session failed strict playback parent validation")
		}
		// Logout is local only: the shared upstream session is never told.
		if hits := stub.count("/Sessions/Logout"); hits != 0 {
			t.Fatalf("upstream received %d logout request(s), want 0", hits)
		}
	})
}

func TestSessionCompatLogoutPersistenceFailureIsNotAClaimedSuccess(t *testing.T) {
	stub := newSessionCompatUpstream(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		// Force the persistence step of a revocation to fail. RevokeToken restores
		// the token, so the handler must not answer the no-content success.
		app.Auth.tokenFile = t.TempDir() // a directory cannot be replaced by tokens.json
		response := doAuthJSON(t, handler, http.MethodPost, "/Sessions/Logout", nil, token)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("logout status=%d body=%s, want 500 on a failed persistence", response.Code, response.Body.String())
		}
		if app.Auth.ValidateToken(token) == nil {
			t.Fatal("failed revocation still dropped the live token")
		}
	})
}

func TestSessionCompatPlayingProgressQueryOnly(t *testing.T) {
	stub := newSessionCompatUpstream(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID, serverID, virtualItem, virtualSource := sessionCompatItemFixture(t, app)
		path := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Progress" +
			"?MediaSourceId=" + url.QueryEscape(virtualSource) + "&PlaySessionId=play-a&PositionTicks=12345&IsPaused=true"
		response := doAuthJSON(t, handler, http.MethodPost, path, nil, token)
		if response.Code != http.StatusOK || response.Body.Len() != 0 {
			t.Fatalf("legacy progress status=%d body=%q, want empty 200", response.Code, response.Body.String())
		}
		paths, bodies := stub.recorded()
		if len(paths) != 1 || paths[0] != "/Sessions/Playing/Progress" {
			t.Fatalf("upstream paths=%v, want one canonical progress event", paths)
		}
		body := bodies[0]
		if body["ItemId"] != "item-a" || body["MediaSourceId"] != "ms-a" || body["PlaySessionId"] != "play-a" {
			t.Fatalf("upstream body identity not translated: %#v", body)
		}
		if ticks, _ := numericInt64(body["PositionTicks"]); ticks != 12345 {
			t.Fatalf("upstream PositionTicks=%v, want 12345", body["PositionTicks"])
		}
		if paused, _ := body["IsPaused"].(bool); !paused {
			t.Fatalf("upstream IsPaused=%v, want true", body["IsPaused"])
		}
		progress, err := app.WatchStore.GetProgress(userID, virtualItem)
		if err != nil || progress == nil || progress.PositionTicks != 12345 || progress.OriginalItemID != "item-a" {
			t.Fatalf("local progress=%#v err=%v, want position 12345 on item-a", progress, err)
		}
		if progress.ServerID != serverID {
			t.Fatalf("local progress server=%q, want %q", progress.ServerID, serverID)
		}
	})
}

func TestSessionCompatPlayingProgressJSON(t *testing.T) {
	stub := newSessionCompatUpstream(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID, _, virtualItem, virtualSource := sessionCompatItemFixture(t, app)
		body := map[string]any{
			"MediaSourceId":    virtualSource,
			"PlaySessionId":    "play-a",
			"PositionTicks":    54321,
			"IsMuted":          true,
			"AudioStreamIndex": 2,
			"PlayMethod":       "DirectPlay",
			"PlaybackRate":     1.5,
		}
		path := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Progress"
		response := doAuthJSON(t, handler, http.MethodPost, path, body, token)
		if response.Code != http.StatusOK || response.Body.Len() != 0 {
			t.Fatalf("legacy progress status=%d body=%q, want empty 200", response.Code, response.Body.String())
		}
		_, bodies := stub.recorded()
		if len(bodies) != 1 {
			t.Fatalf("upstream progress events=%d, want 1", len(bodies))
		}
		recorded := bodies[0]
		if recorded["ItemId"] != "item-a" || recorded["MediaSourceId"] != "ms-a" || recorded["PlaySessionId"] != "play-a" {
			t.Fatalf("JSON body identity not translated: %#v", recorded)
		}
		if ticks, _ := numericInt64(recorded["PositionTicks"]); ticks != 54321 {
			t.Fatalf("PositionTicks=%v, want 54321", recorded["PositionTicks"])
		}
		if muted, _ := recorded["IsMuted"].(bool); !muted {
			t.Fatalf("IsMuted=%v, want true", recorded["IsMuted"])
		}
		if index, _ := numericInt64(recorded["AudioStreamIndex"]); index != 2 {
			t.Fatalf("AudioStreamIndex=%v, want 2", recorded["AudioStreamIndex"])
		}
		if rate, _ := recorded["PlaybackRate"].(float64); rate != 1.5 {
			t.Fatalf("PlaybackRate=%v, want 1.5", recorded["PlaybackRate"])
		}
		progress, err := app.WatchStore.GetProgress(userID, virtualItem)
		if err != nil || progress == nil || progress.PositionTicks != 54321 {
			t.Fatalf("local progress=%#v err=%v, want position 54321", progress, err)
		}
	})
}

func TestSessionCompatPlayingProgressRejectsContradictions(t *testing.T) {
	stub := newSessionCompatUpstream(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID, serverID, virtualItem, virtualSource := sessionCompatItemFixture(t, app)
		otherUserID := createCompatSecondUser(t, handler, "other")
		otherItem := app.IDStore.GetOrCreateVirtualID("item-b", serverID)
		otherSource := app.IDStore.GetOrCreateVirtualID("ms-b", serverID)
		app.IDStore.RegisterResourceParent("source", serverID, "ms-b", "item-b")

		base := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Progress"
		cases := []struct {
			name   string
			path   string
			body   any
			status int
		}{
			{"query and body position conflict", base + "?MediaSourceId=" + url.QueryEscape(virtualSource) + "&PositionTicks=1", map[string]any{"PositionTicks": 2}, http.StatusBadRequest},
			{"path and query item conflict", base + "?MediaSourceId=" + url.QueryEscape(virtualSource) + "&ItemId=" + url.QueryEscape(otherItem), nil, http.StatusBadRequest},
			{"foreign path user", "/Users/" + otherUserID + "/PlayingItems/" + virtualItem + "/Progress", nil, http.StatusForbidden},
			{"query user conflict", base + "?UserId=" + url.QueryEscape(otherUserID), nil, http.StatusBadRequest},
			{"source of another item", base + "?MediaSourceId=" + url.QueryEscape(otherSource), nil, http.StatusBadRequest},
			{"source of another item in body", base, map[string]any{"MediaSourceId": otherSource}, http.StatusBadRequest},
			{"invalid position ticks", base + "?PositionTicks=abc", nil, http.StatusBadRequest},
			{"invalid boolean", base + "?IsPaused=maybe", nil, http.StatusBadRequest},
			{"unresolvable item", "/Users/" + userID + "/PlayingItems/does-not-exist/Progress", nil, http.StatusNotFound},
		}
		for _, testCase := range cases {
			response := doAuthJSON(t, handler, http.MethodPost, testCase.path, testCase.body, token)
			if response.Code != testCase.status {
				t.Fatalf("%s: status=%d want %d body=%s", testCase.name, response.Code, testCase.status, response.Body.String())
			}
		}
		if paths, _ := stub.recorded(); len(paths) != 0 {
			t.Fatalf("rejected requests still reached the upstream: %v", paths)
		}
	})
}

func TestSessionCompatPlayingProgressUpstreamRefusalKeepsLocalState(t *testing.T) {
	stub := newSessionCompatUpstream(t)
	stub.status = http.StatusInternalServerError
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID, _, virtualItem, virtualSource := sessionCompatItemFixture(t, app)
		path := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Progress?MediaSourceId=" + url.QueryEscape(virtualSource) + "&PositionTicks=777"
		response := doAuthJSON(t, handler, http.MethodPost, path, nil, token)
		if response.Code != http.StatusOK || response.Body.Len() != 0 {
			t.Fatalf("refused legacy progress status=%d body=%q, want fire-and-forget empty 200", response.Code, response.Body.String())
		}
		if paths, _ := stub.recorded(); len(paths) != 1 {
			t.Fatalf("upstream progress attempts=%d, want 1", len(paths))
		}
		if progress, _ := app.WatchStore.GetProgress(userID, virtualItem); progress != nil {
			t.Fatalf("local progress written despite the upstream refusal: %#v", progress)
		}
	})
}

func TestSessionCompatPlayingMissingPositionStaysMissing(t *testing.T) {
	stub := newSessionCompatUpstream(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID, _, virtualItem, virtualSource := sessionCompatItemFixture(t, app)
		path := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Progress?MediaSourceId=" + url.QueryEscape(virtualSource)
		if response := doAuthJSON(t, handler, http.MethodPost, path, nil, token); response.Code != http.StatusOK {
			t.Fatalf("progress status=%d body=%s", response.Code, response.Body.String())
		}
		_, bodies := stub.recorded()
		if len(bodies) != 1 {
			t.Fatalf("upstream progress events=%d, want 1", len(bodies))
		}
		if _, present := bodies[0]["PositionTicks"]; present {
			t.Fatalf("missing PositionTicks was invented: %#v", bodies[0])
		}
	})
}

func TestSessionCompatPlayingStopReleasesSlotAndPersistsPosition(t *testing.T) {
	stub := newSessionCompatUpstream(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID, serverID, virtualItem, virtualSource := sessionCompatItemFixture(t, app)
		// A PlaybackInfo reservation is what creates the concurrency unit the
		// session events then claim and release.
		reservation, ok := app.PlaybackLimiter.TryReserve(userID, serverID, virtualItem, 1)
		if !ok {
			t.Fatal("reservation was refused")
		}
		app.PlaybackLimiter.BindReservationPlaySession(reservation, "play-a")
		start := map[string]any{"ItemId": virtualItem, "MediaSourceId": virtualSource, "PlaySessionId": "play-a", "PositionTicks": 1000}
		if response := doAuthJSON(t, handler, http.MethodPost, "/Sessions/Playing", start, token); response.Code != http.StatusNoContent {
			t.Fatalf("start status=%d body=%s", response.Code, response.Body.String())
		}
		if count := app.PlaybackLimiter.CountForServer(serverID); count != 1 {
			t.Fatalf("slot count after start=%d, want 1", count)
		}
		stopPath := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Delete?MediaSourceId=" + url.QueryEscape(virtualSource) + "&PlaySessionId=play-a&PositionTicks=4321&NextMediaType=Episode"
		response := doAuthJSON(t, handler, http.MethodPost, stopPath, nil, token)
		if response.Code != http.StatusOK || response.Body.Len() != 0 {
			t.Fatalf("legacy stop status=%d body=%q, want empty 200", response.Code, response.Body.String())
		}
		paths, bodies := stub.recorded()
		if len(paths) != 2 || paths[1] != "/Sessions/Playing/Stopped" {
			t.Fatalf("upstream paths=%v, want canonical start and stop", paths)
		}
		stopped := bodies[1]
		if stopped["ItemId"] != "item-a" || stopped["MediaSourceId"] != "ms-a" || stopped["PlaySessionId"] != "play-a" || stopped["NextMediaType"] != "Episode" {
			t.Fatalf("upstream stop body not translated: %#v", stopped)
		}
		if ticks, _ := numericInt64(stopped["PositionTicks"]); ticks != 4321 {
			t.Fatalf("upstream stop PositionTicks=%v, want 4321", stopped["PositionTicks"])
		}
		if count := app.PlaybackLimiter.CountForServer(serverID); count != 0 {
			t.Fatalf("slot count after stop=%d, want 0", count)
		}
		progress, err := app.WatchStore.GetProgress(userID, virtualItem)
		if err != nil || progress == nil || progress.PositionTicks != 4321 {
			t.Fatalf("local final progress=%#v err=%v, want 4321", progress, err)
		}
	})
}

func TestSessionCompatPlayingLateEventAfterSourceSwitch(t *testing.T) {
	type serverEvents struct {
		mu     sync.Mutex
		paths  []string
		bodies []map[string]any
	}
	events := map[string]*serverEvents{"a": {}, "b": {}}
	withReviewUpstreams(t, func(w http.ResponseWriter, r *http.Request) {
		server := r.Header.Get("Test-Server")
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/Sessions/Playing") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			record := events[server]
			record.mu.Lock()
			record.paths = append(record.paths, r.URL.Path)
			record.bodies = append(record.bodies, body)
			record.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}, func(app *App, handler http.Handler, adminToken string) {
		serverA, serverB := app.Upstream.Clients()[0].ID, app.Upstream.Clients()[1].ID
		token := createRouteAccessUser(t, handler, adminToken, "switch-viewer", []string{serverA, serverB})
		userID := watchUserID(t, app, "switch-viewer")
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverA)
		app.IDStore.AssociateAdditionalInstance(virtualItem, "item-alt", serverB)
		sourceA := app.IDStore.GetOrCreateVirtualID("ms-a", serverA)
		sourceB := app.IDStore.GetOrCreateVirtualID("ms-b", serverB)
		app.IDStore.RegisterResourceParent("source", serverA, "ms-a", "item-a")
		app.IDStore.RegisterResourceParent("source", serverB, "ms-b", "item-alt")
		reservationA, ok := app.PlaybackLimiter.TryReserve(userID, serverA, virtualItem, 1)
		if !ok {
			t.Fatal("reservation A refused")
		}
		app.PlaybackLimiter.BindReservationPlaySession(reservationA, "play-a")
		reservationB, ok := app.PlaybackLimiter.TryReserve(userID, serverB, virtualItem, 1)
		if !ok {
			t.Fatal("reservation B refused")
		}
		app.PlaybackLimiter.BindReservationPlaySession(reservationB, "play-b")
		start := func(sourceID, session string, ticks int) {
			body := map[string]any{"ItemId": virtualItem, "MediaSourceId": sourceID, "PlaySessionId": session, "PositionTicks": ticks}
			if response := doAuthJSON(t, handler, http.MethodPost, "/Sessions/Playing", body, token); response.Code != http.StatusNoContent {
				t.Fatalf("start %s status=%d body=%s", session, response.Code, response.Body.String())
			}
		}
		progress := func(sourceID, session string, ticks int) {
			path := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Progress?MediaSourceId=" + url.QueryEscape(sourceID) +
				"&PlaySessionId=" + url.QueryEscape(session) + "&PositionTicks=" + fmt.Sprint(ticks)
			response := doAuthJSON(t, handler, http.MethodPost, path, nil, token)
			if response.Code != http.StatusOK || response.Body.Len() != 0 {
				t.Fatalf("progress %s status=%d body=%s", session, response.Code, response.Body.String())
			}
		}
		stop := func(sourceID, session string, ticks int) {
			path := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Delete?MediaSourceId=" + url.QueryEscape(sourceID) +
				"&PlaySessionId=" + url.QueryEscape(session) + "&PositionTicks=" + fmt.Sprint(ticks)
			response := doAuthJSON(t, handler, http.MethodPost, path, nil, token)
			if response.Code != http.StatusOK || response.Body.Len() != 0 {
				t.Fatalf("stop %s status=%d body=%s", session, response.Code, response.Body.String())
			}
		}
		start(sourceA, "play-a", 1000)
		start(sourceB, "play-b", 2000)
		progress(sourceB, "play-b", 3000)
		assertPosition := func(want int64, stage string) {
			progress, err := app.WatchStore.GetProgress(userID, virtualItem)
			if err != nil || progress == nil || progress.PositionTicks != want {
				t.Fatalf("%s: local progress=%#v err=%v, want %d", stage, progress, err, want)
			}
		}
		assertPosition(3000, "after switching to source B")
		// A late event of the superseded source A may still reach the (different)
		// server it belongs to, but it must not overwrite the newer playback.
		progress(sourceA, "play-a", 500)
		assertPosition(3000, "late source A progress")
		stop(sourceB, "play-b", 3500)
		assertPosition(3500, "after stopping the newer source B playback")
		if count := app.PlaybackLimiter.CountForServer(serverB); count != 0 {
			t.Fatalf("source B slot count after stop=%d, want 0", count)
		}
		// The late source A stop releases A's own unit but cannot rewrite B's final
		// position.
		stop(sourceA, "play-a", 600)
		assertPosition(3500, "late source A stop")
		if count := app.PlaybackLimiter.CountForServer(serverA); count != 0 {
			t.Fatalf("source A slot count after stop=%d, want 0", count)
		}
		recordA, recordB := events["a"], events["b"]
		recordA.mu.Lock()
		aPaths := append([]string(nil), recordA.paths...)
		recordA.mu.Unlock()
		recordB.mu.Lock()
		bPaths := append([]string(nil), recordB.paths...)
		recordB.mu.Unlock()
		// The superseded copy still receives the late progress/stop (the upstream
		// contract is unchanged); what the late events must not do is move the
		// local position or release another attempt's unit.
		if len(aPaths) != 3 || aPaths[0] != "/Sessions/Playing" || aPaths[1] != "/Sessions/Playing/Progress" || aPaths[2] != "/Sessions/Playing/Stopped" {
			t.Fatalf("source A upstream events=%v", aPaths)
		}
		if len(bPaths) != 3 || bPaths[1] != "/Sessions/Playing/Progress" || bPaths[2] != "/Sessions/Playing/Stopped" {
			t.Fatalf("source B upstream events=%v", bPaths)
		}
	})
}

func TestSessionCompatPlayingUnresolvableSourceNeedsSingleCopy(t *testing.T) {
	withReviewUpstreams(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/Sessions/Playing") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}, func(app *App, handler http.Handler, adminToken string) {
		serverA, serverB := app.Upstream.Clients()[0].ID, app.Upstream.Clients()[1].ID
		token := createRouteAccessUser(t, handler, adminToken, "ambiguous-viewer", []string{serverA, serverB})
		userID := watchUserID(t, app, "ambiguous-viewer")
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverA)
		app.IDStore.AssociateAdditionalInstance(virtualItem, "item-alt", serverB)
		sourceB := app.IDStore.GetOrCreateVirtualID("ms-b", serverB)
		app.IDStore.RegisterResourceParent("source", serverB, "ms-b", "item-alt")

		path := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Progress?PositionTicks=1000"
		response := doAuthJSON(t, handler, http.MethodPost, path, nil, token)
		if response.Code != http.StatusConflict {
			t.Fatalf("ambiguous progress status=%d body=%s, want 409", response.Code, response.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload["retryable"] != true || payload["kind"] == "" {
			t.Fatalf("ambiguous progress error=%#v, want retryable with a kind", payload)
		}
		// The same request with a provable source is accepted and attributed to B.
		scoped := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Progress?MediaSourceId=" + url.QueryEscape(sourceB) + "&PositionTicks=1000"
		if response := doAuthJSON(t, handler, http.MethodPost, scoped, nil, token); response.Code != http.StatusOK {
			t.Fatalf("scoped progress status=%d body=%s", response.Code, response.Body.String())
		}
		progress, err := app.WatchStore.GetProgress(userID, virtualItem)
		if err != nil || progress == nil || progress.OriginalItemID != "item-alt" || progress.ServerID != serverB {
			t.Fatalf("scoped progress=%#v err=%v, want item-alt on server B", progress, err)
		}
	})
}

// createCompatSecondUser creates one additional local user and returns its ID.
func createCompatSecondUser(t *testing.T, handler http.Handler, username string) string {
	t.Helper()
	adminToken := loginTokenAs(t, handler, "admin", "secret")
	created := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users", map[string]any{
		"username": username,
		"password": username + "pass",
	}, adminToken)
	if created.Code != http.StatusCreated {
		t.Fatalf("create user %s: status=%d body=%s", username, created.Code, created.Body.String())
	}
	userID := ""
	if response := doAuthJSON(t, handler, http.MethodGet, "/admin/api/users", nil, adminToken); response.Code == http.StatusOK {
		var users []map[string]any
		_ = json.Unmarshal(response.Body.Bytes(), &users)
		for _, user := range users {
			if user["username"] == username {
				userID, _ = user["id"].(string)
			}
		}
	}
	if userID == "" {
		t.Fatalf("user %s not found after creation", username)
	}
	return userID
}

func TestSessionCompatPlayingStopUpstreamRefusalReleasesSlot(t *testing.T) {
	stub := newSessionCompatUpstream(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID, serverID, virtualItem, virtualSource := sessionCompatItemFixture(t, app)
		reservation, ok := app.PlaybackLimiter.TryReserve(userID, serverID, virtualItem, 1)
		if !ok {
			t.Fatal("reservation was refused")
		}
		app.PlaybackLimiter.BindReservationPlaySession(reservation, "play-a")
		start := map[string]any{"ItemId": virtualItem, "MediaSourceId": virtualSource, "PlaySessionId": "play-a", "PositionTicks": 1000}
		if response := doAuthJSON(t, handler, http.MethodPost, "/Sessions/Playing", start, token); response.Code != http.StatusNoContent {
			t.Fatalf("start status=%d body=%s", response.Code, response.Body.String())
		}
		stub.mu.Lock()
		stub.status = http.StatusInternalServerError
		stub.mu.Unlock()
		stopPath := "/Users/" + userID + "/PlayingItems/" + virtualItem + "/Delete?MediaSourceId=" + url.QueryEscape(virtualSource) + "&PlaySessionId=play-a&PositionTicks=4321"
		response := doAuthJSON(t, handler, http.MethodPost, stopPath, nil, token)
		if response.Code != http.StatusOK || response.Body.Len() != 0 {
			t.Fatalf("refused legacy stop status=%d body=%q, want fire-and-forget empty 200", response.Code, response.Body.String())
		}
		// A refused stop is not registered upstream, so its final position is not
		// written; the concurrency unit the attempt owned is still released.
		progress, err := app.WatchStore.GetProgress(userID, virtualItem)
		if err != nil || progress == nil || progress.PositionTicks != 1000 {
			t.Fatalf("local progress after a refused stop=%#v err=%v, want the start position", progress, err)
		}
		if count := app.PlaybackLimiter.CountForServer(serverID); count != 0 {
			t.Fatalf("slot count after a refused stop=%d, want 0", count)
		}
	})
}

func TestSessionCompatRoutesAcceptTheEmbyPrefix(t *testing.T) {
	stub := newPlayedItemsStub(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		response := doAuthJSON(t, handler, http.MethodPost, "/emby/Users/"+userID+"/PlayedItems/"+virtualItem, nil, token)
		dto := decodePlayedItemDTO(t, response)
		if dto["ItemId"] != virtualItem {
			t.Fatalf("/emby played DTO ItemId=%v, want %q", dto["ItemId"], virtualItem)
		}
		if loggedOut := doAuthJSON(t, handler, http.MethodPost, "/emby/Sessions/Logout", nil, token); loggedOut.Code != http.StatusNoContent {
			t.Fatalf("/emby logout status=%d body=%s", loggedOut.Code, loggedOut.Body.String())
		}
		if app.Auth.ValidateToken(token) != nil {
			t.Fatal("/emby logout did not revoke the credential")
		}
	})
}
