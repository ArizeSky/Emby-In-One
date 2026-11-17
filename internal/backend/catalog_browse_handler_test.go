package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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

		// The transparent /Items proxy cannot serve a round either.
		proxyPath := doJSONRequest(t, handler, http.MethodGet,
			"/Items?EioBrowseId="+url.QueryEscape(roundID), nil, token)
		if proxyPath.Code != http.StatusConflict {
			t.Fatalf("proxy path with a round status = %d, body=%s", proxyPath.Code, proxyPath.Body.String())
		}
	})
}
