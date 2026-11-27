package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Emby played-state compatibility routes (plan §B1): mark played / mark unplayed /
// the legacy POST .../Delete form, DatePlayed, the shared local persistence and
// the resulting UserItemDataDto. Every request goes through App.Handler(); all
// upstream traffic terminates in isolated fake servers.

// playedItemsStub is a minimal Emby upstream that records the played-state writes
// it receives and can fail or answer without a body on demand.
type playedItemsStub struct {
	mu            sync.Mutex
	playedPaths   []string
	userDataPaths []string
	detailPaths   []string
	// playedStatus forces that status for every PlayedItems write (0 answers a DTO).
	playedStatus int
	// playedNoBody answers a successful PlayedItems write with no JSON body.
	playedNoBody bool
	// userDataStatus forces that status for the UserData fallback write.
	userDataStatus int
	// detailStatus forces that status for GET /Users/{u}/Items/{id}.
	detailStatus int
	// items maps an upstream original item ID to the detail payload.
	items map[string]map[string]any
	// upstreamUser is the real user ID this fake upstream logs in as.
	upstreamUser  string
	upstreamToken string
	server        *httptest.Server
}

func newPlayedItemsStub(t *testing.T) *playedItemsStub {
	t.Helper()
	stub := &playedItemsStub{items: map[string]map[string]any{}, upstreamUser: "user-a", upstreamToken: "tok-a"}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			writeJSON(w, http.StatusOK, map[string]any{"AccessToken": stub.upstreamToken, "User": map[string]any{"Id": stub.upstreamUser}})
			return
		}
		userPrefix := "/Users/" + stub.upstreamUser + "/Items/"
		path := r.URL.Path
		if index := strings.Index(path, "/PlayedItems/"); index >= 0 && strings.HasPrefix(path, "/Users/") {
			stub.mu.Lock()
			stub.playedPaths = append(stub.playedPaths, r.Method+" "+path)
			status, noBody := stub.playedStatus, stub.playedNoBody
			stub.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			original := path[index+len("/PlayedItems/"):]
			if noBody {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ItemId":                original,
				"UserId":                "user-a",
				"Played":                r.Method == http.MethodPost,
				"PlaybackPositionTicks": 0,
				"IsFavorite":            false,
				"PlayCount":             0,
			})
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(path, userPrefix) && strings.HasSuffix(path, "/UserData") {
			stub.mu.Lock()
			stub.userDataPaths = append(stub.userDataPaths, path)
			status := stub.userDataStatus
			stub.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			original := strings.TrimSuffix(strings.TrimPrefix(path, userPrefix), "/UserData")
			played, _ := body["Played"].(bool)
			writeJSON(w, http.StatusOK, map[string]any{
				"ItemId": original, "UserId": "user-a", "Played": played,
				"PlaybackPositionTicks": 0, "IsFavorite": false, "PlayCount": 0,
			})
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(path, userPrefix) {
			original := strings.TrimPrefix(path, userPrefix)
			if original == "" || strings.Contains(original, "/") {
				http.NotFound(w, r)
				return
			}
			stub.mu.Lock()
			stub.detailPaths = append(stub.detailPaths, original)
			status := stub.detailStatus
			item := stub.items[original]
			stub.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			if item != nil {
				writeJSON(w, http.StatusOK, item)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"Id": original, "Type": "Movie", "UserData": map[string]any{"Played": false}})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *playedItemsStub) recordedPlayed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.playedPaths...)
}

func (s *playedItemsStub) recordedUserData() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.userDataPaths...)
}

func (s *playedItemsStub) recordedDetails() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.detailPaths...)
}

// createLocalUserWithToken creates one local user through the admin API and logs
// it in.
func createLocalUserWithToken(t *testing.T, handler http.Handler, username, password string, extra map[string]any) (userID, token string) {
	t.Helper()
	adminToken := loginTokenAs(t, handler, "admin", "secret")
	payload := map[string]any{"username": username, "password": password}
	for key, value := range extra {
		payload[key] = value
	}
	created := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users", payload, adminToken)
	if created.Code != http.StatusCreated {
		t.Fatalf("create user %s: status=%d body=%s", username, created.Code, created.Body.String())
	}
	userID = ""
	if list := doAuthJSON(t, handler, http.MethodGet, "/admin/api/users", nil, adminToken); list.Code == http.StatusOK {
		var users []map[string]any
		_ = json.Unmarshal(list.Body.Bytes(), &users)
		for _, user := range users {
			if user["username"] == username {
				userID, _ = user["id"].(string)
			}
		}
	}
	if userID == "" {
		t.Fatalf("user %s not found after creation", username)
	}
	return userID, loginTokenAs(t, handler, username, password)
}

func decodePlayedItemDTO(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if response.Code != http.StatusOK {
		t.Fatalf("played-item status=%d body=%s, want 200", response.Code, response.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal played-item DTO: %v (body=%s)", err, response.Body.String())
	}
	if _, ok := payload["ItemId"].(string); !ok {
		t.Fatalf("played-item DTO has no ItemId: %#v", payload)
	}
	return payload
}

func TestPlayedItemMarkAndUnmarkDTO(t *testing.T) {
	stub := newPlayedItemsStub(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		base := "/Users/" + userID + "/PlayedItems/" + virtualItem

		marked := decodePlayedItemDTO(t, doAuthJSON(t, handler, http.MethodPost, base, nil, token))
		if marked["ItemId"] != virtualItem {
			t.Fatalf("marked ItemId=%v, want the virtual ID %q", marked["ItemId"], virtualItem)
		}
		if played, _ := marked["Played"].(bool); !played {
			t.Fatalf("marked DTO Played=%v, want true", marked["Played"])
		}
		if marked["UserId"] != userID {
			t.Fatalf("marked UserId=%v, want %q", marked["UserId"], userID)
		}
		paths := stub.recordedPlayed()
		if len(paths) != 1 || paths[0] != "POST /Users/user-a/PlayedItems/item-a" {
			t.Fatalf("upstream played writes=%v", paths)
		}
		progress, err := app.WatchStore.GetProgress(userID, virtualItem)
		if err != nil || progress == nil || !progress.Played {
			t.Fatalf("local record after mark = %#v err=%v, want played", progress, err)
		}

		unmarked := decodePlayedItemDTO(t, doAuthJSON(t, handler, http.MethodDelete, base, nil, token))
		if played, _ := unmarked["Played"].(bool); played {
			t.Fatalf("DELETE DTO Played=%v, want false", unmarked["Played"])
		}
		paths = stub.recordedPlayed()
		if len(paths) != 2 || paths[1] != "DELETE /Users/user-a/PlayedItems/item-a" {
			t.Fatalf("upstream played writes after DELETE=%v", paths)
		}
		if progress, _ := app.WatchStore.GetProgress(userID, virtualItem); progress == nil || progress.Played {
			t.Fatalf("local record after DELETE = %#v, want unplayed", progress)
		}

		// The legacy unplayed form reaches the same upstream method and state.
		legacy := decodePlayedItemDTO(t, doAuthJSON(t, handler, http.MethodPost, base+"/Delete", nil, token))
		if played, _ := legacy["Played"].(bool); played {
			t.Fatalf("legacy unplayed DTO Played=%v, want false", legacy["Played"])
		}
		paths = stub.recordedPlayed()
		// Both unplayed forms use the canonical upstream DELETE method; only the
		// client-facing route spelling differs.
		if len(paths) != 3 || paths[2] != "DELETE /Users/user-a/PlayedItems/item-a" {
			t.Fatalf("upstream played writes after legacy unplayed=%v", paths)
		}
	})
}

func TestPlayedItemAliasAggregationAndAccountIsolation(t *testing.T) {
	stub := newPlayedItemsStub(t)
	otherServer := newPlayedItemsStub(t)
	otherServer.upstreamUser, otherServer.upstreamToken = "user-b", "tok-b"
	withTempAppConfig(t, dualUpstreamConfig(stub.server.URL, otherServer.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		otherUserID, otherToken := createLocalUserWithToken(t, handler, "other-viewer", "otherpass", nil)
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		// A previously published alias of the same physical copy: both virtual IDs
		// share the verified (original ID, server) pair.
		aliasItem := app.IDStore.GetOrCreateVirtualID("item-a-copy", serverID)
		app.IDStore.AssociateAdditionalInstance(aliasItem, "item-a", serverID)
		if aliases := app.IDStore.AliasVirtualIDs(virtualItem); !containsString(aliases, aliasItem) {
			t.Fatalf("alias family = %v, want it to contain %q", aliases, aliasItem)
		}

		if response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+userID+"/PlayedItems/"+virtualItem, nil, token); response.Code != http.StatusOK {
			t.Fatalf("mark status=%d body=%s", response.Code, response.Body.String())
		}
		aliasProgress, err := app.WatchStore.GetProgress(userID, aliasItem)
		if err != nil || aliasProgress == nil || !aliasProgress.Played {
			t.Fatalf("alias record after mark = %#v err=%v, want played", aliasProgress, err)
		}

		// Another local account cannot act through this identity, and cannot name
		// itself in the query either.
		if response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+otherUserID+"/PlayedItems/"+virtualItem, nil, token); response.Code != http.StatusForbidden {
			t.Fatalf("foreign path user status=%d body=%s, want 403", response.Code, response.Body.String())
		}
		if response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+userID+"/PlayedItems/"+virtualItem+"?UserId="+otherUserID, nil, token); response.Code != http.StatusBadRequest {
			t.Fatalf("foreign query user status=%d body=%s, want 400", response.Code, response.Body.String())
		}
		if paths := stub.recordedPlayed(); len(paths) != 1 {
			t.Fatalf("foreign identity attempts reached the upstream: %v", paths)
		}
		if paths := otherServer.recordedPlayed(); len(paths) != 0 {
			t.Fatalf("the item's non-selected replica was written: %v", paths)
		}

		// The other account's own write is stored for that account only.
		if response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+otherUserID+"/PlayedItems/"+virtualItem, nil, otherToken); response.Code != http.StatusOK {
			t.Fatalf("other user mark status=%d body=%s", response.Code, response.Body.String())
		}
		otherProgress, err := app.WatchStore.GetProgress(otherUserID, virtualItem)
		if err != nil || otherProgress == nil || !otherProgress.Played {
			t.Fatalf("other user's record = %#v err=%v, want played", otherProgress, err)
		}
		childProgress, err := app.WatchStore.GetProgress(userID, aliasItem)
		if err != nil || childProgress == nil || !childProgress.Played {
			t.Fatalf("first user's record changed with the other account: %#v err=%v", childProgress, err)
		}
	})
}

func TestPlayedItemDatePlayedAndPreservedFields(t *testing.T) {
	stub := newPlayedItemsStub(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		base := "/Users/" + userID + "/PlayedItems/" + virtualItem
		// A favourite and a resume position must survive an explicit played change.
		if err := app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID: userID, VirtualItemID: virtualItem, ServerID: serverID, OriginalItemID: "item-a",
			ItemType: "Movie", PositionTicks: 500, RuntimeTicks: 10000, IsFavorite: true,
		}); err != nil {
			t.Fatal(err)
		}

		if response := doAuthJSON(t, handler, http.MethodPost, base+"?DatePlayed=not-a-date", nil, token); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid DatePlayed status=%d body=%s, want 400", response.Code, response.Body.String())
		}
		if paths := stub.recordedPlayed(); len(paths) != 0 {
			t.Fatalf("invalid DatePlayed reached the upstream: %v", paths)
		}

		marked := decodePlayedItemDTO(t, doAuthJSON(t, handler, http.MethodPost, base+"?DatePlayed=20240102030405", nil, token))
		if played, _ := marked["Played"].(bool); !played {
			t.Fatalf("DatePlayed mark DTO Played=%v", marked["Played"])
		}
		if got := marked["LastPlayedDate"]; got != "2024-01-02T03:04:05.0000000Z" {
			t.Fatalf("DTO LastPlayedDate=%v, want the reported UTC date", got)
		}
		progress, err := app.WatchStore.GetProgress(userID, virtualItem)
		if err != nil || progress == nil {
			t.Fatalf("record after DatePlayed mark: %#v err=%v", progress, err)
		}
		wantMillis := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC).UnixMilli()
		if progress.LastPlayed != wantMillis {
			t.Fatalf("local LastPlayed=%d, want %d", progress.LastPlayed, wantMillis)
		}
		if !progress.Played || !progress.IsFavorite || progress.PositionTicks != 500 || progress.RuntimeTicks != 10000 {
			t.Fatalf("played change disturbed other user-data fields: %#v", progress)
		}
		firstRevision := progress.PlayedRevision
		if firstRevision == 0 {
			t.Fatal("explicit played change did not allocate a revision")
		}

		// Unplayed keeps the date's field semantics and still orders by the write
		// revision, not by the reported date.
		unmarked := decodePlayedItemDTO(t, doAuthJSON(t, handler, http.MethodDelete, base, nil, token))
		if played, _ := unmarked["Played"].(bool); played {
			t.Fatalf("unplayed DTO Played=%v", unmarked["Played"])
		}
		progress, err = app.WatchStore.GetProgress(userID, virtualItem)
		if err != nil || progress == nil {
			t.Fatalf("record after unplayed: %#v err=%v", progress, err)
		}
		if progress.Played || !progress.IsFavorite || progress.PositionTicks != 500 {
			t.Fatalf("unplayed change disturbed other user-data fields: %#v", progress)
		}
		if progress.PlayedRevision <= firstRevision {
			t.Fatalf("unplayed revision=%d, want > %d", progress.PlayedRevision, firstRevision)
		}
	})
}

func TestPlayedItemCompleteSeasonSet(t *testing.T) {
	stub := newPlayedItemsStub(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		client := app.Upstream.ClientByID(serverID)
		harness := &episodeTestHarness{
			t: t, app: app, store: app.EpisodeInventory, idStore: app.IDStore,
			watch: app.WatchStore, client: client, now: app.EpisodeInventory.clock(),
		}
		countHarnessSeries(t, harness, "series-1", []int{1, 2}, "season-1")
		app.IDStore.RegisterResourceParent("season", serverID, "season-1", "series-1")
		seasonVirtual := app.IDStore.GetOrCreateVirtualID("season-1", serverID)

		response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+userID+"/PlayedItems/"+seasonVirtual, nil, token)
		dto := decodePlayedItemDTO(t, response)
		if dto["ItemId"] != seasonVirtual {
			t.Fatalf("season DTO ItemId=%v, want %q", dto["ItemId"], seasonVirtual)
		}
		if played, _ := dto["Played"].(bool); !played {
			t.Fatalf("season DTO Played=%v", dto["Played"])
		}
		// The whole provable episode set is written, not only the container row.
		for _, original := range []string{"season-1", "ep-01", "ep-02"} {
			virtualID := app.IDStore.GetOrCreateVirtualID(original, serverID)
			progress, err := app.WatchStore.GetProgress(userID, virtualID)
			if err != nil || progress == nil || !progress.Played {
				t.Fatalf("%s not marked played: %#v err=%v", original, progress, err)
			}
		}
		if paths := stub.recordedPlayed(); len(paths) != 1 || paths[0] != "POST /Users/user-a/PlayedItems/season-1" {
			t.Fatalf("upstream played writes=%v", paths)
		}
	})
}

func TestPlayedItemUnknownContainerSetRejected(t *testing.T) {
	stub := newPlayedItemsStub(t)
	stub.items["series-x"] = map[string]any{"Id": "series-x", "Type": "Series"}
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		seriesVirtual := app.IDStore.GetOrCreateVirtualID("series-x", serverID)

		response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+userID+"/PlayedItems/"+seriesVirtual, nil, token)
		if response.Code != http.StatusBadGateway {
			t.Fatalf("unverified season status=%d body=%s, want retryable 502", response.Code, response.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload["retryable"] != true || payload["kind"] != "watch-container-write-failed" {
			t.Fatalf("unverified season error=%#v", payload)
		}
		if paths := stub.recordedPlayed(); len(paths) != 0 {
			t.Fatalf("an unprovable container set reached the upstream: %v", paths)
		}
		if progress, _ := app.WatchStore.GetProgress(userID, seriesVirtual); progress != nil {
			t.Fatalf("an unprovable container set was persisted locally: %#v", progress)
		}
	})
}

func TestPlayedItemParentalRestrictionBlocksWrite(t *testing.T) {
	stub := newPlayedItemsStub(t)
	stub.items["item-a"] = map[string]any{"Id": "item-a", "Type": "Movie", "OfficialRating": "R"}
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		kidID, kidToken := createLocalUserWithToken(t, handler, "kid", "kidpass123", map[string]any{"maxParentalRating": 5})
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+kidID+"/PlayedItems/"+virtualItem, nil, kidToken)
		if response.Code != http.StatusForbidden {
			t.Fatalf("restricted mark status=%d body=%s, want 403", response.Code, response.Body.String())
		}
		if paths := stub.recordedPlayed(); len(paths) != 0 {
			t.Fatalf("restricted content reached the upstream: %v", paths)
		}
		if progress, _ := app.WatchStore.GetProgress(kidID, virtualItem); progress != nil {
			t.Fatalf("restricted content was persisted locally: %#v", progress)
		}
	})
}

func TestPlayedItemUpstreamRefusalPreservesLocalState(t *testing.T) {
	stub := newPlayedItemsStub(t)
	stub.playedStatus = http.StatusInternalServerError
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+userID+"/PlayedItems/"+virtualItem, nil, token)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("refused mark status=%d body=%s, want the upstream status", response.Code, response.Body.String())
		}
		if paths := stub.recordedPlayed(); len(paths) != 1 {
			t.Fatalf("upstream played attempts=%v, want exactly one", paths)
		}
		if progress, _ := app.WatchStore.GetProgress(userID, virtualItem); progress != nil {
			t.Fatalf("a refused upstream write was persisted locally: %#v", progress)
		}
	})
}

func TestPlayedItemLocalPersistenceFailureIsRetryable(t *testing.T) {
	stub := newPlayedItemsStub(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		if err := app.WatchStore.db.exec("DROP TABLE user_watch_progress"); err != nil {
			t.Fatalf("drop watch table: %v", err)
		}
		response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+userID+"/PlayedItems/"+virtualItem, nil, token)
		if response.Code != http.StatusBadGateway {
			t.Fatalf("local failure status=%d body=%s, want 502", response.Code, response.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload["retryable"] != true || payload["kind"] != "watch-container-write-failed" {
			t.Fatalf("local failure error=%#v", payload)
		}
		// The upstream write happened exactly once; only the local persistence
		// failed, and it must not be retried by the handler itself.
		if paths := stub.recordedPlayed(); len(paths) != 1 {
			t.Fatalf("upstream played attempts=%v, want one", paths)
		}
	})
}

func TestPlayedItemUpstreamMissingRouteFallsBackToUserData(t *testing.T) {
	stub := newPlayedItemsStub(t)
	stub.playedStatus = http.StatusNotFound
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		dto := decodePlayedItemDTO(t, doAuthJSON(t, handler, http.MethodPost, "/Users/"+userID+"/PlayedItems/"+virtualItem, nil, token))
		if dto["ItemId"] != virtualItem {
			t.Fatalf("fallback DTO ItemId=%v, want %q", dto["ItemId"], virtualItem)
		}
		if played, _ := dto["Played"].(bool); !played {
			t.Fatalf("fallback DTO Played=%v", dto["Played"])
		}
		if paths := stub.recordedPlayed(); len(paths) != 1 {
			t.Fatalf("upstream PlayedItems attempts=%v, want one", paths)
		}
		if paths := stub.recordedUserData(); len(paths) != 1 || paths[0] != "/Users/user-a/Items/item-a/UserData" {
			t.Fatalf("fallback UserData writes=%v", paths)
		}
		if progress, _ := app.WatchStore.GetProgress(userID, virtualItem); progress == nil || !progress.Played {
			t.Fatalf("fallback write was not persisted locally: %#v", progress)
		}
	})
}

func TestPlayedItemAcceptedWithoutDTOReadsStateBack(t *testing.T) {
	stub := newPlayedItemsStub(t)
	stub.playedNoBody = true
	stub.items["item-a"] = map[string]any{
		"Id": "item-a", "Type": "Movie",
		"UserData": map[string]any{"Played": true, "PlaybackPositionTicks": 321},
	}
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		dto := decodePlayedItemDTO(t, doAuthJSON(t, handler, http.MethodPost, "/Users/"+userID+"/PlayedItems/"+virtualItem, nil, token))
		if dto["ItemId"] != virtualItem || dto["Played"] != true {
			t.Fatalf("read-back DTO=%#v, want item %q played", dto, virtualItem)
		}
		details := stub.recordedDetails()
		found := false
		for _, original := range details {
			if original == "item-a" {
				found = true
			}
		}
		if !found {
			t.Fatalf("state was not read back from the upstream item: %v", details)
		}
	})
}

func TestPlayedItemWithoutReliableReadBackIsNotAnEmptyDTO(t *testing.T) {
	stub := newPlayedItemsStub(t)
	stub.playedNoBody = true
	// The item read succeeds but carries no UserData block: no state can be
	// confirmed, so the route must not answer an empty DTO as if it were correct.
	stub.items["item-a"] = map[string]any{"Id": "item-a", "Type": "Movie"}
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, app, "child")
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		response := doAuthJSON(t, handler, http.MethodPost, "/Users/"+userID+"/PlayedItems/"+virtualItem, nil, token)
		if response.Code != http.StatusBadGateway {
			t.Fatalf("unconfirmed state status=%d body=%s, want 502", response.Code, response.Body.String())
		}
		if strings.Contains(response.Body.String(), `"Played":true`) || strings.Contains(response.Body.String(), `"Played": true`) {
			t.Fatalf("unconfirmed read-back answered a claimed state: %s", response.Body.String())
		}
		if paths := stub.recordedPlayed(); len(paths) != 1 {
			t.Fatalf("upstream played attempts=%v, want one", paths)
		}
	})
}

func TestPlayedItemAdminUsesSharedUpstreamAccount(t *testing.T) {
	stub := newPlayedItemsStub(t)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		dto := decodePlayedItemDTO(t, doAuthJSON(t, handler, http.MethodPost,
			"/Users/"+app.Auth.ProxyUserID()+"/PlayedItems/"+virtualItem, nil, adminToken))
		if dto["ItemId"] != virtualItem {
			t.Fatalf("admin DTO ItemId=%v, want %q", dto["ItemId"], virtualItem)
		}
		if played, _ := dto["Played"].(bool); !played {
			t.Fatalf("admin DTO Played=%v", dto["Played"])
		}
		// The shared aggregated upstream account carries the write; the admin has
		// no local watch record, exactly like the existing UserData entry point.
		if paths := stub.recordedPlayed(); len(paths) != 1 || paths[0] != "POST /Users/user-a/PlayedItems/item-a" {
			t.Fatalf("admin upstream played writes=%v", paths)
		}
		if progress, _ := app.WatchStore.GetProgress(app.Auth.ProxyUserID(), virtualItem); progress != nil {
			t.Fatalf("admin played state was persisted locally: %#v", progress)
		}
	})
}
