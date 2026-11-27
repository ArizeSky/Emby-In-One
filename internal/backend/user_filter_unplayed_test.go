package backend

// IsUnplayed tests (design E.3). The filter is a local complement: every visible
// directory candidate minus the aliases this user played. These tests check that
// untouched items are included, explicit watched/unwatched decisions and alias
// families are honoured, the favorite positive set combines correctly, paging is
// consistent, and the shared-account (administrator) path is unchanged.

import (
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
)

type unplayedFixture struct {
	user       *User
	token      string
	adminToken string
	serverID   string
	// byName maps the fixture display name to its virtual ID.
	byName map[string]string
}

// unplayedMovies is the fixture library: five movies with distinct names so the
// cross-server dedup cannot merge them by accident.
func unplayedMovies() []map[string]any {
	return []map[string]any{
		compatMovie("m1", "Untouched One"),
		compatMovie("m2", "Played Two"),
		compatMovie("m3", "Explicit Unplayed Three"),
		compatMovie("m4", "Favorite Four"),
		compatMovie("m5", "Favorite Played Five"),
	}
}

// withUnplayedApp starts one synthetic upstream plus a regular viewer whose
// virtual IDs are resolved from the fixture library.
func withUnplayedApp(t *testing.T, fn func(t *testing.T, app *App, handler http.Handler, upstream *compatUpstream, fixture *unplayedFixture)) {
	t.Helper()
	upstream := newCompatUpstream("a", "user-unplayed")
	upstream.rootItems = unplayedMovies()
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		user, token := compatCreateUser(t, app, handler, adminToken, "kayla", nil)
		serverID := app.Upstream.Clients()[0].ID
		fixture := &unplayedFixture{
			user: user, token: token, adminToken: adminToken, serverID: serverID,
			byName: map[string]string{},
		}
		for _, item := range unplayedMovies() {
			name, _ := item["Name"].(string)
			original, _ := item["Id"].(string)
			fixture.byName[name] = app.IDStore.GetOrCreateVirtualID(original, serverID)
		}
		fn(t, app, handler, upstream, fixture)
	})
}

// recordPlayedDecision marks one item played/unplayed through its alias family,
// exactly like the played-items route does.
func recordPlayedDecision(t *testing.T, app *App, userID, virtualID string, played bool) {
	t.Helper()
	if err := app.WatchStore.MarkPlayedAliases(userID, app.IDStore.AliasVirtualIDs(virtualID), played); err != nil {
		t.Fatalf("MarkPlayedAliases(%s): %v", virtualID, err)
	}
}

// unplayedNames returns the sorted item names of a listing payload.
func unplayedNames(t *testing.T, body []byte) []string {
	t.Helper()
	names := itemNames(t, body)
	sort.Strings(names)
	return names
}

// requireUnplayedNames compares a listing's names with the expected set.
func requireUnplayedNames(t *testing.T, body []byte, want ...string) {
	t.Helper()
	sort.Strings(want)
	got := unplayedNames(t, body)
	if len(got) != len(want) {
		t.Fatalf("listing names = %v, want %v; body=%s", got, want, body)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("listing names = %v, want %v; body=%s", got, want, body)
		}
	}
}

// TestCatalogIsUnplayedIncludesUntouchedItems is the acceptance case of E.3:
// untouched items are visible, a played alias family is excluded, an explicit
// unplayed decision is included, and the shared account's history is never
// forwarded as the filter.
func TestCatalogIsUnplayedIncludesUntouchedItems(t *testing.T) {
	withUnplayedApp(t, func(t *testing.T, app *App, handler http.Handler, upstream *compatUpstream, fixture *unplayedFixture) {
		// A played row written on a non-canonical alias must hide the canonical
		// item: the negative predicate reads the whole alias family, not just the
		// ID the merged DTO displays.
		alias := app.IDStore.GetOrCreateVirtualID("m2-alias", "srv-alias")
		app.IDStore.AssociateAdditionalInstance(fixture.byName["Played Two"], "m2-alias", "srv-alias")
		if err := app.IDStore.DB().execParams(
			"INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, played, played_revision, last_played) VALUES (?, ?, '', 1, 0, 0)",
			fixture.user.ID, alias,
		); err != nil {
			t.Fatalf("insert alias played row: %v", err)
		}
		recordPlayedDecision(t, app, fixture.user.ID, fixture.byName["Explicit Unplayed Three"], false)
		// "Favorite Played Five" is only seeded by the intersection subtest; here
		// it must already be played so the expected unplayed set stays three.
		recordPlayedDecision(t, app, fixture.user.ID, fixture.byName["Favorite Played Five"], true)
		if err := app.WatchStore.SetFavoriteAliases(fixture.user.ID, app.IDStore.AliasVirtualIDs(fixture.byName["Favorite Four"]), true); err != nil {
			t.Fatalf("SetFavoriteAliases: %v", err)
		}

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Items?Filters=IsUnplayed&Recursive=true&IncludeItemTypes=Movie&Limit=50&StartIndex=0", nil, fixture.token)
		if rr.Code != http.StatusOK {
			t.Fatalf("IsUnplayed status = %d, body=%s", rr.Code, rr.Body.String())
		}
		requireUnplayedNames(t, rr.Body.Bytes(),
			"Explicit Unplayed Three", "Favorite Four", "Untouched One")
		if total := itemTotal(t, rr.Body.Bytes()); total != 3 {
			t.Fatalf("IsUnplayed total = %d, want the 3 local-unplayed candidates", total)
		}
		if rr.Header().Get("X-EIO-Results-Incomplete") != "" {
			t.Fatalf("complete IsUnplayed listing was marked incomplete: %v", rr.Header())
		}

		// The shared account's own IsUnplayed filter must never narrow the
		// candidate set: the local predicate is answered after the scan.
		for _, request := range upstream.itemRequests() {
			if filters := strings.ToLower(firstQueryValue(request.query, "Filters")); strings.Contains(filters, "isunplayed") {
				t.Fatalf("IsUnplayed was forwarded to the shared upstream account: %v", request.query)
			}
		}
	})
}

// TestCatalogIsUnplayedWithFavoriteIntersection combines the positive favorite
// predicate with the negative one: only favorited and not-played items remain.
func TestCatalogIsUnplayedWithFavoriteIntersection(t *testing.T) {
	withUnplayedApp(t, func(t *testing.T, app *App, handler http.Handler, _ *compatUpstream, fixture *unplayedFixture) {
		for _, name := range []string{"Favorite Four", "Favorite Played Five"} {
			if err := app.WatchStore.SetFavoriteAliases(fixture.user.ID, app.IDStore.AliasVirtualIDs(fixture.byName[name]), true); err != nil {
				t.Fatalf("SetFavoriteAliases: %v", err)
			}
		}
		recordPlayedDecision(t, app, fixture.user.ID, fixture.byName["Favorite Played Five"], true)

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Items?Filters=IsUnplayed,IsFavorite&Recursive=true&IncludeItemTypes=Movie&Limit=50", nil, fixture.token)
		if rr.Code != http.StatusOK {
			t.Fatalf("IsUnplayed,IsFavorite status = %d, body=%s", rr.Code, rr.Body.String())
		}
		requireUnplayedNames(t, rr.Body.Bytes(), "Favorite Four")
		if total := itemTotal(t, rr.Body.Bytes()); total != 1 {
			t.Fatalf("intersection total = %d, want 1", total)
		}
	})
}

// TestCatalogIsUnplayedContradictoryFilters answers the mutually exclusive pair
// with a proven empty set and no upstream request at all.
func TestCatalogIsUnplayedContradictoryFilters(t *testing.T) {
	withUnplayedApp(t, func(t *testing.T, app *App, handler http.Handler, upstream *compatUpstream, fixture *unplayedFixture) {
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Items?Filters=IsPlayed,IsUnplayed&Recursive=true&IncludeItemTypes=Movie&Limit=50", nil, fixture.token)
		if rr.Code != http.StatusOK {
			t.Fatalf("contradictory filters status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if names := unplayedNames(t, rr.Body.Bytes()); len(names) != 0 {
			t.Fatalf("contradictory filters returned items: %v", names)
		}
		if total := itemTotal(t, rr.Body.Bytes()); total != 0 {
			t.Fatalf("contradictory filters total = %d, want 0", total)
		}
		if requests := len(upstream.itemRequests()); requests != 0 {
			t.Fatalf("contradictory filters scanned the upstream %d times", requests)
		}
	})
}

// TestCatalogIsUnplayedPagingConsistent pages the local complement: page 2 is
// served from the frozen round (no rescan, no new members) and the two pages
// partition the same candidate set.
func TestCatalogIsUnplayedPagingConsistent(t *testing.T) {
	withUnplayedApp(t, func(t *testing.T, app *App, handler http.Handler, upstream *compatUpstream, fixture *unplayedFixture) {
		recordPlayedDecision(t, app, fixture.user.ID, fixture.byName["Played Two"], true)
		recordPlayedDecision(t, app, fixture.user.ID, fixture.byName["Favorite Played Five"], true)
		recordPlayedDecision(t, app, fixture.user.ID, fixture.byName["Explicit Unplayed Three"], false)
		base := "/Items?Filters=IsUnplayed&Recursive=true&IncludeItemTypes=Movie"
		first := doJSONRequest(t, handler, http.MethodGet, base+"&Limit=2&StartIndex=0", nil, fixture.token)
		if first.Code != http.StatusOK {
			t.Fatalf("first page status = %d, body=%s", first.Code, first.Body.String())
		}
		firstNames := unplayedNames(t, first.Body.Bytes())
		if len(firstNames) != 2 {
			t.Fatalf("first page names = %v, want two members", firstNames)
		}
		if total := itemTotal(t, first.Body.Bytes()); total != 3 {
			t.Fatalf("first page total = %d, want the 3 local-unplayed candidates", total)
		}
		if itemsCatalogRoundID(t, compatDecode(t, first.Body.Bytes())) == "" {
			t.Fatalf("IsUnplayed page published no frozen round: %s", first.Body.String())
		}
		scans := len(upstream.itemRequests())

		// The upstream fails and gains another item between the pages: neither may
		// move the frozen continuation.
		upstream.mu.Lock()
		upstream.itemFail = true
		upstream.rootItems = append(upstream.rootItems, compatMovie("m6", "Late Sixth"))
		upstream.mu.Unlock()

		second := doJSONRequest(t, handler, http.MethodGet, base+"&Limit=2&StartIndex=2", nil, fixture.token)
		if second.Code != http.StatusOK {
			t.Fatalf("second page status = %d, body=%s", second.Code, second.Body.String())
		}
		secondNames := unplayedNames(t, second.Body.Bytes())
		if len(secondNames) != 1 {
			t.Fatalf("second page names = %v, want the one remaining frozen member", secondNames)
		}
		if total := itemTotal(t, second.Body.Bytes()); total != 3 {
			t.Fatalf("second page total = %d, want the frozen 3", total)
		}
		if second.Header().Get("X-EIO-Results-Incomplete") != "" {
			t.Fatalf("frozen continuation was marked incomplete: %v", second.Header())
		}
		if got := len(upstream.itemRequests()); got != scans {
			t.Fatalf("continuation page re-scanned the upstream: %d -> %d", scans, got)
		}
		union := append(append([]string(nil), firstNames...), secondNames...)
		sort.Strings(union)
		want := []string{"Explicit Unplayed Three", "Favorite Four", "Untouched One"}
		if !reflect.DeepEqual(union, want) {
			t.Fatalf("paged IsUnplayed union = %v, want %v", union, want)
		}
	})
}

// TestCatalogIsUnplayedPartialScanMarksIncomplete keeps the lower-bound contract:
// when the directory scan cannot be read the listing is marked incomplete rather
// than claiming an exact empty unplayed set.
func TestCatalogIsUnplayedPartialScanMarksIncomplete(t *testing.T) {
	withUnplayedApp(t, func(t *testing.T, app *App, handler http.Handler, upstream *compatUpstream, fixture *unplayedFixture) {
		upstream.mu.Lock()
		upstream.itemFail = true
		upstream.mu.Unlock()
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Items?Filters=IsUnplayed&Recursive=true&IncludeItemTypes=Movie&Limit=50", nil, fixture.token)
		if rr.Code != http.StatusOK {
			t.Fatalf("partial IsUnplayed status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if rr.Header().Get("X-EIO-Results-Incomplete") != "true" {
			t.Fatalf("partial IsUnplayed listing was not marked incomplete: %s", rr.Body.String())
		}
	})
}

// TestCatalogIsUnplayedAdminKeepsSharedAccountFilter proves the administrator's
// request keeps the historical upstream filter semantics: the shared account's
// own state is the administrator's state, so the filter is forwarded.
func TestCatalogIsUnplayedAdminKeepsSharedAccountFilter(t *testing.T) {
	withUnplayedApp(t, func(t *testing.T, app *App, handler http.Handler, upstream *compatUpstream, fixture *unplayedFixture) {
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Items?Filters=IsUnplayed&Recursive=true&IncludeItemTypes=Movie&Limit=50", nil, fixture.adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("admin IsUnplayed status = %d, body=%s", rr.Code, rr.Body.String())
		}
		forwarded := false
		for _, request := range upstream.itemRequests() {
			if strings.Contains(strings.ToLower(firstQueryValue(request.query, "Filters")), "isunplayed") {
				forwarded = true
			}
		}
		if !forwarded {
			t.Fatal("the administrator's IsUnplayed filter was not forwarded to the shared account")
		}
	})
}
