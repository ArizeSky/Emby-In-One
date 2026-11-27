package backend

// Route-level tests for the watch party MVP. They drive the real App.Handler
// (middlewares, auth, strict playback negotiation, watch routes and SSE) against
// an isolated fake upstream; no real server, upstream or browser is involved.

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// watchRoomTestUpstream is the synthetic Emby instance behind the proxy. It
// answers login, the metadata read the room performs, the ancestry read used by
// the hidden-library check, and a strict PlaybackInfo with one attempt per
// media source.
type watchRoomTestUpstream struct {
	server *httptest.Server
	// ancestorsHit counts the bounded library-ancestry read.
	ancestorsHit int
}

func newWatchRoomTestUpstream(t *testing.T) *watchRoomTestUpstream {
	t.Helper()
	upstream := &watchRoomTestUpstream{}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "up-token", "User": map[string]any{"Id": "up-user"}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Ancestors"):
			upstream.ancestorsHit++
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"Id": "library-1", "Name": "Movies", "Type": "CollectionFolder"},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Items/movie-a"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "movie-a", "Name": "Movie A", "Type": "Movie", "OfficialRating": "PG",
				"RunTimeTicks": int64(3600 * 10000000),
				"MediaSources": []any{
					map[string]any{"Id": "src-a", "Name": "1080p", "Container": "mp4"},
					map[string]any{"Id": "src-a2", "Name": "1080p", "Container": "mkv"},
				},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Items/movie-b"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "movie-b", "Name": "Movie B", "Type": "Movie", "OfficialRating": "PG",
				"RunTimeTicks": int64(1800 * 10000000),
				"MediaSources": []any{map[string]any{"Id": "src-b", "Name": "720p", "Container": "mp4"}},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Items/movie-r"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "movie-r", "Name": "Movie R", "Type": "Movie", "OfficialRating": "R",
				"RunTimeTicks": int64(3600 * 10000000),
				"MediaSources": []any{map[string]any{"Id": "src-r", "Name": "1080p", "Container": "mp4"}},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Items/movie-a/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(map[string]any{"PlaySessionId": "psess-a", "MediaSources": []any{
				map[string]any{"Id": "src-a", "Name": "1080p", "Container": "mp4", "Protocol": "Http", "SupportsDirectPlay": true,
					"DirectStreamUrl": "/Videos/movie-a/stream.mp4?MediaSourceId=src-a"},
				map[string]any{"Id": "src-a2", "Name": "1080p", "Container": "mkv", "Protocol": "Http", "SupportsDirectPlay": true,
					"DirectStreamUrl": "/Videos/movie-a/stream.mkv?MediaSourceId=src-a2"},
			}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Items/movie-b/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(map[string]any{"PlaySessionId": "psess-b", "MediaSources": []any{
				map[string]any{"Id": "src-b", "Name": "720p", "Container": "mp4", "Protocol": "Http", "SupportsDirectPlay": true,
					"DirectStreamUrl": "/Videos/movie-b/stream.mp4?MediaSourceId=src-b"},
			}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Items/movie-r/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(map[string]any{"PlaySessionId": "psess-r", "MediaSources": []any{
				map[string]any{"Id": "src-r", "Name": "1080p", "Container": "mp4", "Protocol": "Http", "SupportsDirectPlay": true,
					"DirectStreamUrl": "/Videos/movie-r/stream.mp4?MediaSourceId=src-r"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

type watchRoomFixture struct {
	app        *App
	handler    http.Handler
	adminToken string
	serverID   string

	itemA, srcA, srcA2 string
	itemB, srcB        string
	itemR, srcR        string
}

// withWatchRoomFixture boots one App with a fake upstream and the feature switch
// turned on, then hands the fixture to the test body.
func withWatchRoomFixture(t *testing.T, enabled bool, fn func(t *testing.T, f *watchRoomFixture)) {
	t.Helper()
	upstream := newWatchRoomTestUpstream(t)
	withTempAppConfig(t, singleUpstreamConfig(upstream.server.URL), func(app *App, handler http.Handler) {
		if enabled {
			if err := app.ConfigStore.Mutate(func(cfg *Config) error {
				cfg.Playback.WatchPartyEnabled = true
				return nil
			}); err != nil {
				t.Fatalf("enable watch party: %v", err)
			}
		}
		f := &watchRoomFixture{app: app, handler: handler}
		f.adminToken = loginTokenAs(t, handler, "admin", "secret")
		f.serverID = app.Upstream.Clients()[0].ID
		f.itemA = app.IDStore.GetOrCreateVirtualID("movie-a", f.serverID)
		f.srcA = app.IDStore.GetOrCreateVirtualID("src-a", f.serverID)
		f.srcA2 = app.IDStore.GetOrCreateVirtualID("src-a2", f.serverID)
		f.itemB = app.IDStore.GetOrCreateVirtualID("movie-b", f.serverID)
		f.srcB = app.IDStore.GetOrCreateVirtualID("src-b", f.serverID)
		f.itemR = app.IDStore.GetOrCreateVirtualID("movie-r", f.serverID)
		f.srcR = app.IDStore.GetOrCreateVirtualID("src-r", f.serverID)
		app.IDStore.RegisterResourceParent("source", f.serverID, "src-a", "movie-a")
		app.IDStore.RegisterResourceParent("source", f.serverID, "src-a2", "movie-a")
		app.IDStore.RegisterResourceParent("source", f.serverID, "src-b", "movie-b")
		app.IDStore.RegisterResourceParent("source", f.serverID, "src-r", "movie-r")
		fn(t, f)
	})
}

// createWatchRoomUser creates one local account through the admin API and logs
// it in. Extra fields (maxParentalRating, allowedServers, hiddenLibraries) are
// merged into the create payload.
func (f *watchRoomFixture) createWatchRoomUser(t *testing.T, username string, extra map[string]any) (token, userID string) {
	t.Helper()
	body := map[string]any{"username": username, "password": username + "12345"}
	for key, value := range extra {
		body[key] = value
	}
	rr := doAuthJSON(t, f.handler, http.MethodPost, "/admin/api/users", body, f.adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create user %q: status=%d body=%s", username, rr.Code, rr.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode created user: %v", err)
	}
	userID, _ = payload["id"].(string)
	token = loginTokenAs(t, f.handler, username, username+"12345")
	return token, userID
}

func (f *watchRoomFixture) createRoomRequest(t *testing.T, token, itemID, sourceID string, positionTicks int64) *httptest.ResponseRecorder {
	t.Helper()
	return doAuthJSON(t, f.handler, http.MethodPost, "/eio/watch/v1/Rooms", map[string]any{
		"itemId": itemID, "mediaSourceId": sourceID, "positionTicks": positionTicks,
	}, token)
}

func (f *watchRoomFixture) mustCreateRoom(t *testing.T, token, itemID, sourceID string) (roomID, invite, memberID string, snapshot map[string]any) {
	t.Helper()
	rr := f.createRoomRequest(t, token, itemID, sourceID, 0)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create room: status=%d body=%s", rr.Code, rr.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	roomID, _ = payload["roomId"].(string)
	invite, _ = payload["invite"].(string)
	memberID, _ = payload["memberId"].(string)
	snapshot, _ = payload["snapshot"].(map[string]any)
	if roomID == "" || invite == "" || memberID == "" || snapshot == nil {
		t.Fatalf("incomplete create response: %#v", payload)
	}
	return roomID, invite, memberID, snapshot
}

func (f *watchRoomFixture) mustJoinRoom(t *testing.T, token, roomID, invite string) (memberID string, snapshot map[string]any) {
	t.Helper()
	rr := doAuthJSON(t, f.handler, http.MethodPost, "/eio/watch/v1/Rooms/"+roomID+"/Join",
		map[string]any{"invite": invite}, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("join room: status=%d body=%s", rr.Code, rr.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode join response: %v", err)
	}
	memberID, _ = payload["memberId"].(string)
	snapshot, _ = payload["snapshot"].(map[string]any)
	return memberID, snapshot
}

func (f *watchRoomFixture) roomSnapshot(t *testing.T, token, roomID string) map[string]any {
	t.Helper()
	rr := doAuthJSON(t, f.handler, http.MethodGet, "/eio/watch/v1/Rooms/"+roomID, nil, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("get room: status=%d body=%s", rr.Code, rr.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode room response: %v", err)
	}
	snapshot, _ := payload["snapshot"].(map[string]any)
	return snapshot
}

// negotiateAttempt runs one real strict PlaybackInfo negotiation and returns the
// attempt bound to the requested virtual media source.
func (f *watchRoomFixture) negotiateAttempt(t *testing.T, token, itemID, sourceID string) (attemptID string) {
	t.Helper()
	rr := doAuthJSON(t, f.handler, http.MethodPost, "/eio/playback/v1/Items/"+itemID+"/PlaybackInfo",
		map[string]any{"MediaSourceId": sourceID}, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("strict negotiation: status=%d body=%s", rr.Code, rr.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode negotiation: %v", err)
	}
	sources, _ := payload["MediaSources"].([]any)
	for _, raw := range sources {
		source, ok := raw.(map[string]any)
		if !ok || playbackStringField(source, "Id") != sourceID {
			continue
		}
		attemptID = playbackStringField(source, "EioAttemptId")
	}
	if attemptID == "" {
		t.Fatalf("no attempt for source %q in %#v", sourceID, sources)
	}
	return attemptID
}

func (f *watchRoomFixture) readyRequest(t *testing.T, token, roomID string, sourceEpoch uint64, attemptID string, ready bool) *httptest.ResponseRecorder {
	t.Helper()
	return doAuthJSON(t, f.handler, http.MethodPost, "/eio/watch/v1/Rooms/"+roomID+"/Ready", map[string]any{
		"sourceEpoch": sourceEpoch, "attemptId": attemptID, "ready": ready,
	}, token)
}

func (f *watchRoomFixture) commandRequest(t *testing.T, token, roomID string, revision uint64, commandID, action string, positionTicks int64) *httptest.ResponseRecorder {
	t.Helper()
	return doAuthJSON(t, f.handler, http.MethodPost, "/eio/watch/v1/Rooms/"+roomID+"/Commands", map[string]any{
		"expectedRevision": revision, "commandId": commandID, "action": action, "positionTicks": positionTicks,
	}, token)
}

// TestWatchRoomRoutesDisabledByDefault proves the independent switch: without
// the config key the API and the feature advertisement stay off.
func TestWatchRoomRoutesDisabledByDefault(t *testing.T) {
	withWatchRoomFixture(t, false, func(t *testing.T, f *watchRoomFixture) {
		token, _ := f.createWatchRoomUser(t, "alice", nil)
		rr := f.createRoomRequest(t, token, f.itemA, f.srcA, 0)
		if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "watch-room-disabled") {
			t.Fatalf("disabled create: status=%d body=%s", rr.Code, rr.Body.String())
		}
		clock := doAuthJSON(t, f.handler, http.MethodGet, "/eio/watch/v1/Clock", nil, token)
		if clock.Code != http.StatusNotFound {
			t.Fatalf("disabled clock: status=%d", clock.Code)
		}
		features := doAuthJSON(t, f.handler, http.MethodGet, "/System/PlaybackFeatures", nil, token)
		if features.Code != http.StatusOK || !strings.Contains(features.Body.String(), `"watchParty":false`) {
			t.Fatalf("disabled feature advertisement: status=%d body=%s", features.Code, features.Body.String())
		}
	})
}

// TestWatchRoomRoutesCreateJoinAndVisibility covers two real sessions, the
// invite, non-member invisibility, same-version selection and both capacity
// limits.
func TestWatchRoomRoutesCreateJoinAndVisibility(t *testing.T) {
	withWatchRoomFixture(t, true, func(t *testing.T, f *watchRoomFixture) {
		aliceToken, _ := f.createWatchRoomUser(t, "alice", nil)
		bobToken, _ := f.createWatchRoomUser(t, "bob", nil)
		carolToken, _ := f.createWatchRoomUser(t, "carol", nil)

		features := doAuthJSON(t, f.handler, http.MethodGet, "/System/PlaybackFeatures", nil, aliceToken)
		if !strings.Contains(features.Body.String(), `"watchParty":true`) {
			t.Fatalf("enabled feature advertisement: %s", features.Body.String())
		}
		roomID, invite, hostMember, snapshot := f.mustCreateRoom(t, aliceToken, f.itemA, f.srcA2)
		// 同名不同源: the snapshot names exactly the chosen virtual source and
		// never leaks a physical id, a server id or an account id.
		item, _ := snapshot["item"].(map[string]any)
		if playbackStringField(item, "mediaSourceId") != f.srcA2 || playbackStringField(item, "itemId") != f.itemA {
			t.Fatalf("snapshot item = %#v", item)
		}
		body := f.roomSnapshot(t, aliceToken, roomID)
		encoded, _ := json.Marshal(body)
		for _, forbidden := range []string{"src-a2", "movie-a", f.serverID, "up-user"} {
			if strings.Contains(string(encoded), forbidden) {
				t.Fatalf("snapshot leaked %q: %s", forbidden, encoded)
			}
		}

		guestMember, joined := f.mustJoinRoom(t, bobToken, roomID, invite)
		if guestMember == hostMember {
			t.Fatal("guest reused the host member id")
		}
		if members, _ := joined["members"].([]any); len(members) != 2 {
			t.Fatalf("joined snapshot members = %d", len(members))
		}
		// Repeating the same session is the same member, not a new seat.
		rejoinedMember, _ := f.mustJoinRoom(t, bobToken, roomID, invite)
		if rejoinedMember != guestMember {
			t.Fatalf("same-session rejoin member = %q, want %q", rejoinedMember, guestMember)
		}
		if _, err := json.Marshal(f.roomSnapshot(t, bobToken, roomID)); err != nil {
			t.Fatal(err)
		}
		// A stranger sees nothing; a wrong invite does not reveal the room.
		if rr := doAuthJSON(t, f.handler, http.MethodGet, "/eio/watch/v1/Rooms/"+roomID, nil, carolToken); rr.Code != http.StatusNotFound {
			t.Fatalf("stranger room read: status=%d body=%s", rr.Code, rr.Body.String())
		}
		if rr := doAuthJSON(t, f.handler, http.MethodPost, "/eio/watch/v1/Rooms/"+roomID+"/Join",
			map[string]any{"invite": "nope"}, carolToken); rr.Code != http.StatusNotFound {
			t.Fatalf("wrong invite: status=%d body=%s", rr.Code, rr.Body.String())
		}
		// One active room per account.
		if rr := f.createRoomRequest(t, aliceToken, f.itemA, f.srcA, 0); rr.Code != http.StatusConflict {
			t.Fatalf("second room for the same account: status=%d body=%s", rr.Code, rr.Body.String())
		}
		// Member capacity: a fresh room accepts 7 guests, the 8th is refused.
		daveToken, _ := f.createWatchRoomUser(t, "dave", nil)
		secondRoom, secondInvite, _, _ := f.mustCreateRoom(t, daveToken, f.itemA, f.srcA)
		for i := 0; i < watchRoomMaxMembers-1; i++ {
			guestToken, _ := f.createWatchRoomUser(t, "guest"+strconv.Itoa(i), nil)
			if rr := doAuthJSON(t, f.handler, http.MethodPost, "/eio/watch/v1/Rooms/"+secondRoom+"/Join",
				map[string]any{"invite": secondInvite}, guestToken); rr.Code != http.StatusOK {
				t.Fatalf("guest %d join: status=%d body=%s", i, rr.Code, rr.Body.String())
			}
		}
		overflowToken, _ := f.createWatchRoomUser(t, "overflow", nil)
		if rr := doAuthJSON(t, f.handler, http.MethodPost, "/eio/watch/v1/Rooms/"+secondRoom+"/Join",
			map[string]any{"invite": secondInvite}, overflowToken); rr.Code != http.StatusConflict {
			t.Fatalf("overflow join: status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
}

// TestWatchRoomRoutesCreateValidation covers hidden libraries, parental policy
// and the account-grant check on the exact physical source.
func TestWatchRoomRoutesCreateValidation(t *testing.T) {
	withWatchRoomFixture(t, true, func(t *testing.T, f *watchRoomFixture) {
		hiddenToken, hiddenID := f.createWatchRoomUser(t, "hidden", nil)
		hide := doAuthJSON(t, f.handler, http.MethodPut, "/admin/api/users/"+hiddenID,
			map[string]any{"hiddenLibraries": map[string]any{f.serverID: []string{"library-1"}}}, f.adminToken)
		if hide.Code != http.StatusOK {
			t.Fatalf("hide library: status=%d body=%s", hide.Code, hide.Body.String())
		}
		if rr := f.createRoomRequest(t, hiddenToken, f.itemA, f.srcA, 0); rr.Code != http.StatusForbidden {
			t.Fatalf("hidden library create: status=%d body=%s", rr.Code, rr.Body.String())
		}
		childToken, _ := f.createWatchRoomUser(t, "child", map[string]any{"maxParentalRating": 5})
		if rr := f.createRoomRequest(t, childToken, f.itemR, f.srcR, 0); rr.Code != http.StatusForbidden {
			t.Fatalf("parental create: status=%d body=%s", rr.Code, rr.Body.String())
		}
		restrictedToken, _ := f.createWatchRoomUser(t, "restricted", map[string]any{"allowedServers": []string{"another-server"}})
		if rr := f.createRoomRequest(t, restrictedToken, f.itemA, f.srcA, 0); rr.Code != http.StatusForbidden {
			t.Fatalf("no-grant create: status=%d body=%s", rr.Code, rr.Body.String())
		}
		aliceToken, _ := f.createWatchRoomUser(t, "alice", nil)
		if rr := f.createRoomRequest(t, aliceToken, f.itemA, "not-a-source", 0); rr.Code != http.StatusBadRequest {
			t.Fatalf("unknown source create: status=%d body=%s", rr.Code, rr.Body.String())
		}
		// A source that belongs to another item must not be accepted.
		if rr := f.createRoomRequest(t, aliceToken, f.itemA, f.srcB, 0); rr.Code != http.StatusBadRequest {
			t.Fatalf("cross-item source create: status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
}

func pendingTargetTicks(t *testing.T, snapshot map[string]any) float64 {
	t.Helper()
	pending, _ := snapshot["pendingTransition"].(map[string]any)
	if pending == nil {
		return -1
	}
	value, _ := pending["targetPositionTicks"].(float64)
	return value
}

// TestWatchRoomRoutesReadyAndCommands covers the strict-attempt ownership/source
// checks, host-only commands, revision guard, command idempotency, clamped seek
// and token revocation.
func TestWatchRoomRoutesReadyAndCommands(t *testing.T) {
	withWatchRoomFixture(t, true, func(t *testing.T, f *watchRoomFixture) {
		aliceToken, _ := f.createWatchRoomUser(t, "alice", nil)
		bobToken, bobID := f.createWatchRoomUser(t, "bob", nil)
		roomID, invite, _, created := f.mustCreateRoom(t, aliceToken, f.itemA, f.srcA)
		epoch := uint64(created["sourceEpoch"].(float64))
		_, _ = f.mustJoinRoom(t, bobToken, roomID, invite)

		// The host's own attempt is accepted; a foreign attempt is not.
		hostAttempt := f.negotiateAttempt(t, aliceToken, f.itemA, f.srcA)
		if rr := f.readyRequest(t, aliceToken, roomID, epoch, hostAttempt, true); rr.Code != http.StatusOK {
			t.Fatalf("host ready: status=%d body=%s", rr.Code, rr.Body.String())
		}
		bobForeign := f.negotiateAttempt(t, bobToken, f.itemB, f.srcB)
		if rr := f.readyRequest(t, bobToken, roomID, epoch, bobForeign, true); rr.Code != http.StatusConflict {
			t.Fatalf("foreign attempt ready: status=%d body=%s", rr.Code, rr.Body.String())
		}
		// 同名不同源: an attempt on the other version is not the room's source.
		bobOtherVersion := f.negotiateAttempt(t, bobToken, f.itemA, f.srcA2)
		if rr := f.readyRequest(t, bobToken, roomID, epoch, bobOtherVersion, true); rr.Code != http.StatusConflict {
			t.Fatalf("other-version attempt ready: status=%d body=%s", rr.Code, rr.Body.String())
		}
		if rr := f.readyRequest(t, bobToken, roomID, epoch, hostAttempt, true); rr.Code != http.StatusConflict {
			t.Fatalf("host attempt used by another member: status=%d body=%s", rr.Code, rr.Body.String())
		}
		bobAttempt := f.negotiateAttempt(t, bobToken, f.itemA, f.srcA)
		bobReady := f.readyRequest(t, bobToken, roomID, epoch, bobAttempt, true)
		if bobReady.Code != http.StatusOK {
			t.Fatalf("guest ready: status=%d body=%s", bobReady.Code, bobReady.Body.String())
		}
		// All online members ready: the Play transition is booked.
		pending := f.roomSnapshot(t, aliceToken, roomID)["pendingTransition"]
		if pending == nil {
			t.Fatal("play transition not scheduled after all members became ready")
		}
		// Stale source epoch is rejected (the room has no route to change source,
		// so this is the epoch guard the store applies unchanged).
		if rr := f.readyRequest(t, bobToken, roomID, epoch+1, bobAttempt, true); rr.Code != http.StatusConflict {
			t.Fatalf("stale epoch ready: status=%d body=%s", rr.Code, rr.Body.String())
		}
		// Host-only commands.
		revision := uint64(f.roomSnapshot(t, aliceToken, roomID)["revision"].(float64))
		if rr := f.commandRequest(t, bobToken, roomID, revision, "bob-cmd", "pause", 0); rr.Code != http.StatusForbidden {
			t.Fatalf("guest command: status=%d body=%s", rr.Code, rr.Body.String())
		}
		if rr := f.commandRequest(t, aliceToken, roomID, revision-1, "stale-cmd", "pause", 0); rr.Code != http.StatusConflict {
			t.Fatalf("stale revision command: status=%d body=%s", rr.Code, rr.Body.String())
		}
		// The booked Play commits on the store ticker.
		waitForCondition(t, 4*time.Second, func() bool {
			return f.roomSnapshot(t, aliceToken, roomID)["phase"] == "playing"
		}, "room enters playing")
		playingRevision := uint64(f.roomSnapshot(t, aliceToken, roomID)["revision"].(float64))
		// A playing-room seek is clamped to the runtime and is commandId
		// idempotent inside the finite cache window.
		seekBody := f.commandRequest(t, aliceToken, roomID, playingRevision, "cmd-seek", "seek", int64(10*3600*10000000))
		if seekBody.Code != http.StatusOK {
			t.Fatalf("seek command: status=%d body=%s", seekBody.Code, seekBody.Body.String())
		}
		var seeked map[string]any
		_ = json.Unmarshal(seekBody.Body.Bytes(), &seeked)
		seekSnapshot, _ := seeked["snapshot"].(map[string]any)
		if pending, _ := seekSnapshot["pendingTransition"].(map[string]any); pending == nil || pending["kind"] != "seek" {
			t.Fatalf("seek not scheduled: %#v", seekSnapshot["pendingTransition"])
		}
		if got := int64(pendingTargetTicks(t, seekSnapshot)); got != int64(3600*10000000) {
			t.Fatalf("seek target = %d, want clamped runtime", got)
		}
		replayed := f.commandRequest(t, aliceToken, roomID, playingRevision, "cmd-seek", "seek", int64(10*3600*10000000))
		if replayed.Code != http.StatusOK {
			t.Fatalf("idempotent replay: status=%d body=%s", replayed.Code, replayed.Body.String())
		}
		var replayedPayload map[string]any
		_ = json.Unmarshal(replayed.Body.Bytes(), &replayedPayload)
		replayedSnapshot, _ := replayedPayload["snapshot"].(map[string]any)
		if uint64(replayedSnapshot["revision"].(float64)) != uint64(seekSnapshot["revision"].(float64)) {
			t.Fatalf("idempotent replay advanced revision: %v -> %v", seekSnapshot["revision"], replayedSnapshot["revision"])
		}
		if rr := f.commandRequest(t, aliceToken, roomID, playingRevision, "cmd-seek", "pause", 0); rr.Code != http.StatusConflict {
			t.Fatalf("command id conflict: status=%d body=%s", rr.Code, rr.Body.String())
		}
		// After the seek commits, a Pause is a real transport command.
		waitForCondition(t, 4*time.Second, func() bool {
			snapshot := f.roomSnapshot(t, aliceToken, roomID)
			return snapshot["pendingTransition"] == nil && snapshot["phase"] == "playing"
		}, "seek transition committed")
		pauseRevision := uint64(f.roomSnapshot(t, aliceToken, roomID)["revision"].(float64))
		if rr := f.commandRequest(t, aliceToken, roomID, pauseRevision, "cmd-pause", "pause", 0); rr.Code != http.StatusOK {
			t.Fatalf("pause command: status=%d body=%s", rr.Code, rr.Body.String())
		}
		waitForCondition(t, 4*time.Second, func() bool {
			return f.roomSnapshot(t, aliceToken, roomID)["phase"] == "paused"
		}, "room enters paused")
		// Revoking the token takes effect on the very next request, including a
		// long-lived member's room reads.
		disable := doAuthJSON(t, f.handler, http.MethodPut, "/admin/api/users/"+bobID,
			map[string]any{"enabled": false}, f.adminToken)
		if disable.Code != http.StatusOK {
			t.Fatalf("disable bob: status=%d body=%s", disable.Code, disable.Body.String())
		}
		if rr := doAuthJSON(t, f.handler, http.MethodGet, "/eio/watch/v1/Rooms/"+roomID, nil, bobToken); rr.Code != http.StatusUnauthorized {
			t.Fatalf("revoked room read: status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
}

// --- SSE ---

type watchRoomSSEReader struct {
	t      *testing.T
	reader *bufio.Reader
	cancel context.CancelFunc
}

type watchRoomSSEEvent struct {
	event string
	id    uint64
	data  []byte
}

func openWatchRoomSSE(t *testing.T, baseURL, token, roomID, lastEventID string) *watchRoomSSEReader {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/eio/watch/v1/Rooms/"+roomID+"/Events", nil)
	if err != nil {
		cancel()
		t.Fatalf("build SSE request: %v", err)
	}
	req.Header.Set("X-Emby-Token", token)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open SSE: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		cancel()
		t.Fatalf("SSE status=%d body=%s", response.StatusCode, body)
	}
	if contentType := response.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "text/event-stream") {
		t.Fatalf("SSE content type = %q", contentType)
	}
	reader := &watchRoomSSEReader{t: t, reader: bufio.NewReader(response.Body), cancel: cancel}
	t.Cleanup(func() {
		cancel()
		_ = response.Body.Close()
	})
	return reader
}

func (r *watchRoomSSEReader) next() (watchRoomSSEEvent, bool) {
	var event watchRoomSSEEvent
	for {
		line, err := r.reader.ReadString('\n')
		if err != nil {
			return event, false
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event.event != "" || event.data != nil {
				return event, true
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "id:"):
			value, _ := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "id:")), 10, 64)
			event.id = value
		case strings.HasPrefix(line, "event:"):
			event.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			event.data = append(event.data, []byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))...)
		}
	}
}

func decodeSSESnapshot(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("decode SSE data: %v (%s)", err, data)
	}
	snapshot, _ := payload["snapshot"].(map[string]any)
	if snapshot == nil {
		t.Fatalf("SSE event carried no snapshot: %s", data)
	}
	return snapshot
}

// TestWatchRoomRoutesSSE covers the first snapshot event, live delivery, the
// Last-Event-ID replay path, an out-of-window sequence and the room-closed
// termination.
func TestWatchRoomRoutesSSE(t *testing.T) {
	withWatchRoomFixture(t, true, func(t *testing.T, f *watchRoomFixture) {
		// The fixture's handler is served on an ephemeral loopback listener: a
		// real streaming response cannot be read from a ResponseRecorder.
		server := httptest.NewServer(f.handler)
		t.Cleanup(server.Close)
		aliceToken, _ := f.createWatchRoomUser(t, "alice", nil)
		bobToken, _ := f.createWatchRoomUser(t, "bob", nil)
		roomID, invite, _, created := f.mustCreateRoom(t, aliceToken, f.itemA, f.srcA)
		epoch := uint64(created["sourceEpoch"].(float64))

		stream := openWatchRoomSSE(t, server.URL, aliceToken, roomID, "")
		first, ok := stream.next()
		if !ok || first.event != "snapshot" {
			t.Fatalf("first SSE event = %#v, want snapshot", first)
		}
		snapshot := decodeSSESnapshot(t, first.data)
		if playbackStringField(snapshot, "phase") != "waiting" || first.id == 0 {
			t.Fatalf("first snapshot = %#v", snapshot)
		}
		stream.cancel()

		// Two events happen while the client is gone; reconnect with the last id
		// replays them instead of sending another snapshot.
		_, _ = f.mustJoinRoom(t, bobToken, roomID, invite)
		bobAttempt := f.negotiateAttempt(t, bobToken, f.itemA, f.srcA)
		if rr := f.readyRequest(t, bobToken, roomID, epoch, bobAttempt, true); rr.Code != http.StatusOK {
			t.Fatalf("bob ready: status=%d body=%s", rr.Code, rr.Body.String())
		}
		replay := openWatchRoomSSE(t, server.URL, aliceToken, roomID, strconv.FormatUint(first.id, 10))
		event, ok := replay.next()
		if !ok || event.event == "snapshot" {
			t.Fatalf("reconnect event = %#v, want replayed event", event)
		}
		if event.id <= first.id {
			t.Fatalf("replayed event id %d <= last id %d", event.id, first.id)
		}
		replay.cancel()

		// A sequence outside this process's stream cannot be positioned: the
		// server answers with a fresh snapshot instead of replaying.
		outOfWindow := openWatchRoomSSE(t, server.URL, aliceToken, roomID, "999999")
		event, ok = outOfWindow.next()
		if !ok || event.event != "snapshot" {
			t.Fatalf("out-of-window event = %#v, want snapshot", event)
		}
		outOfWindow.cancel()

		// Closing the room terminates the stream with a closed event.
		live := openWatchRoomSSE(t, server.URL, aliceToken, roomID, "")
		if event, ok := live.next(); !ok || event.event != "snapshot" {
			t.Fatalf("live first event = %#v", event)
		}
		if rr := doAuthJSON(t, f.handler, http.MethodDelete, "/eio/watch/v1/Rooms/"+roomID, nil, aliceToken); rr.Code != http.StatusNoContent {
			t.Fatalf("close room: status=%d body=%s", rr.Code, rr.Body.String())
		}
		closed, ok := live.next()
		if !ok || closed.event != "closed" {
			t.Fatalf("close event = %#v, want closed", closed)
		}
	})
}

// TestWatchRoomRoutesSSELastEventIDQuery covers the documented query fallback for
// clients that cannot set the Last-Event-ID header on a fetch-based reconnect.
func TestWatchRoomRoutesSSELastEventIDQuery(t *testing.T) {
	withWatchRoomFixture(t, true, func(t *testing.T, f *watchRoomFixture) {
		server := httptest.NewServer(f.handler)
		t.Cleanup(server.Close)
		aliceToken, _ := f.createWatchRoomUser(t, "alice", nil)
		roomID, _, _, _ := f.mustCreateRoom(t, aliceToken, f.itemA, f.srcA)
		req, err := http.NewRequest(http.MethodGet, server.URL+"/eio/watch/v1/Rooms/"+roomID+"/Events?lastEventId=999999", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Emby-Token", aliceToken)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("open SSE: %v", err)
		}
		defer response.Body.Close()
		reader := bufio.NewReader(response.Body)
		seenEvent := ""
		deadline := time.Now().Add(3 * time.Second)
		for seenEvent == "" && time.Now().Before(deadline) {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				t.Fatalf("read SSE: %v", readErr)
			}
			if strings.HasPrefix(line, "event:") {
				seenEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			}
		}
		if seenEvent != "snapshot" {
			t.Fatalf("first event = %q, want snapshot", seenEvent)
		}
	})
}
