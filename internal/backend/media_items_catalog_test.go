package backend

// Ordinary GET /Items classification tests (design E.1). They use the same
// synthetic two-upstream fixture as the root-listing tests: one fake upstream per
// server, recording which queries really reached it.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// itemsCatalogNameSet returns the item names of a listing payload as a set.
func itemsCatalogNameSet(t *testing.T, payload map[string]any) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	items, _ := payload["Items"].([]any)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if name, _ := item["Name"].(string); name != "" {
			names[name] = true
		}
	}
	return names
}

func itemsCatalogTotal(t *testing.T, payload map[string]any) int {
	t.Helper()
	total, _ := numericInt(payload["TotalRecordCount"])
	return total
}

func itemsCatalogRoundID(t *testing.T, payload map[string]any) string {
	t.Helper()
	id, _ := payload["EioBrowseId"].(string)
	return id
}

// itemsCatalogListRequests counts the per-server catalog list requests that carry
// no ParentId (a whole-scope scan) and returns every ParentId value it saw.
func itemsCatalogListRequests(u *compatUpstream) (scoped int, parents []string) {
	for _, request := range u.itemRequests() {
		parent := firstQueryValue(request.query, "ParentId", "parentId", "parentid")
		if parent == "" {
			scoped++
			continue
		}
		parents = append(parents, parent)
	}
	return scoped, parents
}

func itemsCatalogRequireIncomplete(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("X-EIO-Results-Incomplete") != "true" {
		t.Fatalf("partial listing was not marked incomplete: body=%s", rr.Body.String())
	}
}

// TestItemsCatalogMergedBrowseWithoutParentID is the core acceptance case of
// E.1: an ordinary no-ParentId Recursive browse on two online upstreams answers
// 200 with the merged candidate set instead of the "ambiguous target" 400, and
// the root alias continues the same frozen round without re-scanning.
func TestItemsCatalogMergedBrowseWithoutParentID(t *testing.T) {
	a := newCompatUpstream("a", "user-a")
	a.rootItems = []map[string]any{
		compatMovie("a-1", "A One"),
		compatMovie("a-2", "A Two"),
	}
	b := newCompatUpstream("b", "user-b")
	b.rootItems = []map[string]any{compatMovie("b-1", "B One")}
	serverA, serverB := a.start(t), b.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		listing := "/Items?Recursive=true&IncludeItemTypes=Movie"

		rr := doJSONRequest(t, handler, http.MethodGet, listing+"&Limit=10&StartIndex=0", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("no-ParentId merged browse: status=%d body=%s", rr.Code, rr.Body.String())
		}
		payload := compatDecode(t, rr.Body.Bytes())
		names := itemsCatalogNameSet(t, payload)
		for _, want := range []string{"A One", "A Two", "B One"} {
			if !names[want] {
				t.Fatalf("merged browse names = %v, want %q from the second upstream too", names, want)
			}
		}
		if total := itemsCatalogTotal(t, payload); total != 3 {
			t.Fatalf("merged browse total = %d, want the merged 3", total)
		}
		if itemsCatalogRoundID(t, payload) == "" {
			t.Fatalf("merged browse published no frozen round: %s", rr.Body.String())
		}

		// The frozen round is shared with the explicit root alias: page 2 comes
		// from the same members and never rescans the upstreams.
		first := doJSONRequest(t, handler, http.MethodGet, listing+"&Limit=1&StartIndex=0", nil, token)
		if first.Code != http.StatusOK {
			t.Fatalf("first frozen page: status=%d body=%s", first.Code, first.Body.String())
		}
		firstPayload := compatDecode(t, first.Body.Bytes())
		if itemsCatalogRoundID(t, firstPayload) == "" {
			t.Fatalf("first page published no round: %s", first.Body.String())
		}
		scans := len(a.itemRequests()) + len(b.itemRequests())
		second := doJSONRequest(t, handler, http.MethodGet,
			"/Items?ParentId=root&Recursive=true&IncludeItemTypes=Movie&Limit=1&StartIndex=1", nil, token)
		if second.Code != http.StatusOK {
			t.Fatalf("root-alias continuation: status=%d body=%s", second.Code, second.Body.String())
		}
		secondPayload := compatDecode(t, second.Body.Bytes())
		if total := itemsCatalogTotal(t, secondPayload); total != 3 {
			t.Fatalf("continuation total = %d, want the frozen 3", total)
		}
		if n := len(itemsCatalogNameSet(t, secondPayload)); n != 1 {
			t.Fatalf("continuation page names = %v, want exactly one member", secondPayload["Items"])
		}
		if got := len(a.itemRequests()) + len(b.itemRequests()); got != scans {
			t.Fatalf("continuation page re-scanned the upstreams: %d -> %d", scans, got)
		}
		for _, u := range []*compatUpstream{a, b} {
			if scoped, _ := itemsCatalogListRequests(u); scoped == 0 {
				t.Fatalf("upstream %q was never asked for the root listing", u.serverName)
			}
		}
	})
}

// TestItemsCatalogRealContainerBrowsesPerInstance proves a real virtual ParentId
// is served as a container browse and every authorized copy is asked with its own
// original ParentId: the virtual container ID never reaches an upstream.
func TestItemsCatalogRealContainerBrowsesPerInstance(t *testing.T) {
	a := newCompatUpstream("a", "user-a")
	a.libraryItems["lib-a"] = []map[string]any{compatMovie("a-1", "A One"), compatMovie("a-2", "A Two")}
	b := newCompatUpstream("b", "user-b")
	b.libraryItems["lib-b"] = []map[string]any{compatMovie("b-1", "B One")}
	serverA, serverB := a.start(t), b.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		serverAID := app.Upstream.Clients()[0].ID
		serverBID := app.Upstream.Clients()[1].ID
		container := app.IDStore.GetOrCreateVirtualID("lib-a", serverAID)
		app.IDStore.AssociateAdditionalInstance(container, "lib-b", serverBID)

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Items?ParentId="+url.QueryEscape(container)+"&Limit=10&StartIndex=0", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("container browse: status=%d body=%s", rr.Code, rr.Body.String())
		}
		payload := compatDecode(t, rr.Body.Bytes())
		names := itemsCatalogNameSet(t, payload)
		for _, want := range []string{"A One", "A Two", "B One"} {
			if !names[want] {
				t.Fatalf("container browse names = %v, want %q", names, want)
			}
		}
		if total := itemsCatalogTotal(t, payload); total != 3 {
			t.Fatalf("container browse total = %d, want the merged 3", total)
		}

		for _, u := range []*compatUpstream{a, b} {
			_, parents := itemsCatalogListRequests(u)
			if len(parents) == 0 {
				t.Fatalf("upstream %q was never asked for the container", u.serverName)
			}
			for _, parent := range parents {
				if parent == container {
					t.Fatalf("the virtual container ID reached upstream %q as ParentId", u.serverName)
				}
			}
		}
		_, parentsA := itemsCatalogListRequests(a)
		_, parentsB := itemsCatalogListRequests(b)
		if !reflect.DeepEqual(parentsA, []string{"lib-a"}) {
			t.Fatalf("server A container ParentIds = %v, want its own physical lib-a", parentsA)
		}
		if !reflect.DeepEqual(parentsB, []string{"lib-b"}) {
			t.Fatalf("server B container ParentIds = %v, want its own physical lib-b", parentsB)
		}
	})
}

// TestItemsCatalogAnchorAndUnknownParentKeepProxyContract keeps the two classes
// the merged scanner must not take over: an anchor with no resolvable target
// keeps the historical ambiguity error, and a closed Ids set keeps its batch
// branch even when a ParentId rides along.
func TestItemsCatalogAnchorAndUnknownParentKeepProxyContract(t *testing.T) {
	a := newCompatUpstream("a", "user-a")
	a.rootItems = []map[string]any{compatMovie("a-1", "A One")}
	b := newCompatUpstream("b", "user-b")
	b.rootItems = []map[string]any{compatMovie("b-1", "B One")}
	serverA, serverB := a.start(t), b.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		serverAID := app.Upstream.Clients()[0].ID

		// An unknown physical ParentId has no knowable target on either server:
		// the historical ambiguity answer is preserved instead of an empty or
		// guessed catalog response.
		unknown := doJSONRequest(t, handler, http.MethodGet, "/Items?ParentId=not-a-virtual-id", nil, token)
		if unknown.Code != http.StatusBadRequest {
			t.Fatalf("unknown ParentId status = %d, want the preserved 400 ambiguity; body=%s", unknown.Code, unknown.Body.String())
		}
		anchored := doJSONRequest(t, handler, http.MethodGet, "/Items?PlaySessionId=not-a-virtual-id", nil, token)
		if anchored.Code != http.StatusBadRequest {
			t.Fatalf("unresolvable source anchor status = %d, want the preserved 400 ambiguity; body=%s", anchored.Code, anchored.Body.String())
		}

		item := app.IDStore.GetOrCreateVirtualID("a-1", serverAID)
		closed := doJSONRequest(t, handler, http.MethodGet,
			"/Items?Ids="+url.QueryEscape(item)+"&ParentId=root&Limit=10", nil, token)
		if closed.Code != http.StatusOK {
			t.Fatalf("Ids+root ParentId status = %d, want the batch branch; body=%s", closed.Code, closed.Body.String())
		}
		closedPayload := compatDecode(t, closed.Body.Bytes())
		if total := itemsCatalogTotal(t, closedPayload); total != 1 {
			t.Fatalf("Ids+root ParentId total = %d, want the closed 1", total)
		}

		// A batch query with a real container ParentId keeps the same closed-set
		// answer: the IDs are the candidate set, the ParentId is not a broadcast
		// scope.
		parent := app.IDStore.GetOrCreateVirtualID("lib-a", serverAID)
		closedContainer := doJSONRequest(t, handler, http.MethodGet,
			"/Items?Ids="+url.QueryEscape(item)+"&ParentId="+url.QueryEscape(parent)+"&Limit=10", nil, token)
		if closedContainer.Code != http.StatusOK {
			t.Fatalf("Ids+ParentId status = %d, want 200; body=%s", closedContainer.Code, closedContainer.Body.String())
		}
	})
}

// TestItemsCatalogHiddenLibraryScansVisibleOnly proves a hidden library is never
// scanned through the ordinary listing: the server with a hidden library is
// scanned per visible library (no unscoped recursive query, no hidden-library
// query), while the other server keeps its ordinary root scan.
func TestItemsCatalogHiddenLibraryScansVisibleOnly(t *testing.T) {
	a := newCompatUpstream("a", "user-hidden")
	a.views = []map[string]any{
		{"Id": "lib-open", "Name": "Open Library", "Type": "CollectionFolder"},
		{"Id": "lib-closed", "Name": "Closed Library", "Type": "CollectionFolder"},
	}
	a.libraryItems = map[string][]map[string]any{
		"lib-open":   {compatMovie("open-movie", "Open Movie")},
		"lib-closed": {compatMovie("closed-movie", "Closed Movie")},
	}
	a.rootItems = []map[string]any{
		compatMovie("open-movie", "Open Movie"),
		compatMovie("closed-movie", "Closed Movie"),
	}
	b := newCompatUpstream("b", "user-b")
	b.rootItems = []map[string]any{compatMovie("b-movie", "B Movie")}
	serverA, serverB := a.start(t), b.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		serverAID := app.Upstream.Clients()[0].ID
		if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverAID, []string{"lib-closed"}); err != nil {
			t.Fatalf("SetServerHidden: %v", err)
		}

		rr := doJSONRequest(t, handler, http.MethodGet, "/Items?Recursive=true&Limit=20&StartIndex=0", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("hidden-library browse: status=%d body=%s", rr.Code, rr.Body.String())
		}
		payload := compatDecode(t, rr.Body.Bytes())
		names := itemsCatalogNameSet(t, payload)
		if len(names) != 2 || !names["Open Movie"] || !names["B Movie"] {
			t.Fatalf("hidden-library browse names = %v, want the visible library's item and the other server's item", names)
		}
		scoped, parents := itemsCatalogListRequests(a)
		if scoped != 0 {
			t.Fatalf("%d unscoped recursive scans reached the hidden-library server", scoped)
		}
		if len(parents) == 0 {
			t.Fatal("the visible library was never scanned")
		}
		for _, parent := range parents {
			if parent != "lib-open" {
				t.Fatalf("upstream ParentId = %q, want only the visible lib-open", parent)
			}
		}
		if a.viewHits() == 0 {
			t.Fatal("the hidden-library scope did not read the visible library list")
		}
		// The server without hidden libraries keeps the ordinary root scan.
		bScoped, _ := itemsCatalogListRequests(b)
		if bScoped == 0 {
			t.Fatal("the server without hidden libraries lost its ordinary root scan")
		}
	})
}

// TestItemsCatalogPartialScanMarksIncomplete covers the two bounded-scan cases:
// an upstream that fails its list request, and a hidden-library scope that
// exhausts the shared catalog request budget. Both must answer a lower-bound
// listing with the incomplete marker, never an exact total.
func TestItemsCatalogPartialScanMarksIncomplete(t *testing.T) {
	t.Run("upstream failure", func(t *testing.T) {
		a := newCompatUpstream("a", "user-a")
		a.rootItems = []map[string]any{compatMovie("a-1", "A One")}
		b := newCompatUpstream("b", "user-b")
		b.rootItems = []map[string]any{compatMovie("b-1", "B One")}
		b.itemFail = true
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, "/Items?Recursive=true&Limit=10&StartIndex=0", nil, token)
			itemsCatalogRequireIncomplete(t, rr)
			payload := compatDecode(t, rr.Body.Bytes())
			if names := itemsCatalogNameSet(t, payload); len(names) != 1 || !names["A One"] {
				t.Fatalf("partial listing names = %v, want the readable server's item", names)
			}
			if payload["EioIncompleteResults"] != true {
				t.Fatalf("partial listing body did not carry the incomplete mark: %s", rr.Body.String())
			}
		})
	})

	t.Run("budget exhausted", func(t *testing.T) {
		upstream := newCompatUpstream("a", "user-budget")
		upstream.views = []map[string]any{
			{"Id": "lib-hidden", "Name": "Hidden", "Type": "CollectionFolder"},
		}
		upstream.libraryItems["lib-hidden"] = []map[string]any{compatMovie("hidden-movie", "Hidden Movie")}
		for i := 0; i < 101; i++ {
			libraryID := fmt.Sprintf("lib-%03d", i)
			upstream.views = append(upstream.views, map[string]any{
				"Id": libraryID, "Name": "Library " + libraryID, "Type": "CollectionFolder",
			})
			upstream.libraryItems[libraryID] = []map[string]any{
				compatMovie(fmt.Sprintf("movie-%03d", i), fmt.Sprintf("Movie %03d", i)),
			}
		}
		server := upstream.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverID := app.Upstream.Clients()[0].ID
			if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverID, []string{"lib-hidden"}); err != nil {
				t.Fatalf("SetServerHidden: %v", err)
			}
			rr := doJSONRequest(t, handler, http.MethodGet, "/Items?Recursive=true&Limit=20&StartIndex=0", nil, token)
			itemsCatalogRequireIncomplete(t, rr)
			payload := compatDecode(t, rr.Body.Bytes())
			total := itemsCatalogTotal(t, payload)
			if total <= 0 || total > 100 {
				t.Fatalf("budget-limited total = %d, want a positive lower bound at most the 100-request budget", total)
			}
			if requests := len(upstream.itemRequests()); requests > 100 {
				t.Fatalf("catalog scan issued %d item requests, want at most the shared 100-request budget", requests)
			}
		})
	})
}

// TestItemsCatalogSingleUpstreamResponseCompatible keeps the ordinary single
// upstream client compatible: the same query answers 200 through both the plain
// /Items endpoint and the user-scoped root listing, with the standard object
// shape (Items, TotalRecordCount, StartIndex).
func TestItemsCatalogSingleUpstreamResponseCompatible(t *testing.T) {
	upstream := newCompatUpstream("a", "user-single")
	upstream.rootItems = []map[string]any{
		compatMovie("m1", "First"),
		compatMovie("m2", "Second"),
	}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		const query = "?Recursive=true&IncludeItemTypes=Movie&Limit=10&StartIndex=0"
		plain := doJSONRequest(t, handler, http.MethodGet, "/Items"+query, nil, token)
		if plain.Code != http.StatusOK {
			t.Fatalf("plain /Items status = %d, want 200; body=%s", plain.Code, plain.Body.String())
		}
		scoped := doJSONRequest(t, handler, http.MethodGet, "/Users/"+app.Auth.ProxyUserID()+"/Items"+query, nil, token)
		if scoped.Code != http.StatusOK {
			t.Fatalf("user-scoped /Items status = %d, want 200; body=%s", scoped.Code, scoped.Body.String())
		}
		plainPayload := compatDecode(t, plain.Body.Bytes())
		scopedPayload := compatDecode(t, scoped.Body.Bytes())
		if _, ok := plainPayload["StartIndex"]; !ok {
			t.Fatalf("plain /Items payload has no StartIndex: %s", plain.Body.String())
		}
		plainNames := itemsCatalogNameSet(t, plainPayload)
		scopedNames := itemsCatalogNameSet(t, scopedPayload)
		var sortedPlain, sortedScoped []string
		for name := range plainNames {
			sortedPlain = append(sortedPlain, name)
		}
		for name := range scopedNames {
			sortedScoped = append(sortedScoped, name)
		}
		sort.Strings(sortedPlain)
		sort.Strings(sortedScoped)
		if strings.Join(sortedPlain, ",") != strings.Join(sortedScoped, ",") {
			t.Fatalf("plain /Items names %v differ from the user-scoped root %v", sortedPlain, sortedScoped)
		}
		if total := itemsCatalogTotal(t, plainPayload); total != 2 {
			t.Fatalf("plain /Items total = %d, want 2", total)
		}
	})
}

// TestItemsCatalogKnownAndUnknownFilters proves the locally-known user-state
// filter is answered from the local record (never forwarded to the shared
// account), while an unlocalizable filter keeps its pass-through contract and
// the operator hint.
func TestItemsCatalogKnownAndUnknownFilters(t *testing.T) {
	a := newCompatUpstream("a", "user-a")
	a.rootItems = []map[string]any{compatMovie("a-1", "A One")}
	b := newCompatUpstream("b", "user-b")
	b.rootItems = []map[string]any{compatMovie("b-1", "B One")}
	serverA, serverB := a.start(t), b.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		user, token := compatCreateUser(t, app, handler, adminToken, "lena", nil)
		serverAID := app.Upstream.Clients()[0].ID
		favorite := app.IDStore.GetOrCreateVirtualID("a-1", serverAID)
		if err := app.WatchStore.SetFavoriteAliases(user.ID, app.IDStore.AliasVirtualIDs(favorite), true); err != nil {
			t.Fatalf("SetFavoriteAliases: %v", err)
		}

		known := doJSONRequest(t, handler, http.MethodGet,
			"/Items?Recursive=true&Filters=IsFavorite&Limit=10&StartIndex=0", nil, token)
		if known.Code != http.StatusOK {
			t.Fatalf("known filter status = %d, body=%s", known.Code, known.Body.String())
		}
		knownPayload := compatDecode(t, known.Body.Bytes())
		if names := itemsCatalogNameSet(t, knownPayload); len(names) != 1 || !names["A One"] {
			t.Fatalf("known filter names = %v, want the locally-favorited item", names)
		}
		for _, upstream := range []*compatUpstream{a, b} {
			for _, request := range upstream.itemRequests() {
				if filters := firstQueryValue(request.query, "Filters"); strings.Contains(strings.ToLower(filters), "isfavorite") {
					t.Fatalf("a locally-answered filter was forwarded to the shared account: %v", request.query)
				}
			}
		}

		// An unknown filter cannot be computed per user: it stays upstream and the
		// response carries the operator hint instead of a silently different list.
		unknown := doJSONRequest(t, handler, http.MethodGet,
			"/Items?Recursive=true&Filters=Likes&Limit=10&StartIndex=0", nil, token)
		if unknown.Code != http.StatusOK {
			t.Fatalf("unknown filter status = %d, body=%s", unknown.Code, unknown.Body.String())
		}
		if notice := unknown.Header().Get(filterNoticeHeader); !strings.Contains(notice, "Likes") {
			t.Fatalf("unknown filter notice = %q, want the pass-through hint", notice)
		}
		forwarded := false
		for _, upstream := range []*compatUpstream{a, b} {
			for _, request := range upstream.itemRequests() {
				if strings.Contains(firstQueryValue(request.query, "Filters"), "Likes") {
					forwarded = true
				}
			}
		}
		if !forwarded {
			t.Fatal("the unknown filter was not passed through to the upstreams")
		}
	})
}
