package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func browseTestItems(n int) []map[string]any {
	items := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		items = append(items, map[string]any{
			"Id":   "item-" + strconv.Itoa(i),
			"Name": "Item " + strconv.Itoa(i),
			"Type": "Movie",
			"UserData": map[string]any{
				"Played": true,
			},
		})
	}
	return items
}

func newBrowseTestStore(now *time.Time) *catalogBrowseStore {
	return &catalogBrowseStore{
		now: func() time.Time { return *now },
	}
}

func TestCatalogBrowseRoundServesFrozenMembersAcrossPages(t *testing.T) {
	now := time.Unix(1000, 0)
	store := newBrowseTestStore(&now)
	req := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a"}
	items := browseTestItems(120)
	freezeBrowseItems(items, true)
	created, err := store.Put(req, items, false, "")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if created.id == "" {
		t.Fatal("round id must not be empty")
	}

	first, status := store.Lookup(created.id, req, 0, 50)
	if status != catalogBrowseOK {
		t.Fatalf("first page status = %v", status)
	}
	if first.Total != 120 || len(first.Items) != 50 || first.StartIndex != 0 {
		t.Fatalf("first page = total %d items %d start %d", first.Total, len(first.Items), first.StartIndex)
	}
	if block, ok := first.Items[0]["UserData"].(map[string]any); !ok || len(block) != 0 {
		t.Fatalf("a frozen round must not carry personal state, got %#v", first.Items[0]["UserData"])
	}

	// A later scan may report different candidates; the frozen round must not move.
	second, status := store.Lookup(created.id, req, 50, 50)
	if status != catalogBrowseOK {
		t.Fatalf("second page status = %v", status)
	}
	if second.Total != 120 || len(second.Items) != 50 {
		t.Fatalf("second page = total %d items %d", second.Total, len(second.Items))
	}
	if second.Items[0]["Id"] != "item-50" {
		t.Fatalf("second page starts at %v, want item-50", second.Items[0]["Id"])
	}

	// Mutating a served page must not poison the round.
	first.Items[0]["Name"] = "changed"
	again, _ := store.Lookup(created.id, req, 0, 1)
	if again.Items[0]["Name"] != "Item 0" {
		t.Fatalf("served page alias leaked into the round: %v", again.Items[0]["Name"])
	}

	// Past the end: empty page, frozen total, and the round is not reopened.
	tail, status := store.Lookup(created.id, req, 500, 50)
	if status != catalogBrowseOK || len(tail.Items) != 0 || tail.Total != 120 || tail.StartIndex != 120 {
		t.Fatalf("tail page = status %v items %d total %d start %d", status, len(tail.Items), tail.Total, tail.StartIndex)
	}
}

func TestCatalogBrowseRoundRejectsForeignOwnerQueryAndPolicy(t *testing.T) {
	now := time.Unix(2000, 0)
	store := newBrowseTestStore(&now)
	base := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a"}
	created, err := store.Put(base, browseTestItems(3), false, "")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	for _, test := range []struct {
		name string
		req  catalogBrowseRequest
		want catalogBrowseStatus
	}{
		{"other owner", catalogBrowseRequest{Owner: "owner-b", Query: "query-a", Policy: "policy-a"}, catalogBrowseMismatch},
		{"other query", catalogBrowseRequest{Owner: "owner-a", Query: "query-b", Policy: "policy-a"}, catalogBrowseMismatch},
		{"changed policy", catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-b"}, catalogBrowseChanged},
	} {
		if _, status := store.Lookup(created.id, test.req, 0, 10); status != test.want {
			t.Fatalf("%s: status %v, want %v", test.name, status, test.want)
		}
	}
	if _, status := store.Lookup(created.id, base, 0, 10); status != catalogBrowseOK {
		t.Fatalf("the original owner must still be served, got %v", status)
	}
	if _, status := store.Lookup("unknown-round", base, 0, 10); status != catalogBrowseExpired {
		t.Fatalf("unknown round status = %v", status)
	}
}

func TestCatalogBrowseRoundExpiresAndIsDropped(t *testing.T) {
	now := time.Unix(3000, 0)
	store := newBrowseTestStore(&now)
	req := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a"}
	created, err := store.Put(req, browseTestItems(2), false, "")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	now = now.Add(catalogBrowseTTL + time.Second)
	if _, status := store.Lookup(created.id, req, 0, 10); status != catalogBrowseExpired {
		t.Fatalf("expired round status = %v", status)
	}
	if stats := store.Stats(); stats.Entries != 0 {
		t.Fatalf("expired round kept in the store: %+v", stats)
	}
}

func TestCatalogBrowseRoundTruncatesAtBudgetAndStaysIncomplete(t *testing.T) {
	now := time.Unix(4000, 0)
	store := newBrowseTestStore(&now)
	store.maxBytes = 600 // about three measured items
	req := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a"}
	created, err := store.Put(req, browseTestItems(20), false, "")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if !created.incomplete || created.partialReason != catalogBrowsePartialByteLimit {
		t.Fatalf("truncated round = incomplete %v reason %q", created.incomplete, created.partialReason)
	}
	view, status := store.Lookup(created.id, req, 0, 100)
	if status != catalogBrowseOK || !view.Incomplete {
		t.Fatalf("view status %v incomplete %v", status, view.Incomplete)
	}
	if view.Total <= 0 || view.Total >= 20 {
		t.Fatalf("truncated total = %d, want the storable prefix", view.Total)
	}
}

func TestCatalogBrowseRoundRefusesWhenNothingIsStorable(t *testing.T) {
	now := time.Unix(5000, 0)
	store := newBrowseTestStore(&now)
	store.maxBytes = 10
	if _, err := store.Put(catalogBrowseRequest{Owner: "o", Query: "q"}, browseTestItems(5), false, ""); err == nil {
		t.Fatal("a round that cannot hold one item must be refused")
	}
	// An empty listing is a real answer, not a capacity failure.
	emptyStore := newBrowseTestStore(&now)
	empty, err := emptyStore.Put(catalogBrowseRequest{Owner: "o", Query: "q"}, nil, false, "")
	if err != nil || empty == nil {
		t.Fatalf("empty round: %v", err)
	}
	if view, status := emptyStore.Lookup(empty.id, catalogBrowseRequest{Owner: "o", Query: "q"}, 0, 10); status != catalogBrowseOK || view.Total != 0 || len(view.Items) != 0 {
		t.Fatalf("empty round page = status %v total %d", status, view.Total)
	}
}

func TestCatalogBrowseRoundEvictsOldestWhenFull(t *testing.T) {
	now := time.Unix(6000, 0)
	store := newBrowseTestStore(&now)
	store.maxEntries = 2
	req := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a"}
	first, err := store.Put(req, browseTestItems(2), false, "")
	if err != nil {
		t.Fatalf("put first: %v", err)
	}
	now = now.Add(time.Second)
	second, err := store.Put(catalogBrowseRequest{Owner: "owner-a", Query: "query-b", Policy: "policy-a"}, browseTestItems(2), false, "")
	if err != nil {
		t.Fatalf("put second: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := store.Put(catalogBrowseRequest{Owner: "owner-a", Query: "query-c", Policy: "policy-a"}, browseTestItems(2), false, ""); err != nil {
		t.Fatalf("put third: %v", err)
	}
	if _, status := store.Lookup(first.id, req, 0, 10); status != catalogBrowseExpired {
		t.Fatalf("oldest round status = %v, want expired", status)
	}
	if _, status := store.Lookup(second.id, catalogBrowseRequest{Owner: "owner-a", Query: "query-b", Policy: "policy-a"}, 0, 10); status != catalogBrowseOK {
		t.Fatalf("newer round status = %v, want ok", status)
	}
}

func TestCatalogBrowseImplicitRoundLocatesTheActiveListing(t *testing.T) {
	now := time.Unix(7000, 0)
	store := newBrowseTestStore(&now)
	req := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a"}
	created, err := store.Put(req, browseTestItems(30), false, "")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	view, status := store.LookupImplicit(req, 10, 10)
	if status != catalogBrowseOK || view.ID != created.id || view.Items[0]["Id"] != "item-10" {
		t.Fatalf("implicit page = status %v id %q", status, view.ID)
	}
	if _, status := store.LookupImplicit(catalogBrowseRequest{Owner: "owner-a", Query: "other", Policy: "policy-a"}, 0, 10); status != catalogBrowseRequired {
		t.Fatalf("unknown implicit round status = %v, want required", status)
	}
}

func TestTakeCatalogBrowseIDRemovesTheParameter(t *testing.T) {
	query := url.Values{"EioBrowseId": {"abc"}, "StartIndex": {"20"}}
	if got := takeCatalogBrowseID(query); got != "abc" {
		t.Fatalf("id = %q", got)
	}
	if _, still := query["EioBrowseId"]; still {
		t.Fatal("the round id must be removed before any upstream request")
	}
	query = url.Values{"eiobrowseid": {"lower"}}
	if got := takeCatalogBrowseID(query); got != "lower" {
		t.Fatalf("case-insensitive id = %q", got)
	}
}

func TestBrowseQueryDigestCoversQueryButNotPagingState(t *testing.T) {
	base := browseQueryDigest("/Users/u/Items", url.Values{"ParentId": {"p1"}, "SortBy": {"DateCreated"}})
	paged := browseQueryDigest("/Users/u/Items", url.Values{"ParentId": {"p1"}, "SortBy": {"DateCreated"}, "StartIndex": {"40"}, "Limit": {"50"}, "EioBrowseId": {"x"}})
	if base != paged {
		t.Fatal("paging state must not change the query identity")
	}
	other := browseQueryDigest("/Users/u/Items", url.Values{"ParentId": {"p2"}, "SortBy": {"DateCreated"}})
	if base == other {
		t.Fatal("a different parent must change the query identity")
	}
	if browseQueryDigest("/Items", url.Values{}) == browseQueryDigest("/Users/u/Items", url.Values{}) {
		t.Fatal("the path is part of the query identity")
	}
}

func TestWriteCatalogBrowsePageReportsRoundMetadata(t *testing.T) {
	rec := httptest.NewRecorder()
	view := catalogBrowseView{
		ID: "round-1", Items: []map[string]any{{"Id": "a"}}, Total: 3, StartIndex: 0,
		Incomplete: true, ExpiresAt: time.Unix(9000, 0),
	}
	payload := writeCatalogBrowsePage(rec, view)
	if rec.Header().Get(catalogBrowseHeaderID) != "round-1" {
		t.Fatalf("browse header = %q", rec.Header().Get(catalogBrowseHeaderID))
	}
	if payload["EioBrowseId"] != "round-1" || payload["TotalRecordCount"] != 3 {
		t.Fatalf("payload = %#v", payload)
	}
	if payload["EioIncompleteResults"] != true || rec.Header().Get("X-EIO-Results-Incomplete") != "true" {
		t.Fatal("a partial round must stay marked partial on every page")
	}
	if payload["EioBrowseExpiresAt"] != time.Unix(9000, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("expiry = %v", payload["EioBrowseExpiresAt"])
	}
}

func TestWriteCatalogBrowseErrorUsesConflictKinds(t *testing.T) {
	for _, test := range []struct {
		status catalogBrowseStatus
		kind   string
	}{
		{catalogBrowseExpired, "catalog-browse-expired"},
		{catalogBrowseChanged, "catalog-browse-changed"},
		{catalogBrowseMismatch, "catalog-browse-mismatch"},
		{catalogBrowseRequired, "catalog-browse-required"},
	} {
		rec := httptest.NewRecorder()
		writeCatalogBrowseError(rec, test.status)
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s status = %d, want 409", test.kind, rec.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s body: %v", test.kind, err)
		}
		if body["kind"] != test.kind || body["retryable"] != false || body["restartRequired"] != true {
			t.Fatalf("%s body = %#v", test.kind, body)
		}
	}
}

// TestCatalogBrowseRoundRejectsChangedContentViewAndAliasFamily pins the two
// extra identities a round records (R8): the upstream account behind each
// server, and the alias family of every frozen member. Either one changing is a
// changed round, not a silently re-scanned page.
func TestCatalogBrowseRoundRejectsChangedContentViewAndAliasFamily(t *testing.T) {
	now := time.Unix(8000, 0)
	store := newBrowseTestStore(&now)
	var recorded []string
	aliasA := func(memberIDs []string) string {
		recorded = memberIDs
		return "alias-a"
	}
	base := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a", View: "view-a", Alias: aliasA}
	created, err := store.Put(base, browseTestItems(4), false, "")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	// The digest is recorded over every kept member, not over the requested page.
	if len(recorded) != 4 {
		t.Fatalf("alias digest saw %d members, want the 4 frozen ones", len(recorded))
	}

	changedView := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a", View: "view-b", Alias: aliasA}
	if _, status := store.Lookup(created.id, changedView, 0, 10); status != catalogBrowseChanged {
		t.Fatalf("replaced upstream account status = %v, want changed", status)
	}
	changedAlias := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a", View: "view-a",
		Alias: func([]string) string { return "alias-b" }}
	if _, status := store.Lookup(created.id, changedAlias, 0, 10); status != catalogBrowseChanged {
		t.Fatalf("merged alias family status = %v, want changed", status)
	}
	if view, status := store.Lookup(created.id, base, 0, 10); status != catalogBrowseOK || view.Total != 4 {
		t.Fatalf("unchanged round status = %v total = %d", status, view.Total)
	}
	// A caller that does not recompute the alias digest is not refused for it:
	// collections from before R8 and unit callers keep working.
	legacy := catalogBrowseRequest{Owner: "owner-a", Query: "query-a", Policy: "policy-a", View: "view-a"}
	if _, status := store.Lookup(created.id, legacy, 0, 10); status != catalogBrowseOK {
		t.Fatalf("round without an alias recomputation status = %v", status)
	}
}

// TestBrowseContentViewDigestIgnoresOnlineState pins R8: the content view is the
// server→upstream-account pair. Dropping offline is temporary state and keeps
// every round; answering as a different upstream user replaces the account and
// changes the digest at once.
func TestBrowseContentViewDigestIgnoresOnlineState(t *testing.T) {
	upstream := newBrowseUpstream("user-a")
	server := upstream.start(t)

	withTempAppConfig(t, singleUpstreamConfig(server.URL), func(app *App, handler http.Handler) {
		client := app.Upstream.ClientByID(app.Upstream.Clients()[0].ID)
		before := app.browseContentViewDigest([]string{client.ID})
		if before == "" {
			t.Fatal("empty content view digest")
		}
		if got := app.browseContentViewDigest([]string{client.ID, client.ID}); got != before {
			t.Fatal("duplicate servers must not change the content view")
		}
		client.setOffline("temporary")
		if got := app.browseContentViewDigest([]string{client.ID}); got != before {
			t.Fatal("temporary offline state must not change the content view")
		}
		client.setOnline("new-account-token", "different-upstream-user")
		if got := app.browseContentViewDigest([]string{client.ID}); got == before {
			t.Fatal("a replaced upstream account must change the content view")
		}
	})
}

// TestBrowseAliasFamilyDigestIgnoresUnrelatedMembers pins the other half of R8:
// only the recorded members are recomputed, so content that merely appears
// cannot invalidate a round, while two members becoming one family must.
func TestBrowseAliasFamilyDigestIgnoresUnrelatedMembers(t *testing.T) {
	upstream := newBrowseUpstream("user-a")
	server := upstream.start(t)

	withTempAppConfig(t, singleUpstreamConfig(server.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		first := app.IDStore.GetOrCreateVirtualID("m1", serverID)
		second := app.IDStore.GetOrCreateVirtualID("m2", serverID)
		before := app.browseAliasFamilyDigest([]string{first, second})

		app.IDStore.GetOrCreateVirtualID("m3", serverID)
		if got := app.browseAliasFamilyDigest([]string{first, second}); got != before {
			t.Fatal("new content must not change the alias families of frozen members")
		}

		app.IDStore.AssociateAdditionalInstance(first, "m2", serverID)
		if got := app.browseAliasFamilyDigest([]string{first, second}); got == before {
			t.Fatal("members that became one alias family must change the digest")
		}
	})
}
