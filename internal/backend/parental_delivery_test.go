package backend

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// Use the same signed-in user across policy edits. In particular, a URL issued
// while an item was visible must pass the current policy on every EIO request.
func TestParentalVisibilityAndDelivery(t *testing.T) {
	db, err := openSQLite(filepath.Join(t.TempDir(), "parental.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeSQLite(db)
	users, err := NewUserStore(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := users.CreateWithPolicy("viewer", randomHex(16), nil, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	watch, err := NewWatchStore(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := NewIDStore(t.TempDir(), nil, "catalog")
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Close()
	items := []map[string]any{
		{"Id": "edge", "Name": "Boundary", "Type": "Movie", "OfficialRating": "PG-13"},
		{"Id": "adult", "Name": "OverLimit", "Type": "Movie", "OfficialRating": "R"},
		{"Id": "blank", "Name": "NoRating", "Type": "Movie"},
		{"Id": "custom", "Name": "Override", "Type": "Movie", "OfficialRating": "G", "CustomRating": "TV-MA"},
		{"Id": "unknown", "Name": "Unknown", "Type": "Movie", "OfficialRating": "unmapped"},
		{"Id": "episode", "Name": "Inherited", "Type": "Episode", "SeriesId": "series"},
	}
	byID := map[string]map[string]any{"series": {"Id": "series", "Type": "Series", "OfficialRating": "TV-14"}}
	virtual := map[string]string{}
	for _, item := range items {
		id := item["Id"].(string)
		byID[id] = item
		virtual[id] = ids.GetOrCreateVirtualID(id, "catalog")
		if id == "edge" || id == "adult" {
			err := watch.RecordProgress(&WatchProgress{
				ProxyUserID: viewer.ID, VirtualItemID: virtual[id], ServerID: "catalog", OriginalItemID: id,
				ItemType: "Movie", Name: item["Name"].(string), PositionTicks: 3_000_000_000, RuntimeTicks: 36_000_000_000,
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	virtual["offline"] = ids.GetOrCreateVirtualID("offline", "catalog")
	library := ids.GetOrCreateVirtualID("library", "catalog")
	var reads, probes, plans atomic.Int32
	const cdn = "https://cdn.example.invalid/allowed.mkv?sig=test%2Fvalue"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		send := func(payload any) { _ = json.NewEncoder(w).Encode(payload) }
		path := r.URL.Path
		switch {
		case path == "/Users/up/Items/Latest":
			send(items)
		case path == "/Search/Hints":
			send(map[string]any{"SearchHints": items})
		case path == "/Items" || path == "/Users/up/Items":
			if queryValue(r.URL.Query(), "Ids") == "" {
				send(map[string]any{"Items": items, "TotalRecordCount": len(items)})
				return
			}
			var batch []map[string]any
			for _, key := range strings.Split(queryValue(r.URL.Query(), "Ids"), ",") {
				if item := byID[key]; item != nil {
					batch = append(batch, item)
				}
			}
			send(map[string]any{"Items": batch, "TotalRecordCount": len(batch)})
		case strings.HasPrefix(path, "/Users/up/Items/"):
			item := byID[strings.TrimPrefix(path, "/Users/up/Items/")]
			if item == nil {
				w.WriteHeader(503)
				return
			}
			send(item)
		case strings.HasSuffix(path, "/PlaybackInfo"):
			plans.Add(1)
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/Items/"), "/PlaybackInfo")
			source := map[string]any{"Id": "source-" + id, "Container": "mkv", "SupportsDirectPlay": true, "Protocol": "File", "DirectStreamUrl": "/Videos/" + id + "/stream.mkv"}
			send(map[string]any{"PlaySessionId": "session-" + id, "MediaSources": []any{source}})
		case path == "/Videos/edge/stream.mkv":
			if r.Header.Get("Range") == "bytes=0-0" {
				probes.Add(1)
				w.Header().Set("Location", cdn)
				w.WriteHeader(302)
				return
			}
			reads.Add(1)
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Range", "bytes 0-3/4")
			w.WriteHeader(206)
			_, _ = io.WriteString(w, "test")
		default:
			t.Error("unexpected fixture route")
			w.WriteHeader(404)
		}
	}))
	defer origin.Close()
	cfg := UpstreamConfig{ID: "catalog", PlaybackMode: "direct"}
	client := &UpstreamClient{
		ID: cfg.ID, Config: cfg, Online: true, AccessToken: "fixture-upstream", UserID: "up",
		BaseURL: origin.URL, StreamBaseURL: origin.URL, httpClient: origin.Client(), transport: http.DefaultTransport,
	}
	app := &App{
		UserStore: users, WatchStore: watch, IDStore: ids, StreamResources: newStreamResourceStore(),
		Upstream: &UpstreamPool{clients: []*UpstreamClient{client}},
		ConfigStore: &ConfigStore{config: &Config{
			Server: ServerConfig{ID: "local"}, Playback: PlaybackConfig{Mode: "proxy"}, Upstream: []UpstreamConfig{cfg},
		}},
	}
	const session = "fixture-viewer"
	app.Auth = &AuthManager{tokens: map[string]tokenInfo{session: {Role: "user", UserID: viewer.ID, CredentialVersion: &viewer.CredentialVersion}}}
	policy := func(max int, block bool) {
		t.Helper()
		body := fmt.Sprintf("{\"maxParentalRating\":%d,\"blockUnratedItems\":%t}", max, block)
		r := httptest.NewRequest("PUT", "/admin/api/users/"+viewer.ID, strings.NewReader(body))
		r.SetPathValue("id", viewer.ID)
		w := httptest.NewRecorder()
		app.handleAdminUsersUpdate(w, r)
		if w.Code != 200 {
			t.Fatalf("edit policy: %d", w.Code)
		}
	}
	get := func(handler http.HandlerFunc, path, id string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.SetPathValue("itemId", virtual[id])
		r.SetPathValue("userId", viewer.ID)
		r.Header.Set("X-Emby-Token", session)
		if strings.HasPrefix(path, "/Videos/") {
			r.SetPathValue("rest", strings.TrimPrefix(r.URL.Path, "/Videos/"+virtual[id]+"/"))
			r.Header.Set("Range", "bytes=0-3")
		}
		w := httptest.NewRecorder()
		app.withContext(app.requireAuth(handler))(w, r)
		if w.Code != want || want != 302 && w.Header().Get("Location") != "" {
			t.Fatalf("%s %s status=%d, want %d", strings.Split(path, "/")[1], id, w.Code, want)
		}
		return w
	}
	playback := func(id string, status int) string {
		t.Helper()
		w := get(app.handlePlaybackInfo, "/Items/"+virtual[id]+"/PlaybackInfo", id, status)
		if status != 200 {
			return ""
		}
		var body struct {
			MediaSources []struct{ DirectStreamUrl string }
		}
		if json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.MediaSources) != 1 {
			t.Fatal("expected a single playable source")
		}
		if strings.Contains(w.Body.String(), "fixture-upstream") || strings.Contains(w.Body.String(), origin.URL) {
			t.Fatal("PlaybackInfo must leave the handoff to the authorized media request")
		}
		if !strings.HasPrefix(body.MediaSources[0].DirectStreamUrl, "/Videos/"+virtual[id]+"/eio-resource/") {
			t.Fatal("missing EIO playback entry")
		}
		return body.MediaSources[0].DirectStreamUrl
	}
	old := playback("adult", 200)
	prefix := "/Users/" + viewer.ID + "/Items/"
	for _, tc := range []struct {
		max     int
		block   bool
		visible []string
	}{
		{0, false, []string{"Boundary", "Inherited", "NoRating", "OverLimit", "Override", "Unknown"}},
		{7, false, []string{"Boundary", "NoRating"}},
		{0, true, []string{"Boundary", "Inherited", "OverLimit", "Override"}},
		{7, true, []string{"Boundary"}},
	} {
		policy(tc.max, tc.block)
		for _, endpoint := range []struct {
			name, path, key string
			handler         http.HandlerFunc
		}{
			{"Library", "/Users/" + viewer.ID + "/Items?ParentId=" + library + "&Recursive=true", "Items", app.handleUserItems},
			{"Search", "/Items?SearchTerm=movie", "Items", app.handleItemsCollection},
			{"Latest", prefix + "Latest?ParentId=" + library, "", app.handleUserItemsLatest},
			{"Hints", "/Search/Hints?SearchTerm=movie", "SearchHints", app.handleSearchHints},
			{"Resume", prefix + "Resume", "Items", app.handleUserItemsResume},
		} {
			w := get(endpoint.handler, endpoint.path, "", 200)
			var payload any
			if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
				t.Fatal(err)
			}
			if endpoint.key != "" {
				envelope, ok := payload.(map[string]any)
				if !ok {
					t.Fatalf("%s expected object", endpoint.name)
				}
				payload = envelope[endpoint.key]
			}
			var names []string
			for _, item := range asItems(payload) {
				name, _ := item["Name"].(string)
				names = append(names, name)
			}
			slices.Sort(names)
			want := tc.visible
			if endpoint.name == "Resume" {
				want = []string{"Boundary"}
				if tc.max == 0 {
					want = append(want, "OverLimit")
				}
			}
			t.Logf("max=%d block=%t %s titles=%v", tc.max, tc.block, endpoint.name, names)
			if !slices.Equal(names, want) {
				t.Errorf("%s returned %v, want %v", endpoint.name, names, want)
			}
		}
	}
	before := plans.Load()
	for _, id := range []string{"adult", "episode", "blank", "unknown", "custom", "offline"} {
		want := 403
		if id == "offline" {
			want = 502
		}
		get(app.handleUserItemByID, prefix+virtual[id], id, want)
		playback(id, want)
		get(app.handleVideoProxy, "/Videos/"+virtual[id]+"/stream.mkv", id, want)
	}
	get(app.handleVideoProxy, old, "adult", 403)
	if plans.Load() != before || probes.Load() != 0 || reads.Load() != 0 {
		t.Fatal("denied media reached upstream playback")
	}
	get(app.handleUserItemByID, prefix+virtual["edge"], "edge", 200)
	for _, mode := range []string{"direct", "redirect", "proxy"} {
		client.Config.PlaybackMode = mode
		get(app.handleVideoProxy, old, "adult", 403)
		media := playback("edge", 200)
		want := 302
		if mode == "proxy" {
			want = 206
		}
		w := get(app.handleVideoProxy, media, "edge", want)
		location := w.Header().Get("Location")
		switch mode {
		case "direct":
			if !strings.HasPrefix(location, origin.URL+"/Videos/edge/stream.mkv?") || probes.Load() != 0 || reads.Load() != 0 {
				t.Error("unexpected direct delivery")
			}
		case "redirect":
			if location != cdn || probes.Load() != 1 || reads.Load() != 0 {
				t.Error("expected signed CDN handoff after one probe")
			}
		case "proxy":
			if w.Body.String() != "test" || reads.Load() != 1 {
				t.Error("expected relayed bytes")
			}
		}
		t.Logf("allowed %s status=%d", mode, w.Code)
	}
	policy(0, false)
	playback("adult", 200)
}
