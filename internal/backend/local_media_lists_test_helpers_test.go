package backend

// Shared fixtures for the proxy-local playlist/collection tests (execution
// package H). The upstream stubs answer only the shapes the local list code
// reads: login, item detail, PlaybackInfo, images and the wrapped user item
// endpoint. Every request is recorded so a test can prove the local container ID
// never reached an upstream.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

type localListUpstream struct {
	server *httptest.Server
	name   string
	userID string

	mu    sync.Mutex
	paths []string
	// rawRequests records "METHOD path?query" for the requests whose query an
	// assertion needs (currently the AddToPlaylistInfo compatibility path).
	rawRequests []string
	// addInfoResponse, when set, overrides the computed AddToPlaylistInfo answer.
	addInfoResponse map[string]any
	items           map[string]map[string]any
}

func newLocalListUpstream(t *testing.T, name string) *localListUpstream {
	t.Helper()
	upstream := &localListUpstream{
		name:   name,
		userID: "user-" + name,
		items:  map[string]map[string]any{},
	}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "token-" + name,
				"User":        map[string]any{"Id": upstream.userID, "Name": upstream.userID},
			})
			return
		}
		upstream.mu.Lock()
		upstream.paths = append(upstream.paths, r.Method+" "+r.URL.Path)
		upstream.rawRequests = append(upstream.rawRequests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		upstream.mu.Unlock()

		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "play-" + name,
				"MediaSources":  []any{map[string]any{"Id": "source-" + name, "Container": "mp4"}},
			})
		case strings.HasSuffix(path, "/AddToPlaylistInfo"):
			upstream.respondAddToPlaylistInfo(w, r)
		case strings.Contains(path, "/Images/"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("image-" + name))
		case strings.HasPrefix(path, "/Users/") && strings.Contains(path, "/Items/"):
			upstream.respondItem(w, strings.TrimPrefix(path[strings.Index(path, "/Items/"):], "/Items/"))
		case strings.HasPrefix(path, "/Users/") && strings.HasSuffix(path, "/Items"):
			upstream.respondItemsList(w, r)
		case strings.HasPrefix(path, "/Items/") && !strings.Contains(strings.TrimPrefix(path, "/Items/"), "/"):
			upstream.respondItem(w, strings.TrimPrefix(path, "/Items/"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

// respondItemsList answers a plain item listing (the aggregated root listing
// scans every upstream through it). IncludeItemTypes is honoured so a typed
// directory query returns only matching physical items; local-container discovery
// results can then be asserted without upstream movies mixing in.
func (u *localListUpstream) respondItemsList(w http.ResponseWriter, r *http.Request) {
	includeTypes := map[string]bool{}
	if raw := strings.TrimSpace(r.URL.Query().Get("IncludeItemTypes")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				includeTypes[strings.ToLower(trimmed)] = true
			}
		}
	}
	u.mu.Lock()
	items := make([]map[string]any, 0, len(u.items))
	for _, item := range u.items {
		clone := map[string]any{}
		for key, value := range item {
			clone[key] = value
		}
		if _, exists := clone["Type"]; !exists {
			clone["Type"] = "Movie"
		}
		if _, exists := clone["UserData"]; !exists {
			clone["UserData"] = map[string]any{}
		}
		if len(includeTypes) > 0 {
			itemType, _ := clone["Type"].(string)
			if !includeTypes[strings.ToLower(itemType)] {
				continue
			}
		}
		items = append(items, clone)
	}
	u.mu.Unlock()
	sort.Slice(items, func(i, j int) bool {
		left, _ := items[i]["Id"].(string)
		right, _ := items[j]["Id"].(string)
		return left < right
	})
	_ = json.NewEncoder(w).Encode(map[string]any{
		"Items":            items,
		"TotalRecordCount": len(items),
		"StartIndex":       0,
	})
}

// respondAddToPlaylistInfo answers the official PlaylistService lookup. The
// computed answer counts the requested Ids this upstream actually knows, which
// makes the translated physical IDs observable: a proxy that forwarded virtual
// IDs would report no duplicates.
func (u *localListUpstream) respondAddToPlaylistInfo(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	override := u.addInfoResponse
	known := make(map[string]bool, len(u.items))
	for id := range u.items {
		known[id] = true
	}
	u.mu.Unlock()
	if override != nil {
		_ = json.NewEncoder(w).Encode(override)
		return
	}
	itemCount := 0
	raw := r.URL.Query().Get("Ids")
	for _, part := range strings.Split(raw, ",") {
		if id := strings.TrimSpace(part); id != "" && known[id] {
			itemCount++
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ItemCount":          itemCount,
		"ContainsDuplicates": itemCount > 0,
	})
}

// setAddToPlaylistInfoResponse pins the AddToPlaylistInfo answer of this upstream.
func (u *localListUpstream) setAddToPlaylistInfoResponse(payload map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.addInfoResponse = payload
}

// rawRequestContaining reports the first recorded "METHOD path?query" containing
// needle, and whether one exists.
func (u *localListUpstream) rawRequestContaining(needle string) (string, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, request := range u.rawRequests {
		if strings.Contains(request, needle) {
			return request, true
		}
	}
	return "", false
}

func (u *localListUpstream) respondItem(w http.ResponseWriter, originalID string) {
	u.mu.Lock()
	item, ok := u.items[originalID]
	payload := map[string]any{}
	if ok {
		for key, value := range item {
			payload[key] = value
		}
	}
	u.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if _, exists := payload["Id"]; !exists {
		payload["Id"] = originalID
	}
	if _, exists := payload["Type"]; !exists {
		payload["Type"] = "Movie"
	}
	if _, exists := payload["UserData"]; !exists {
		payload["UserData"] = map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(payload)
}

// addItem registers one upstream item with optional extra fields (Name,
// OfficialRating, ImageTags...).
func (u *localListUpstream) addItem(id string, fields map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	item := map[string]any{"Id": id, "Name": "Item " + id}
	for key, value := range fields {
		item[key] = value
	}
	u.items[id] = item
}

func (u *localListUpstream) reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.paths = nil
}

func (u *localListUpstream) requestedPaths() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.paths...)
}

// localListFixture is one running test App with two fake upstream servers.
type localListFixture struct {
	app        *App
	handler    http.Handler
	upstreams  []*localListUpstream
	serverIDs  []string
	adminToken string
}

func withLocalListFixture(t *testing.T, fn func(fixture *localListFixture)) {
	t.Helper()
	first := newLocalListUpstream(t, "a")
	second := newLocalListUpstream(t, "b")
	withTempAppConfig(t, dualUpstreamConfig(first.server.URL, second.server.URL), func(app *App, handler http.Handler) {
		clients := app.Upstream.Clients()
		if len(clients) < 2 {
			t.Fatalf("expected two upstream clients, got %d", len(clients))
		}
		fixture := &localListFixture{
			app:        app,
			handler:    handler,
			upstreams:  []*localListUpstream{first, second},
			serverIDs:  []string{clients[0].ID, clients[1].ID},
			adminToken: loginTokenAs(t, handler, "admin", "secret"),
		}
		fn(fixture)
	})
}

// newItemID mints one stable virtual ID for the item and registers the physical
// copy on the fixture's upstream.
func (f *localListFixture) newItemID(upstreamIndex int, originalID string, fields map[string]any) string {
	f.upstreams[upstreamIndex].addItem(originalID, fields)
	return f.app.IDStore.GetOrCreateVirtualID(originalID, f.serverIDs[upstreamIndex])
}

func (f *localListFixture) createUser(t *testing.T, username, password string, servers []string, maxRating int) string {
	t.Helper()
	body := map[string]any{
		"username":       username,
		"password":       password,
		"allowedServers": servers,
	}
	if maxRating > 0 {
		body["maxParentalRating"] = maxRating
	}
	created := doAuthJSON(t, f.handler, http.MethodPost, "/admin/api/users", body, f.adminToken)
	if created.Code != http.StatusCreated {
		t.Fatalf("create user %s: status=%d body=%s", username, created.Code, created.Body.String())
	}
	return loginTokenAs(t, f.handler, username, password)
}

// decodeLocalListJSON decodes one JSON object response.
func decodeLocalListJSON(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response %q: %v", response.Body.String(), err)
	}
	return payload
}

// decodeLocalListItems decodes the Items array of a QueryResult response.
func decodeLocalListItems(t *testing.T, response *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	payload := decodeLocalListJSON(t, response)
	raw, ok := payload["Items"].([]any)
	if !ok {
		t.Fatalf("response has no Items array: %s", response.Body.String())
	}
	items := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		item, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("Items entry is not an object: %#v", entry)
		}
		items = append(items, item)
	}
	return items
}

// itemIDOf reads the Id field of one decoded item.
func itemIDOf(t *testing.T, item map[string]any) string {
	t.Helper()
	id, _ := item["Id"].(string)
	if id == "" {
		t.Fatalf("item has no Id: %#v", item)
	}
	return id
}

// playlistItemsPath is the official member listing of one local playlist.
func playlistItemsPath(playlistID string) string {
	return "/Playlists/" + playlistID + "/Items"
}

// containerParentPath is the ordinary directory read of a local container.
func containerParentPath(containerID string) string {
	return "/Items?ParentId=" + containerID
}

// containsRequestedPath reports whether one recorded upstream path equals or ends
// with want.
func containsRequestedPath(paths []string, want string) bool {
	for _, path := range paths {
		if path == want || strings.HasSuffix(path, " "+want) {
			return true
		}
	}
	return false
}

// requestedPathContaining reports whether any recorded request path contains the
// needle. Tests use it to prove a local container ID never left the proxy.
func requestedPathContaining(paths []string, needle string) bool {
	for _, path := range paths {
		if strings.Contains(path, needle) {
			return true
		}
	}
	return false
}
