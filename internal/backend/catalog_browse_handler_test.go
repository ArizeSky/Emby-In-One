package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// browseUpstream is a synthetic Emby upstream for the frozen browse round. It
// serves one catalog list and records every request, so a test can prove that a
// continuation page never re-scanned the upstream and that our own round id
// never travelled upstream.
type browseUpstream struct {
	userID string

	mu      sync.Mutex
	paths   []string
	queries []url.Values
	list    []map[string]any
	scan    int
}

func newBrowseUpstream(userID string) *browseUpstream {
	return &browseUpstream{userID: userID}
}

func (u *browseUpstream) setList(items []map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.list = items
}

func (u *browseUpstream) start(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.paths = append(u.paths, r.URL.Path)
		u.queries = append(u.queries, cloneValues(r.URL.Query()))
		u.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			writeJSON(w, http.StatusOK, map[string]any{
				"AccessToken": "tok-" + u.userID,
				"User":        map[string]any{"Id": u.userID, "Name": u.userID},
			})
		case strings.HasSuffix(r.URL.Path, "/System/Info/Public"):
			writeJSON(w, http.StatusOK, map[string]any{"Id": "srv-" + u.userID, "ServerName": u.userID})
		case strings.HasSuffix(r.URL.Path, "/Users/"+u.userID+"/Items"):
			u.mu.Lock()
			list := append([]map[string]any(nil), u.list...)
			u.scan++
			u.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{
				"Items":            toAnySlice(list),
				"TotalRecordCount": len(list),
				"StartIndex":       0,
			})
		case r.URL.Path == "/Items":
			writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// listScans counts how many catalog list requests reached the upstream.
func (u *browseUpstream) listScans() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.scan
}

// browseIDParamSeen reports whether any upstream request carried our own round
// id. It must always be false: the parameter is local paging state.
func (u *browseUpstream) browseIDParamSeen() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, query := range u.queries {
		for key := range query {
			if strings.EqualFold(key, catalogBrowseParam) {
				return true
			}
		}
	}
	return false
}

func browseItemsPayload(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal listing payload: %v", err)
	}
	return payload
}

func browseItemNames(payload map[string]any) []string {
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

func browseMovie(id, name string) map[string]any {
	return map[string]any{"Id": id, "Name": name, "Type": "Movie", "MediaType": "Video"}
}

// TestCatalogBrowseRoundFreezesMembersAcrossPages is the acceptance case of C-5:
// after the first page the upstream finds another candidate, but the reader's
// continuation page still comes from the frozen round, and the round id never
// reaches an upstream.
func TestCatalogBrowseRoundFreezesMembersAcrossPages(t *testing.T) {
	upstream := newBrowseUpstream("user-a")
	upstream.setList([]map[string]any{browseMovie("m1", "Alpha"), browseMovie("m2", "Beta")})
	server := upstream.start(t)

	withTempAppConfig(t, singleUpstreamConfig(server.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		userItems := "/Users/" + app.Auth.ProxyUserID() + "/Items"

		first := doJSONRequest(t, handler, http.MethodGet, userItems+"?Limit=2&StartIndex=0", nil, token)
		if first.Code != http.StatusOK {
			t.Fatalf("first page status = %d, body=%s", first.Code, first.Body.String())
		}
		firstPayload := browseItemsPayload(t, first.Body.Bytes())
		roundID, _ := firstPayload["EioBrowseId"].(string)
		if roundID == "" {
			t.Fatalf("first page carried no browse round: %s", first.Body.String())
		}
		if header := first.Header().Get(catalogBrowseHeaderID); header != roundID {
			t.Fatalf("round header = %q, body id = %q", header, roundID)
		}
		if got := browseItemNames(firstPayload); len(got) != 2 {
			t.Fatalf("first page names = %v", got)
		}
		scansAfterFirst := upstream.listScans()

		// New content appears on the server between the two pages.
		upstream.setList([]map[string]any{
			browseMovie("m1", "Alpha"), browseMovie("m2", "Beta"), browseMovie("m3", "Gamma"),
		})

		// The frozen round has two members, so the next page is empty — not the
		// newly found third item.
		second := doJSONRequest(t, handler, http.MethodGet,
			userItems+"?Limit=2&StartIndex=2&EioBrowseId="+url.QueryEscape(roundID), nil, token)
		if second.Code != http.StatusOK {
			t.Fatalf("continuation status = %d, body=%s", second.Code, second.Body.String())
		}
		secondPayload := browseItemsPayload(t, second.Body.Bytes())
		if names := browseItemNames(secondPayload); len(names) != 0 {
			t.Fatalf("continuation page invented members: %v", names)
		}
		if total, _ := numericInt(secondPayload["TotalRecordCount"]); total != 2 {
			t.Fatalf("continuation total = %v, want the frozen 2", secondPayload["TotalRecordCount"])
		}
		if upstream.listScans() != scansAfterFirst {
			t.Fatalf("a continuation page re-scanned the upstream: %d -> %d", scansAfterFirst, upstream.listScans())
		}

		// Re-reading the first page of the same round is allowed and stable.
		again := doJSONRequest(t, handler, http.MethodGet,
			userItems+"?Limit=2&StartIndex=0&EioBrowseId="+url.QueryEscape(roundID), nil, token)
		if again.Code != http.StatusOK {
			t.Fatalf("re-read status = %d, body=%s", again.Code, again.Body.String())
		}
		if names := browseItemNames(browseItemsPayload(t, again.Body.Bytes())); len(names) != 2 {
			t.Fatalf("re-read page names = %v", names)
		}

		// An explicit refresh (no id, offset 0) starts a new round. The raw catalog
		// prefix may legitimately be reused while it is fresh (design 4.6), so the
		// same query can still answer with the two members it already scanned;
		// what must change is the round identity, not the membership.
		refresh := doJSONRequest(t, handler, http.MethodGet, userItems+"?Limit=2&StartIndex=0", nil, token)
		refreshPayload := browseItemsPayload(t, refresh.Body.Bytes())
		refreshedID, _ := refreshPayload["EioBrowseId"].(string)
		if refreshedID == "" || refreshedID == roundID {
			t.Fatalf("refresh round = %q, previous = %q", refreshedID, roundID)
		}
		// A different query keeps its own round, and its own scan does see the new
		// member: identity is per query, never shared across listings.
		byName := doJSONRequest(t, handler, http.MethodGet, userItems+"?Limit=2&StartIndex=0&SortBy=SortName", nil, token)
		byNamePayload := browseItemsPayload(t, byName.Body.Bytes())
		if total, _ := numericInt(byNamePayload["TotalRecordCount"]); total != 3 {
			t.Fatalf("new query total = %v, want 3", byNamePayload["TotalRecordCount"])
		}
		if byNameID, _ := byNamePayload["EioBrowseId"].(string); byNameID == "" || byNameID == refreshedID {
			t.Fatalf("new query round = %q, same as refresh round %q", byNameID, refreshedID)
		}
		if upstream.browseIDParamSeen() {
			t.Fatal("the browse round id was forwarded to an upstream")
		}
	})
}

// TestCatalogBrowseRoundRejectsForeignQueryAndUnknownRound covers the error
// envelope: a round belongs to one owner+query, and a non-zero offset without a
// locatable round is refused instead of being answered by a fresh scan.
func TestCatalogBrowseRoundRejectsForeignQueryAndUnknownRound(t *testing.T) {
	upstream := newBrowseUpstream("user-a")
	upstream.setList([]map[string]any{browseMovie("m1", "Alpha"), browseMovie("m2", "Beta")})
	server := upstream.start(t)

	withTempAppConfig(t, singleUpstreamConfig(server.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		userItems := "/Users/" + app.Auth.ProxyUserID() + "/Items"

		first := doJSONRequest(t, handler, http.MethodGet, userItems+"?Limit=50&StartIndex=0", nil, token)
		roundID, _ := browseItemsPayload(t, first.Body.Bytes())["EioBrowseId"].(string)
		if roundID == "" {
			t.Fatalf("no round id: %s", first.Body.String())
		}

		// A different query (another sort order) may not read this round.
		mismatch := doJSONRequest(t, handler, http.MethodGet,
			userItems+"?Limit=50&StartIndex=0&SortBy=SortName&EioBrowseId="+url.QueryEscape(roundID), nil, token)
		if mismatch.Code != http.StatusConflict {
			t.Fatalf("mismatched query status = %d, body=%s", mismatch.Code, mismatch.Body.String())
		}
		var mismatchBody map[string]any
		if err := json.Unmarshal(mismatch.Body.Bytes(), &mismatchBody); err != nil {
			t.Fatalf("mismatch body: %v", err)
		}
		if mismatchBody["kind"] != "catalog-browse-mismatch" || mismatchBody["retryable"] != false {
			t.Fatalf("mismatch body = %#v", mismatchBody)
		}

		// A random sort is a different query identity too: it must not silently
		// read the deterministic round.
		random := doJSONRequest(t, handler, http.MethodGet,
			userItems+"?Limit=50&StartIndex=0&SortBy=Random&EioBrowseId="+url.QueryEscape(roundID), nil, token)
		if random.Code != http.StatusConflict {
			t.Fatalf("random sort with a round status = %d, body=%s", random.Code, random.Body.String())
		}

		// A non-zero offset for a query that never started a round cannot be
		// served, and must not become a live scan of that offset.
		required := doJSONRequest(t, handler, http.MethodGet,
			userItems+"?Limit=50&StartIndex=50&IncludeItemTypes=Series", nil, token)
		if required.Code != http.StatusConflict {
			t.Fatalf("unknown round status = %d, body=%s", required.Code, required.Body.String())
		}
		if body := browseItemsPayload(t, required.Body.Bytes()); body["kind"] != "catalog-browse-required" {
			t.Fatalf("unknown round kind = %v", body["kind"])
		}

		// A ParentId-free /Items request is the same root listing as the user
		// path, so a round created there is servable through it — and must be
		// answered from the frozen members instead of starting a new round.
		proxyPath := doJSONRequest(t, handler, http.MethodGet,
			"/Items?EioBrowseId="+url.QueryEscape(roundID), nil, token)
		if proxyPath.Code != http.StatusOK {
			t.Fatalf("proxy path with the matching round status = %d, body=%s", proxyPath.Code, proxyPath.Body.String())
		}
		if reused, _ := browseItemsPayload(t, proxyPath.Body.Bytes())["EioBrowseId"].(string); reused != roundID {
			t.Fatalf("proxy path published a new round %q instead of reusing %q", reused, roundID)
		}
		// The same path with a query that has a different identity still cannot
		// read the round.
		foreignProxy := doJSONRequest(t, handler, http.MethodGet,
			"/Items?EioBrowseId="+url.QueryEscape(roundID)+"&SortBy=SortName", nil, token)
		if foreignProxy.Code != http.StatusConflict {
			t.Fatalf("foreign-query proxy path status = %d, body=%s", foreignProxy.Code, foreignProxy.Body.String())
		}
	})
}

// TestReviewSixOrdinaryParentBrowseRound is R7 acceptance A. The common
// single-library ParentId entry point is a library browse: its first page has to
// publish a frozen round, and the continuation page is served from that round
// without reading the upstream again.
func TestReviewSixOrdinaryParentBrowseRound(t *testing.T) {
	upstream := newBrowseUpstream("user-a")
	upstream.setList([]map[string]any{browseMovie("m1", "First"), browseMovie("m2", "Second")})
	server := upstream.start(t)

	withTempAppConfig(t, singleUpstreamConfig(server.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		parent := app.IDStore.GetOrCreateVirtualID("library", app.Upstream.Clients()[0].ID)
		listing := "/Users/" + app.Auth.ProxyUserID() + "/Items?ParentId=" + url.QueryEscape(parent)

		first := doJSONRequest(t, handler, http.MethodGet, listing+"&Limit=1&StartIndex=0", nil, token)
		if first.Code != http.StatusOK {
			t.Fatalf("first page status = %d, body=%s", first.Code, first.Body.String())
		}
		firstPayload := browseItemsPayload(t, first.Body.Bytes())
		roundID, _ := firstPayload["EioBrowseId"].(string)
		if roundID == "" {
			t.Fatalf("ordinary library page has no frozen browse round: %s", first.Body.String())
		}
		if header := first.Header().Get(catalogBrowseHeaderID); header != roundID {
			t.Fatalf("round header = %q, body id = %q", header, roundID)
		}
		if got := browseItemNames(firstPayload); !reflect.DeepEqual(got, []string{"First"}) {
			t.Fatalf("first page names = %v, want [First]", got)
		}
		// The total is the frozen member count, never the size of the page an
		// upstream would have cut for this window.
		if total, _ := numericInt(firstPayload["TotalRecordCount"]); total != 2 {
			t.Fatalf("first page total = %v, want the 2 frozen members", firstPayload["TotalRecordCount"])
		}
		scans := upstream.listScans()
		if scans == 0 {
			t.Fatal("the first page never read the library")
		}

		// New content appears between the two pages; it must not join the round.
		upstream.setList([]map[string]any{
			browseMovie("m1", "First"), browseMovie("m2", "Second"), browseMovie("m3", "Third"),
		})

		second := doJSONRequest(t, handler, http.MethodGet,
			listing+"&Limit=1&StartIndex=1&EioBrowseId="+url.QueryEscape(roundID), nil, token)
		if second.Code != http.StatusOK {
			t.Fatalf("continuation status = %d, body=%s", second.Code, second.Body.String())
		}
		secondPayload := browseItemsPayload(t, second.Body.Bytes())
		if got := browseItemNames(secondPayload); !reflect.DeepEqual(got, []string{"Second"}) {
			t.Fatalf("continuation page = %v, want [Second]", got)
		}
		if total, _ := numericInt(secondPayload["TotalRecordCount"]); total != 2 {
			t.Fatalf("continuation total = %v, want the frozen 2", secondPayload["TotalRecordCount"])
		}
		if got := upstream.listScans(); got != scans {
			t.Fatalf("the continuation page re-scanned the upstream: %d -> %d", scans, got)
		}
		if upstream.browseIDParamSeen() {
			t.Fatal("the browse round id was forwarded to an upstream")
		}
	})
}

// TestReviewSixRandomParentCannotIgnoreBrowseID is R7 acceptance B. A random or
// restricted ParentId page that presents a round id is answered from that round
// or refused; it may never silently return a fresh dynamic page. A round-less
// request still publishes the round its continuations use.
func TestReviewSixRandomParentCannotIgnoreBrowseID(t *testing.T) {
	rated := func(id, name string) map[string]any {
		movie := browseMovie(id, name)
		movie["OfficialRating"] = "PG"
		return movie
	}
	upstream := newBrowseUpstream("user-a")
	upstream.setList([]map[string]any{rated("m1", "First"), rated("m2", "Second")})
	server := upstream.start(t)

	withTempAppConfig(t, singleUpstreamConfig(server.URL), func(app *App, handler http.Handler) {
		parent := app.IDStore.GetOrCreateVirtualID("library", app.Upstream.Clients()[0].ID)
		base := "/Users/" + app.Auth.ProxyUserID() + "/Items?ParentId=" + url.QueryEscape(parent) +
			"&SortBy=Random&RandomSeed=42"
		unknownURL := base + "&Limit=2&StartIndex=0&EioBrowseId=does-not-exist"
		assertRefused := func(label, token string) {
			t.Helper()
			rr := doJSONRequest(t, handler, http.MethodGet, unknownURL, nil, token)
			if rr.Code != http.StatusConflict {
				t.Fatalf("%s: random ParentId page with an unknown round = %d, body=%s; want 409", label, rr.Code, rr.Body.String())
			}
			body := browseItemsPayload(t, rr.Body.Bytes())
			kind, _ := body["kind"].(string)
			if !strings.HasPrefix(kind, "catalog-browse-") || body["retryable"] != false || body["restartRequired"] != true {
				t.Fatalf("%s: round error body = %#v", label, body)
			}
			if upstream.listScans() != 0 {
				t.Fatalf("%s: an unknown round fell back to a live library scan", label)
			}
		}

		// The administrator and a restricted user take the same round path.
		assertRefused("admin", loginToken(t, handler, "secret"))
		_, childToken := review23User(t, app)
		assertRefused("restricted", childToken)

		// Without a round id the restricted listing is served and publishes the
		// round, so its continuation can page on without another scan.
		first := doJSONRequest(t, handler, http.MethodGet, base+"&Limit=2&StartIndex=0", nil, childToken)
		if first.Code != http.StatusOK {
			t.Fatalf("restricted ParentId page status = %d, body=%s", first.Code, first.Body.String())
		}
		firstPayload := browseItemsPayload(t, first.Body.Bytes())
		roundID, _ := firstPayload["EioBrowseId"].(string)
		if roundID == "" {
			t.Fatalf("restricted ParentId page has no frozen browse round: %s", first.Body.String())
		}
		if total, _ := numericInt(firstPayload["TotalRecordCount"]); total != 2 {
			t.Fatalf("restricted page total = %v, want the 2 frozen members", firstPayload["TotalRecordCount"])
		}
		scans := upstream.listScans()
		second := doJSONRequest(t, handler, http.MethodGet,
			base+"&Limit=1&StartIndex=1&EioBrowseId="+url.QueryEscape(roundID), nil, childToken)
		if second.Code != http.StatusOK {
			t.Fatalf("restricted continuation status = %d, body=%s", second.Code, second.Body.String())
		}
		if got := browseItemNames(browseItemsPayload(t, second.Body.Bytes())); len(got) != 1 {
			t.Fatalf("restricted continuation page = %v, want one member", got)
		}
		if got := upstream.listScans(); got != scans {
			t.Fatalf("the restricted continuation page re-scanned the upstream: %d -> %d", scans, got)
		}
	})
}

// TestReviewSixBrowsePolicyAfterContentViewChange is R8 acceptance C. A round
// records which upstream account answered for each server; replacing that
// account invalidates the round immediately, with no TTL wait.
func TestReviewSixBrowsePolicyAfterContentViewChange(t *testing.T) {
	upstream := newBrowseUpstream("user-a")
	upstream.setList([]map[string]any{browseMovie("m1", "First"), browseMovie("m2", "Second")})
	server := upstream.start(t)

	withTempAppConfig(t, singleUpstreamConfig(server.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		serverID := app.Upstream.Clients()[0].ID
		parent := app.IDStore.GetOrCreateVirtualID("library", serverID)
		listing := "/Users/" + app.Auth.ProxyUserID() + "/Items?ParentId=" + url.QueryEscape(parent)

		first := doJSONRequest(t, handler, http.MethodGet, listing+"&Limit=2&StartIndex=0", nil, token)
		roundID, _ := browseItemsPayload(t, first.Body.Bytes())["EioBrowseId"].(string)
		if roundID == "" {
			t.Fatalf("no round id: %s", first.Body.String())
		}
		scans := upstream.listScans()

		// Clients() returns snapshots, so the live client is addressed by id: the
		// same server now answers as a different upstream user.
		app.Upstream.ClientByID(serverID).setOnline("new-account-token", "different-upstream-user")

		again := doJSONRequest(t, handler, http.MethodGet,
			listing+"&Limit=2&StartIndex=1&EioBrowseId="+url.QueryEscape(roundID), nil, token)
		if again.Code != http.StatusConflict {
			t.Fatalf("round after the upstream account changed = %d, body=%s; want 409", again.Code, again.Body.String())
		}
		if kind := browseItemsPayload(t, again.Body.Bytes())["kind"]; kind != "catalog-browse-changed" {
			t.Fatalf("changed content view kind = %v", kind)
		}
		if got := upstream.listScans(); got != scans {
			t.Fatalf("a changed content view turned into a live scan: %d -> %d", scans, got)
		}
	})
}

// TestReviewSixBrowseAfterAliasFamilyMerge is R8 acceptance D. Two frozen
// members that turn out to be one logical entry cannot both stay in the round,
// so the next page is refused instead of showing that entry twice.
func TestReviewSixBrowseAfterAliasFamilyMerge(t *testing.T) {
	upstream := newBrowseUpstream("user-a")
	upstream.setList([]map[string]any{browseMovie("m1", "First"), browseMovie("m2", "Second")})
	server := upstream.start(t)

	withTempAppConfig(t, singleUpstreamConfig(server.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		serverID := app.Upstream.Clients()[0].ID
		parent := app.IDStore.GetOrCreateVirtualID("library", serverID)
		firstID := app.IDStore.GetOrCreateVirtualID("m1", serverID)
		listing := "/Users/" + app.Auth.ProxyUserID() + "/Items?ParentId=" + url.QueryEscape(parent)

		first := doJSONRequest(t, handler, http.MethodGet, listing+"&Limit=2&StartIndex=0", nil, token)
		firstPayload := browseItemsPayload(t, first.Body.Bytes())
		roundID, _ := firstPayload["EioBrowseId"].(string)
		if roundID == "" {
			t.Fatalf("no round id: %s", first.Body.String())
		}
		if names := browseItemNames(firstPayload); !reflect.DeepEqual(names, []string{"First", "Second"}) {
			t.Fatalf("frozen members = %v, want [First Second]", names)
		}
		scans := upstream.listScans()

		// The second member is verified to be another copy of the first one.
		app.IDStore.AssociateAdditionalInstance(firstID, "m2", serverID)

		second := doJSONRequest(t, handler, http.MethodGet,
			listing+"&Limit=1&StartIndex=1&EioBrowseId="+url.QueryEscape(roundID), nil, token)
		if second.Code != http.StatusConflict {
			t.Fatalf("round after an alias family merged = %d, body=%s; want 409", second.Code, second.Body.String())
		}
		if kind := browseItemsPayload(t, second.Body.Bytes())["kind"]; kind != "catalog-browse-changed" {
			t.Fatalf("merged alias family kind = %v", kind)
		}
		if got := upstream.listScans(); got != scans {
			t.Fatalf("a merged alias family turned into a live scan: %d -> %d", scans, got)
		}
	})
}
