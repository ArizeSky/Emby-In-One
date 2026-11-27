package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// compatItemsRequest records one upstream catalog list request so a test can
// prove the local root placeholder never travels upstream and that a hidden
// library is never scanned for the counts endpoint.
type compatItemsRequest struct {
	query url.Values
}

// compatUpstream is a synthetic Emby upstream for the root/counts compatibility
// endpoints. It serves login, public system info, the user's views, one item list
// per library, a whole-root item list, and the series-fact batch endpoint the
// series identity resolver uses.
type compatUpstream struct {
	serverName string
	userID     string

	mu            sync.Mutex
	views         []map[string]any
	rootLibraries []map[string]any
	rootItems     []map[string]any
	libraryItems  map[string][]map[string]any
	itemTotals    map[string]int
	itemFail      bool
	viewsFail     bool
	itemDelay     time.Duration
	requests      []compatItemsRequest
	viewsHits     int
}

func newCompatUpstream(serverName, userID string) *compatUpstream {
	return &compatUpstream{
		serverName:   serverName,
		userID:       userID,
		libraryItems: map[string][]map[string]any{},
		itemTotals:   map[string]int{},
	}
}

func (u *compatUpstream) itemRequests() []compatItemsRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]compatItemsRequest(nil), u.requests...)
}

func (u *compatUpstream) viewHits() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.viewsHits
}

// itemByID finds one fixture item by its original ID, for the series-fact batch
// lookup. It must be called without the upstream lock held.
func (u *compatUpstream) itemByID(id string) map[string]any {
	groups := make([][]map[string]any, 0, len(u.libraryItems)+2)
	groups = append(groups, u.rootItems, u.rootLibraries)
	for _, items := range u.libraryItems {
		groups = append(groups, items)
	}
	for _, items := range groups {
		for _, item := range items {
			if itemText(item, "Id") == id {
				return item
			}
		}
	}
	return nil
}

func (u *compatUpstream) handleItems(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	u.mu.Lock()
	u.requests = append(u.requests, compatItemsRequest{query: cloneValues(query)})
	itemFail, itemDelay := u.itemFail, u.itemDelay
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	recursive := strings.EqualFold(firstQueryValue(query, "Recursive", "recursive"), "true")
	var items []map[string]any
	total := 0
	switch {
	case firstQueryValue(query, "AnyProviderIdEquals", "anyProviderIdEquals") != "":
		// Series copy-discovery probe: the fixture proves no further copy.
		items = nil
		total = 0
	case firstQueryValue(query, "Ids", "ids") != "":
		// A closed ID batch (local user-state collector or metadata enrichment):
		// answer with the fixture items whose upstream ID was requested.
		wanted := map[string]bool{}
		for _, raw := range strings.Split(firstQueryValue(query, "Ids", "ids"), ",") {
			if id := strings.TrimSpace(raw); id != "" {
				wanted[id] = true
			}
		}
		seen := map[string]bool{}
		groups := make([][]map[string]any, 0, len(u.libraryItems)+2)
		groups = append(groups, u.rootItems, u.rootLibraries)
		for _, group := range u.libraryItems {
			groups = append(groups, group)
		}
		for _, group := range groups {
			for _, item := range group {
				id := itemText(item, "Id")
				if wanted[id] && !seen[id] {
					seen[id] = true
					items = append(items, item)
				}
			}
		}
		total = len(items)
	case parentID != "":
		items = append([]map[string]any(nil), u.libraryItems[parentID]...)
		total = len(items)
		if override, ok := u.itemTotals[parentID]; ok {
			total = override
		}
	case recursive:
		items = append([]map[string]any(nil), u.rootItems...)
		total = len(items)
		if override, ok := u.itemTotals["*"]; ok {
			total = override
		}
	default:
		items = append([]map[string]any(nil), u.rootLibraries...)
		total = len(items)
	}
	u.mu.Unlock()
	if itemDelay > 0 {
		time.Sleep(itemDelay)
	}
	if itemFail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Items":            toAnySlice(items),
		"TotalRecordCount": total,
		"StartIndex":       0,
	})
}

func (u *compatUpstream) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			writeJSON(w, http.StatusOK, map[string]any{
				"AccessToken": "tok-" + u.userID,
				"User":        map[string]any{"Id": u.userID, "Name": u.userID},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/System/Info/Public"):
			writeJSON(w, http.StatusOK, map[string]any{"Id": "srv-" + u.userID, "ServerName": u.serverName})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/"+u.userID+"/Views":
			u.mu.Lock()
			u.viewsHits++
			views := append([]map[string]any(nil), u.views...)
			fail := u.viewsFail
			u.mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(views), "TotalRecordCount": len(views)})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/"+u.userID+"/Items":
			u.handleItems(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/Items":
			// The series identity resolver reads parent Series DTOs by Id.
			ids := firstQueryValue(r.URL.Query(), "Ids")
			items := make([]map[string]any, 0)
			if ids != "" {
				for _, id := range strings.Split(ids, ",") {
					u.mu.Lock()
					item := u.itemByID(strings.TrimSpace(id))
					u.mu.Unlock()
					if item != nil {
						items = append(items, item)
					}
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(items), "TotalRecordCount": len(items)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// compatAppConfig builds the minimal configuration for the compatibility tests
// with an explicit server name/id and catalog global timeout.
func compatAppConfig(serverName string, globalTimeoutMS int, upstreamURLs ...string) string {
	var b strings.Builder
	b.WriteString("server:\n  port: 8096\n")
	b.WriteString("  name: " + strconv.Quote(serverName) + "\n")
	b.WriteString("  id: \"server-1\"\n\n")
	b.WriteString("admin:\n  username: \"admin\"\n  password: \"secret\"\n\n")
	b.WriteString("playback:\n  mode: \"proxy\"\n\n")
	b.WriteString("timeouts:\n  api: 30000\n")
	b.WriteString("  global: " + strconv.Itoa(globalTimeoutMS) + "\n")
	b.WriteString("  login: 10000\n  healthCheck: 10000\n  healthInterval: 60000\n\n")
	b.WriteString("proxies: []\nupstream:\n")
	for index, upstreamURL := range upstreamURLs {
		fmt.Fprintf(&b, "  - name: %q\n    url: %q\n    username: \"u%d\"\n    password: \"p%d\"\n",
			"S"+strconv.Itoa(index), upstreamURL, index+1, index+1)
	}
	return b.String()
}

func compatCreateUser(t *testing.T, app *App, handler http.Handler, adminToken, username string, allowedServers []string) (*User, string) {
	t.Helper()
	body := map[string]any{"username": username, "password": username + "12345"}
	if allowedServers != nil {
		body["allowedServers"] = allowedServers
	}
	rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users", body, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create user %s: status=%d body=%s", username, rr.Code, rr.Body.String())
	}
	var user *User
	for _, candidate := range app.UserStore.List() {
		if candidate.Username == username {
			user = candidate
			break
		}
	}
	if user == nil {
		t.Fatalf("created user %s not found in the user store", username)
	}
	token := loginTokenAs(t, handler, username, username+"12345")
	return user, token
}

func compatDecode(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode payload: %v body=%s", err, body)
	}
	return payload
}

func compatRequireCount(t *testing.T, payload map[string]any, field string, want int) {
	t.Helper()
	got, ok := numericInt(payload[field])
	if !ok {
		t.Fatalf("count field %q missing or not numeric: %#v", field, payload)
	}
	if got != want {
		t.Fatalf("count field %q = %d, want %d (payload %#v)", field, got, want, payload)
	}
}

func compatNoIncompleteMark(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if header := rr.Header().Get("X-EIO-Results-Incomplete"); header != "" {
		t.Fatalf("complete counts carried the incomplete header %q: %s", header, rr.Body.String())
	}
	if payload := compatDecode(t, rr.Body.Bytes()); payload["EioIncompleteResults"] == true {
		t.Fatalf("complete counts carried the incomplete body mark: %s", rr.Body.String())
	}
}

func compatMovie(id, name string) map[string]any {
	return map[string]any{"Id": id, "Name": name, "Type": "Movie", "ProductionYear": float64(2020)}
}

func compatNames(payload map[string]any) []string {
	items, _ := payload["Items"].([]any)
	names := make([]string, 0, len(items))
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if name, _ := item["Name"].(string); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// TestCatalogCompatRootDTO proves every root spelling answers with the same
// minimal local BaseItemDto and that the literal routes win over the {itemId}
// wildcards.
func TestCatalogCompatRootDTO(t *testing.T) {
	upstream := newCompatUpstream("si", "user-root")
	upstream.rootLibraries = []map[string]any{
		{"Id": "lib-movies", "Name": "Movies", "Type": "CollectionFolder"},
		{"Id": "lib-shows", "Name": "Shows", "Type": "CollectionFolder"},
	}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		userID := app.Auth.ProxyUserID()
		paths := []string{
			"/Items/root",
			"/Users/" + userID + "/Items/root",
			"/Users/" + userID + "/Items/Root",
		}
		var first map[string]any
		for _, path := range paths {
			rr := doJSONRequest(t, handler, http.MethodGet, path, nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", path, rr.Code, rr.Body.String())
			}
			payload := compatDecode(t, rr.Body.Bytes())
			if payload["Id"] != "root" {
				t.Fatalf("%s: root Id = %v, want root; body=%s", path, payload["Id"], rr.Body.String())
			}
			if payload["ServerId"] != "server-1" {
				t.Fatalf("%s: ServerId = %v, want the local server id", path, payload["ServerId"])
			}
			if payload["Name"] != "Compat Server" {
				t.Fatalf("%s: Name = %v, want the configured server name", path, payload["Name"])
			}
			if payload["Type"] != "Folder" {
				t.Fatalf("%s: Type = %v, want Folder", path, payload["Type"])
			}
			if payload["IsFolder"] != true {
				t.Fatalf("%s: IsFolder = %v, want true", path, payload["IsFolder"])
			}
			if first == nil {
				first = payload
			} else if !reflect.DeepEqual(first, payload) {
				t.Fatalf("%s: root DTO differs from the other spellings:\n%#v\n%#v", path, first, payload)
			}
		}
		if rr := doJSONRequest(t, handler, http.MethodGet, "/Items/root", nil, ""); rr.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated root status = %d, want 401", rr.Code)
		}
	})
}

// TestCatalogCompatRootParentIdBrowse proves a root ParentId is served by the
// ordinary merged root listing (names preserved), never forwarded upstream, and
// shares its frozen browse round and raw scan key with the user-scoped endpoint.
func TestCatalogCompatRootParentIdBrowse(t *testing.T) {
	upstream := newCompatUpstream("si", "user-root-browse")
	upstream.rootLibraries = []map[string]any{
		{"Id": "lib-movies", "Name": "Movies", "Type": "CollectionFolder"},
		{"Id": "lib-shows", "Name": "Shows", "Type": "CollectionFolder"},
	}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		userID := app.Auth.ProxyUserID()
		userItems := "/Users/" + userID + "/Items"

		rr := doJSONRequest(t, handler, http.MethodGet, "/Items?ParentId=root", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("root ParentId browse: status=%d body=%s", rr.Code, rr.Body.String())
		}
		names := compatNames(compatDecode(t, rr.Body.Bytes()))
		if !reflect.DeepEqual(names, []string{"Movies", "Shows"}) {
			t.Fatalf("root ParentId browse names = %v, want the upstream library names", names)
		}
		scoped := doJSONRequest(t, handler, http.MethodGet, userItems+"?ParentId=root", nil, token)
		if scoped.Code != http.StatusOK {
			t.Fatalf("user-scoped root browse: status=%d body=%s", scoped.Code, scoped.Body.String())
		}
		if got := compatNames(compatDecode(t, scoped.Body.Bytes())); !reflect.DeepEqual(got, names) {
			t.Fatalf("user-scoped root names = %v, want %v", got, names)
		}
		for _, request := range upstream.itemRequests() {
			if parent := firstQueryValue(request.query, "ParentId", "parentId", "parentid"); parent != "" {
				t.Fatalf("the local root placeholder reached an upstream as ParentId=%q", parent)
			}
		}

		// The two entry points must share one frozen browse round: a first page
		// published through /Items is continued through the user-scoped route.
		first := doJSONRequest(t, handler, http.MethodGet, "/Items?ParentId=root&Limit=1&StartIndex=0", nil, token)
		if first.Code != http.StatusOK {
			t.Fatalf("root page: status=%d body=%s", first.Code, first.Body.String())
		}
		firstPayload := compatDecode(t, first.Body.Bytes())
		if roundID, _ := firstPayload["EioBrowseId"].(string); roundID == "" {
			t.Fatalf("root page carried no frozen browse round: %s", first.Body.String())
		}
		if got := compatNames(firstPayload); !reflect.DeepEqual(got, []string{"Movies"}) {
			t.Fatalf("root first page names = %v", got)
		}
		scans := len(upstream.itemRequests())
		second := doJSONRequest(t, handler, http.MethodGet, userItems+"?Limit=1&StartIndex=1", nil, token)
		if second.Code != http.StatusOK {
			t.Fatalf("root continuation: status=%d body=%s", second.Code, second.Body.String())
		}
		secondPayload := compatDecode(t, second.Body.Bytes())
		if got := compatNames(secondPayload); !reflect.DeepEqual(got, []string{"Shows"}) {
			t.Fatalf("root continuation names = %v, want the frozen second library", got)
		}
		if total, _ := numericInt(secondPayload["TotalRecordCount"]); total != 2 {
			t.Fatalf("root continuation total = %v, want the frozen 2", secondPayload["TotalRecordCount"])
		}
		if got := len(upstream.itemRequests()); got != scans {
			t.Fatalf("root continuation re-scanned the upstream: %d -> %d", scans, got)
		}
	})
}

// TestCatalogCompatCountsAcrossUpstreams proves the counts are computed from the
// deduplicated complete candidate set: the same movie on two upstreams counts
// once.
func TestCatalogCompatCountsAcrossUpstreams(t *testing.T) {
	a := newCompatUpstream("a", "user-a")
	a.rootItems = []map[string]any{
		compatMovie("a-shared", "Shared"),
		compatMovie("a-only", "Only A"),
	}
	b := newCompatUpstream("b", "user-b")
	b.rootItems = []map[string]any{
		compatMovie("b-shared", "Shared"),
		compatMovie("b-only", "Only B"),
	}
	serverA, serverB := a.start(t), b.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("counts: status=%d body=%s", rr.Code, rr.Body.String())
		}
		compatNoIncompleteMark(t, rr)
		payload := compatDecode(t, rr.Body.Bytes())
		compatRequireCount(t, payload, "ItemCount", 3)
		compatRequireCount(t, payload, "MovieCount", 3)
		compatRequireCount(t, payload, "SeriesCount", 0)
		if _, present := payload["ArtistCount"]; present {
			t.Fatalf("an unscoped category must be omitted, not reported as zero: %#v", payload)
		}
	})
}

// TestCatalogCompatCountsTypeMapping checks the explicit type mapping on a
// complete single-upstream candidate set, including types that only contribute
// to ItemCount.
func TestCatalogCompatCountsTypeMapping(t *testing.T) {
	upstream := newCompatUpstream("a", "user-types")
	upstream.rootItems = []map[string]any{
		compatMovie("m1", "Movie"),
		{"Id": "s1", "Name": "Show", "Type": "Series"},
		{"Id": "e1", "Name": "S01E01", "Type": "Episode", "SeriesId": "s1", "ParentIndexNumber": float64(1), "IndexNumber": float64(1)},
		{"Id": "box1", "Name": "Collection", "Type": "BoxSet"},
		{"Id": "audio1", "Name": "Track", "Type": "Audio"},
		{"Id": "album1", "Name": "Album", "Type": "MusicAlbum"},
		{"Id": "video1", "Name": "Home video", "Type": "Video"},
		{"Id": "lib-card", "Name": "Movies", "Type": "CollectionFolder"},
	}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("counts: status=%d body=%s", rr.Code, rr.Body.String())
		}
		compatNoIncompleteMark(t, rr)
		payload := compatDecode(t, rr.Body.Bytes())
		compatRequireCount(t, payload, "ItemCount", 7)
		compatRequireCount(t, payload, "MovieCount", 1)
		compatRequireCount(t, payload, "SeriesCount", 1)
		compatRequireCount(t, payload, "EpisodeCount", 1)
		compatRequireCount(t, payload, "BoxSetCount", 1)
		compatRequireCount(t, payload, "SongCount", 1)
		compatRequireCount(t, payload, "AlbumCount", 1)
		compatRequireCount(t, payload, "MusicVideoCount", 0)
		compatRequireCount(t, payload, "TrailerCount", 0)
		compatRequireCount(t, payload, "BookCount", 0)
	})
}

// TestCatalogCompatCountsEpisodeIdentityAcrossUpstreams proves the counts reuse
// the series identity judgement: the same episode on two upstreams counts once
// when the parent series share a strong provider id and the coordinates match.
func TestCatalogCompatCountsEpisodeIdentityAcrossUpstreams(t *testing.T) {
	a := newCompatUpstream("a", "user-a")
	a.rootItems = []map[string]any{
		{"Id": "series-a", "Name": "Show", "Type": "Series", "ProviderIds": map[string]any{"Tvdb": "100"}},
		{"Id": "episode-a", "Name": "S01E01", "Type": "Episode", "SeriesId": "series-a", "ParentIndexNumber": float64(1), "IndexNumber": float64(1)},
	}
	b := newCompatUpstream("b", "user-b")
	b.rootItems = []map[string]any{
		{"Id": "series-b", "Name": "Show", "Type": "Series", "ProviderIds": map[string]any{"Tvdb": "100"}},
		{"Id": "episode-b", "Name": "S01E01", "Type": "Episode", "SeriesId": "series-b", "ParentIndexNumber": float64(1), "IndexNumber": float64(1)},
	}
	serverA, serverB := a.start(t), b.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("counts: status=%d body=%s", rr.Code, rr.Body.String())
		}
		payload := compatDecode(t, rr.Body.Bytes())
		compatRequireCount(t, payload, "ItemCount", 2)
		compatRequireCount(t, payload, "SeriesCount", 1)
		compatRequireCount(t, payload, "EpisodeCount", 1)
	})
}

// TestCatalogCompatCountsHiddenLibraryExcludesMedia is the acceptance case for
// hidden libraries: the media rows of a hidden library must be absent from the
// count, not just the hidden library card.
func TestCatalogCompatCountsHiddenLibraryExcludesMedia(t *testing.T) {
	upstream := newCompatUpstream("a", "user-hidden")
	upstream.views = []map[string]any{
		{"Id": "lib-open", "Name": "Open Library", "Type": "CollectionFolder", "CollectionType": "movies"},
		{"Id": "lib-closed", "Name": "Closed Library", "Type": "CollectionFolder", "CollectionType": "movies"},
	}
	upstream.libraryItems = map[string][]map[string]any{
		"lib-open":   {compatMovie("open-movie", "Open Movie")},
		"lib-closed": {compatMovie("closed-movie", "Closed Movie")},
	}
	// A recursive whole-root query (the historic scan path) returns both media
	// rows, so a count that only filtered the library card would report 2.
	upstream.rootItems = []map[string]any{
		compatMovie("open-movie", "Open Movie"),
		compatMovie("closed-movie", "Closed Movie"),
	}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		baseline := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, adminToken)
		if baseline.Code != http.StatusOK {
			t.Fatalf("baseline counts: status=%d body=%s", baseline.Code, baseline.Body.String())
		}
		compatRequireCount(t, compatDecode(t, baseline.Body.Bytes()), "MovieCount", 2)

		serverID := app.Upstream.Clients()[0].ID
		if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverID, []string{"lib-closed"}); err != nil {
			t.Fatalf("SetServerHidden: %v", err)
		}
		before := len(upstream.itemRequests())
		rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("hidden counts: status=%d body=%s", rr.Code, rr.Body.String())
		}
		compatNoIncompleteMark(t, rr)
		payload := compatDecode(t, rr.Body.Bytes())
		compatRequireCount(t, payload, "ItemCount", 1)
		compatRequireCount(t, payload, "MovieCount", 1)

		requests := upstream.itemRequests()[before:]
		if len(requests) == 0 {
			t.Fatal("the hidden-library scope was not scanned at all")
		}
		for _, request := range requests {
			parent := firstQueryValue(request.query, "ParentId", "parentId", "parentid")
			if parent == "lib-closed" {
				t.Fatal("a hidden library was scanned for the counts")
			}
			if parent == "" {
				t.Fatal("the hidden-library path fell back to the unscoped root scan")
			}
		}
		if upstream.viewHits() == 0 {
			t.Fatal("the hidden-library scope did not read the visible library list")
		}
	})
}

// TestCatalogCompatCountsHiddenLibraryMixedUpstreams covers the mixed scope: only
// the server with hidden libraries is scanned per visible library, the other
// server keeps the ordinary recursive root scan.
func TestCatalogCompatCountsHiddenLibraryMixedUpstreams(t *testing.T) {
	a := newCompatUpstream("a", "user-a")
	a.views = []map[string]any{
		{"Id": "lib-a-open", "Name": "A Open", "Type": "CollectionFolder"},
		{"Id": "lib-a-closed", "Name": "A Closed", "Type": "CollectionFolder"},
	}
	a.libraryItems = map[string][]map[string]any{
		"lib-a-open":   {compatMovie("a-open", "A Open Movie")},
		"lib-a-closed": {compatMovie("a-closed", "A Closed Movie")},
	}
	b := newCompatUpstream("b", "user-b")
	b.rootItems = []map[string]any{compatMovie("b-movie", "B Movie")}
	serverA, serverB := a.start(t), b.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		serverAID := app.Upstream.Clients()[0].ID
		if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverAID, []string{"lib-a-closed"}); err != nil {
			t.Fatalf("SetServerHidden: %v", err)
		}
		rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("mixed hidden counts: status=%d body=%s", rr.Code, rr.Body.String())
		}
		payload := compatDecode(t, rr.Body.Bytes())
		compatRequireCount(t, payload, "ItemCount", 2)
		compatRequireCount(t, payload, "MovieCount", 2)

		aSawScoped, bSawScoped := false, false
		for _, request := range a.itemRequests() {
			parent := firstQueryValue(request.query, "ParentId", "parentId", "parentid")
			if parent == "lib-a-closed" {
				t.Fatal("the hidden library was scanned")
			}
			if parent == "lib-a-open" {
				aSawScoped = true
			}
		}
		for _, request := range b.itemRequests() {
			if parent := firstQueryValue(request.query, "ParentId", "parentId", "parentid"); parent == "" {
				bSawScoped = true
			}
		}
		if !aSawScoped || !bSawScoped {
			t.Fatalf("mixed scope did not scan both servers as expected: a=%v b=%v", aSawScoped, bSawScoped)
		}
	})
}

// TestCatalogCompatCountsParental proves a restricted user's counts only include
// the items they may see and that the complete set is still exact.
func TestCatalogCompatCountsParental(t *testing.T) {
	upstream := newCompatUpstream("a", "user-parental")
	upstream.rootItems = []map[string]any{
		{"Id": "allowed", "Name": "Allowed", "Type": "Movie", "OfficialRating": "PG"},
		{"Id": "denied", "Name": "Denied", "Type": "Movie", "OfficialRating": "R"},
	}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		_, token := review23User(t, app) // creates the restricted "child" user (ceiling 7)
		rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("restricted counts: status=%d body=%s", rr.Code, rr.Body.String())
		}
		compatNoIncompleteMark(t, rr)
		payload := compatDecode(t, rr.Body.Bytes())
		compatRequireCount(t, payload, "ItemCount", 1)
		compatRequireCount(t, payload, "MovieCount", 1)
	})
}

// TestCatalogCompatCountsUserScope proves a regular user only counts the
// upstreams they were granted, for both the root listing and the counts.
func TestCatalogCompatCountsUserScope(t *testing.T) {
	a := newCompatUpstream("a", "user-a")
	a.rootLibraries = []map[string]any{{"Id": "lib-a", "Name": "Library A", "Type": "CollectionFolder"}}
	a.rootItems = []map[string]any{compatMovie("a-movie", "A Movie")}
	b := newCompatUpstream("b", "user-b")
	b.rootLibraries = []map[string]any{{"Id": "lib-b", "Name": "Library B", "Type": "CollectionFolder"}}
	b.rootItems = []map[string]any{compatMovie("b-movie", "B Movie")}
	serverA, serverB := a.start(t), b.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		serverAID := app.Upstream.Clients()[0].ID
		user, token := compatCreateUser(t, app, handler, adminToken, "bob", []string{serverAID})

		root := doJSONRequest(t, handler, http.MethodGet, "/Users/"+user.ID+"/Items/Root", nil, token)
		if root.Code != http.StatusOK {
			t.Fatalf("user root: status=%d body=%s", root.Code, root.Body.String())
		}
		counts := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, token)
		if counts.Code != http.StatusOK {
			t.Fatalf("user counts: status=%d body=%s", counts.Code, counts.Body.String())
		}
		compatNoIncompleteMark(t, counts)
		payload := compatDecode(t, counts.Body.Bytes())
		compatRequireCount(t, payload, "ItemCount", 1)
		compatRequireCount(t, payload, "MovieCount", 1)

		browse := doJSONRequest(t, handler, http.MethodGet, "/Users/"+user.ID+"/Items?ParentId=root", nil, token)
		if browse.Code != http.StatusOK {
			t.Fatalf("user root browse: status=%d body=%s", browse.Code, browse.Body.String())
		}
		if names := compatNames(compatDecode(t, browse.Body.Bytes())); !reflect.DeepEqual(names, []string{"Library A"}) {
			t.Fatalf("user root browse names = %v, want only the granted server's library", names)
		}

		// The administrator still sees both servers.
		adminCounts := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, adminToken)
		if adminCounts.Code != http.StatusOK {
			t.Fatalf("admin counts: status=%d body=%s", adminCounts.Code, adminCounts.Body.String())
		}
		compatRequireCount(t, compatDecode(t, adminCounts.Body.Bytes()), "ItemCount", 2)
	})
}

// TestCatalogCompatCountsFavorite covers the explicit IsFavorite parsing: a
// regular user's filter is answered from the local favorite records and its
// complement from the complete set; the unsupported administrator complement is
// an explicit error, never an empty success.
func TestCatalogCompatCountsFavorite(t *testing.T) {
	upstream := newCompatUpstream("a", "user-favorite")
	upstream.rootItems = []map[string]any{
		compatMovie("fav", "Favorite"),
		compatMovie("other", "Other"),
	}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		user, token := compatCreateUser(t, app, handler, adminToken, "carol", nil)
		serverID := app.Upstream.Clients()[0].ID
		favoriteID := app.IDStore.GetOrCreateVirtualID("fav", serverID)
		if err := app.WatchStore.SetFavorite(user.ID, favoriteID, true); err != nil {
			t.Fatalf("SetFavorite: %v", err)
		}

		all := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, token)
		compatRequireCount(t, compatDecode(t, all.Body.Bytes()), "ItemCount", 2)
		only := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts?IsFavorite=true", nil, token)
		if only.Code != http.StatusOK {
			t.Fatalf("favorite counts: status=%d body=%s", only.Code, only.Body.String())
		}
		compatRequireCount(t, compatDecode(t, only.Body.Bytes()), "ItemCount", 1)
		complement := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts?IsFavorite=false", nil, token)
		if complement.Code != http.StatusOK {
			t.Fatalf("favorite complement counts: status=%d body=%s", complement.Code, complement.Body.String())
		}
		compatRequireCount(t, compatDecode(t, complement.Body.Bytes()), "ItemCount", 1)

		// The administrator reads the shared upstream account, so IsFavorite=true
		// keeps the existing upstream filter semantics.
		beforeAdmin := len(upstream.itemRequests())
		if rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts?IsFavorite=true", nil, adminToken); rr.Code != http.StatusOK {
			t.Fatalf("admin favorite counts: status=%d body=%s", rr.Code, rr.Body.String())
		}
		forwarded := false
		for _, request := range upstream.itemRequests()[beforeAdmin:] {
			if filters := firstQueryValue(request.query, "Filters"); strings.Contains(filters, "IsFavorite") {
				forwarded = true
			}
		}
		if !forwarded {
			t.Fatal("admin IsFavorite=true was not forwarded to the upstream")
		}
		if rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts?IsFavorite=false", nil, adminToken); rr.Code != http.StatusNotImplemented {
			t.Fatalf("admin favorite complement status = %d, want 501; body=%s", rr.Code, rr.Body.String())
		}
		if rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts?IsFavorite=maybe", nil, token); rr.Code != http.StatusBadRequest {
			t.Fatalf("invalid IsFavorite status = %d, want 400", rr.Code)
		}
		// A request for another account's UserId is refused, not answered with the
		// caller's own scope.
		if rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts?UserId="+user.ID, nil, adminToken); rr.Code != http.StatusForbidden {
			t.Fatalf("foreign UserId status = %d, want 403; body=%s", rr.Code, rr.Body.String())
		}
	})
}

// TestCatalogCompatCountsIncomplete proves an unconfirmable count is reported as
// a retryable 503 with the incomplete marker instead of an inexact 200.
func TestCatalogCompatCountsIncomplete(t *testing.T) {
	t.Run("partial page", func(t *testing.T) {
		upstream := newCompatUpstream("a", "user-partial")
		upstream.rootItems = []map[string]any{compatMovie("m1", "One"), compatMovie("m2", "Two")}
		upstream.itemTotals["*"] = 10 // the upstream still owes rows
		server := upstream.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, token)
			compatRequireIncomplete(t, rr, "candidate-set-partial")
		})
	})

	t.Run("upstream timeout", func(t *testing.T) {
		upstream := newCompatUpstream("a", "user-timeout")
		upstream.rootItems = []map[string]any{compatMovie("m1", "One")}
		upstream.itemDelay = 1500 * time.Millisecond
		server := upstream.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 250, server.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, token)
			compatRequireIncomplete(t, rr, "candidate-set-partial")
		})
	})

	t.Run("in-scope upstream offline", func(t *testing.T) {
		a := newCompatUpstream("a", "user-a")
		a.rootItems = []map[string]any{compatMovie("a-movie", "A")}
		b := newCompatUpstream("b", "user-b")
		b.rootItems = []map[string]any{compatMovie("b-movie", "B")}
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			app.Upstream.ClientByID(app.Upstream.Clients()[1].ID).setOffline("test offline")
			rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, token)
			compatRequireIncomplete(t, rr, "upstream-offline")
		})
	})

	t.Run("hidden library scope unreadable", func(t *testing.T) {
		upstream := newCompatUpstream("a", "user-hidden-fail")
		upstream.views = []map[string]any{{"Id": "lib-open", "Name": "Open", "Type": "CollectionFolder"}}
		upstream.libraryItems["lib-open"] = []map[string]any{compatMovie("m1", "One")}
		upstream.viewsFail = true
		server := upstream.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverID := app.Upstream.Clients()[0].ID
			if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverID, []string{"lib-closed"}); err != nil {
				t.Fatalf("SetServerHidden: %v", err)
			}
			rr := doJSONRequest(t, handler, http.MethodGet, "/Items/Counts", nil, token)
			compatRequireIncomplete(t, rr, "candidate-set-partial")
		})
	})
}

func compatRequireIncomplete(t *testing.T, rr *httptest.ResponseRecorder, reason string) {
	t.Helper()
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("incomplete counts status = %d, want 503; body=%s", rr.Code, rr.Body.String())
	}
	if header := rr.Header().Get("X-EIO-Results-Incomplete"); header != "true" {
		t.Fatalf("incomplete counts header = %q, want true", header)
	}
	payload := compatDecode(t, rr.Body.Bytes())
	if payload["kind"] != "catalog-counts-incomplete" {
		t.Fatalf("incomplete counts kind = %v", payload["kind"])
	}
	if payload["retryable"] != true {
		t.Fatalf("incomplete counts must be retryable: %#v", payload)
	}
	if payload["EioIncompleteResults"] != true {
		t.Fatalf("incomplete counts body must carry the incomplete mark: %#v", payload)
	}
	if got, _ := payload["reason"].(string); got != reason {
		t.Fatalf("incomplete counts reason = %q, want %q", got, reason)
	}
}
