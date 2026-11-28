package backend

// Acceptance tests for the two root-listing review items (E. 普通目录的轮次与完整性).
//
// E1: a locally answered user-state predicate is part of the frozen browse round
// identity. The candidate scan strips the predicate from the upstream query, but
// IsPlayed and IsUnplayed describe opposite listings and must never share a round
// (neither explicitly nor through the implicit paging map).
//
// E2: a brand-new root round can only collect from the online clients; an
// authorized server that is currently unavailable still owns media in the scope,
// so the round carries the existing incomplete contract instead of presenting the
// online subset (or an empty set) as complete. A round frozen while the servers
// were readable keeps serving its stored members through the outage.

import (
	"net/http"
	"net/url"
	"testing"
)

// TestCatalogBrowseLocalPredicateIdentity is the E1 acceptance case: both local
// filters keep their own round, and presenting the other filter's round is the
// explicit 409 mismatch instead of a silently wrong list.
func TestCatalogBrowseLocalPredicateIdentity(t *testing.T) {
	withUnplayedApp(t, func(t *testing.T, app *App, handler http.Handler, upstream *compatUpstream, fixture *unplayedFixture) {
		recordPlayedDecision(t, app, fixture.user.ID, fixture.byName["Played Two"], true)
		recordPlayedDecision(t, app, fixture.user.ID, fixture.byName["Favorite Played Five"], true)

		base := "/Users/" + fixture.user.ID + "/Items"
		const movieScope = "&Recursive=true&IncludeItemTypes=Movie"
		playedQuery := base + "?Filters=IsPlayed" + movieScope
		unplayedQuery := base + "?Filters=IsUnplayed" + movieScope

		first := doJSONRequest(t, handler, http.MethodGet, playedQuery+"&Limit=10&StartIndex=0", nil, fixture.token)
		if first.Code != http.StatusOK {
			t.Fatalf("IsPlayed first page status=%d body=%s", first.Code, first.Body.String())
		}
		firstPayload := compatDecode(t, first.Body.Bytes())
		roundID := itemsCatalogRoundID(t, firstPayload)
		if roundID == "" {
			t.Fatalf("IsPlayed first page published no frozen round: %s", first.Body.String())
		}
		if names := itemsCatalogNameSet(t, firstPayload); len(names) != 2 || !names["Played Two"] || !names["Favorite Played Five"] {
			t.Fatalf("IsPlayed names = %v, want the two locally played members", names)
		}
		if total := itemsCatalogTotal(t, firstPayload); total != 2 {
			t.Fatalf("IsPlayed total = %d, want 2", total)
		}
		scans := len(upstream.itemRequests())

		// The same filter continues its own frozen round, without a rescan.
		sameFilter := doJSONRequest(t, handler, http.MethodGet,
			playedQuery+"&Limit=10&StartIndex=2&EioBrowseId="+url.QueryEscape(roundID), nil, fixture.token)
		if sameFilter.Code != http.StatusOK {
			t.Fatalf("same-filter continuation status=%d body=%s", sameFilter.Code, sameFilter.Body.String())
		}
		sameFilterPayload := compatDecode(t, sameFilter.Body.Bytes())
		if total := itemsCatalogTotal(t, sameFilterPayload); total != 2 {
			t.Fatalf("same-filter continuation total = %d, want the frozen 2", total)
		}
		if names := itemsCatalogNameSet(t, sameFilterPayload); len(names) != 0 {
			t.Fatalf("same-filter continuation invented members: %v", names)
		}
		if got := len(upstream.itemRequests()); got != scans {
			t.Fatalf("same-filter continuation re-scanned the upstream: %d -> %d", scans, got)
		}

		// Implicit paging of the same filter resolves the same round.
		implicit := doJSONRequest(t, handler, http.MethodGet, playedQuery+"&Limit=10&StartIndex=2", nil, fixture.token)
		if implicit.Code != http.StatusOK {
			t.Fatalf("implicit same-filter continuation status=%d body=%s", implicit.Code, implicit.Body.String())
		}
		if total := itemsCatalogTotal(t, compatDecode(t, implicit.Body.Bytes())); total != 2 {
			t.Fatalf("implicit same-filter continuation total = %d, want the frozen 2", total)
		}
		if got := len(upstream.itemRequests()); got != scans {
			t.Fatalf("implicit same-filter continuation re-scanned the upstream: %d -> %d", scans, got)
		}

		// The opposite filter must be refused, never answered from the played round.
		opposite := doJSONRequest(t, handler, http.MethodGet,
			unplayedQuery+"&Limit=10&StartIndex=0&EioBrowseId="+url.QueryEscape(roundID), nil, fixture.token)
		if opposite.Code != http.StatusConflict {
			t.Fatalf("opposite-filter explicit round status=%d body=%s, want the 409 mismatch", opposite.Code, opposite.Body.String())
		}
		if kind := browseItemsPayload(t, opposite.Body.Bytes())["kind"]; kind != "catalog-browse-mismatch" {
			t.Fatalf("opposite-filter explicit round kind = %v, want catalog-browse-mismatch", kind)
		}
		if got := len(upstream.itemRequests()); got != scans {
			t.Fatalf("the refused opposite filter scanned the upstream: %d -> %d", scans, got)
		}

		// The implicit paging key also includes the local predicate, so the
		// opposite filter's continuation cannot locate the played round.
		oppositeImplicit := doJSONRequest(t, handler, http.MethodGet, unplayedQuery+"&Limit=10&StartIndex=2", nil, fixture.token)
		if oppositeImplicit.Code != http.StatusConflict {
			t.Fatalf("opposite-filter implicit continuation status=%d body=%s, want 409", oppositeImplicit.Code, oppositeImplicit.Body.String())
		}
		if kind := browseItemsPayload(t, oppositeImplicit.Body.Bytes())["kind"]; kind != "catalog-browse-required" {
			t.Fatalf("opposite-filter implicit kind = %v, want catalog-browse-required", kind)
		}

		// A plain browse is a third listing: its round is not readable by a
		// filtered query either.
		plain := doJSONRequest(t, handler, http.MethodGet,
			base+"?Recursive=true&IncludeItemTypes=Movie&Limit=10&StartIndex=0", nil, fixture.token)
		if plain.Code != http.StatusOK {
			t.Fatalf("plain browse status=%d body=%s", plain.Code, plain.Body.String())
		}
		plainRound := itemsCatalogRoundID(t, compatDecode(t, plain.Body.Bytes()))
		if plainRound == "" {
			t.Fatalf("plain browse published no frozen round: %s", plain.Body.String())
		}
		plainMismatch := doJSONRequest(t, handler, http.MethodGet,
			playedQuery+"&Limit=10&StartIndex=0&EioBrowseId="+url.QueryEscape(plainRound), nil, fixture.token)
		if plainMismatch.Code != http.StatusConflict {
			t.Fatalf("filtered request with the plain browse round status=%d body=%s, want 409", plainMismatch.Code, plainMismatch.Body.String())
		}
	})
}

// TestCatalogRootOfflineUpstreamsIncomplete is the E2 acceptance case. It uses the
// synthetic two-upstream fixture and its offline switch, so no real upstream is
// contacted.
func TestCatalogRootOfflineUpstreamsIncomplete(t *testing.T) {
	twoUpstreams := func(t *testing.T) (*compatUpstream, *compatUpstream) {
		t.Helper()
		a := newCompatUpstream("a", "user-a")
		a.rootItems = []map[string]any{compatMovie("a-1", "A One")}
		b := newCompatUpstream("b", "user-b")
		b.rootItems = []map[string]any{compatMovie("b-1", "B One")}
		return a, b
	}

	t.Run("one offline", func(t *testing.T) {
		a, b := twoUpstreams(t)
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			app.Upstream.ClientByID(app.Upstream.Clients()[1].ID).setOffline("test offline")

			rr := doJSONRequest(t, handler, http.MethodGet,
				"/Users/"+app.Auth.ProxyUserID()+"/Items?Recursive=true&Limit=10&StartIndex=0", nil, token)
			itemsCatalogRequireIncomplete(t, rr)
			payload := compatDecode(t, rr.Body.Bytes())
			if names := itemsCatalogNameSet(t, payload); len(names) != 1 || !names["A One"] {
				t.Fatalf("one-offline new round names = %v, want only the online server's item", names)
			}
			if total := itemsCatalogTotal(t, payload); total != 1 {
				t.Fatalf("one-offline new round total = %d, want the online server's lower bound of 1", total)
			}
			if payload["EioIncompleteResults"] != true {
				t.Fatalf("one-offline new round body did not carry the incomplete mark: %s", rr.Body.String())
			}
		})
	})

	t.Run("all offline", func(t *testing.T) {
		a, b := twoUpstreams(t)
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			for i := range app.Upstream.Clients() {
				app.Upstream.ClientByID(app.Upstream.Clients()[i].ID).setOffline("test offline")
			}

			rr := doJSONRequest(t, handler, http.MethodGet,
				"/Users/"+app.Auth.ProxyUserID()+"/Items?Recursive=true&Limit=10&StartIndex=0", nil, token)
			itemsCatalogRequireIncomplete(t, rr)
			payload := compatDecode(t, rr.Body.Bytes())
			if names := itemsCatalogNameSet(t, payload); len(names) != 0 {
				t.Fatalf("all-offline new round invented members: %v", names)
			}
			if total := itemsCatalogTotal(t, payload); total != 0 {
				t.Fatalf("all-offline new round total = %d, want the 0 lower bound", total)
			}
			if payload["EioIncompleteResults"] != true {
				t.Fatalf("all-offline new round body did not carry the incomplete mark: %s", rr.Body.String())
			}
			if requests := len(a.itemRequests()) + len(b.itemRequests()); requests != 0 {
				t.Fatalf("all-offline new round still issued %d item requests", requests)
			}
		})
	})

	t.Run("no authorized upstream", func(t *testing.T) {
		a, b := twoUpstreams(t)
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			adminToken := loginTokenAs(t, handler, "admin", "secret")
			// A grant list that names no configured server: nothing is in scope, so
			// the empty answer is a proven zero and carries no incomplete marker.
			user, token := compatCreateUser(t, app, handler, adminToken, "nora", []string{"not-configured"})

			rr := doJSONRequest(t, handler, http.MethodGet,
				"/Users/"+user.ID+"/Items?Recursive=true&Limit=10&StartIndex=0", nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("no-authorized-upstream status=%d body=%s", rr.Code, rr.Body.String())
			}
			compatNoIncompleteMark(t, rr)
			payload := compatDecode(t, rr.Body.Bytes())
			if names := itemsCatalogNameSet(t, payload); len(names) != 0 {
				t.Fatalf("no-authorized-upstream listing names = %v, want the proven empty set", names)
			}
			if total := itemsCatalogTotal(t, payload); total != 0 {
				t.Fatalf("no-authorized-upstream total = %d, want 0", total)
			}
			if requests := len(a.itemRequests()) + len(b.itemRequests()); requests != 0 {
				t.Fatalf("no authorized upstream still issued %d item requests", requests)
			}
		})
	})

	t.Run("frozen round keeps serving through the outage", func(t *testing.T) {
		a, b := twoUpstreams(t)
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			root := "/Users/" + app.Auth.ProxyUserID() + "/Items?Recursive=true&Limit=1"

			first := doJSONRequest(t, handler, http.MethodGet, root+"&StartIndex=0", nil, token)
			if first.Code != http.StatusOK {
				t.Fatalf("frozen first page status=%d body=%s", first.Code, first.Body.String())
			}
			firstPayload := compatDecode(t, first.Body.Bytes())
			roundID := itemsCatalogRoundID(t, firstPayload)
			if roundID == "" {
				t.Fatalf("first page published no frozen round: %s", first.Body.String())
			}
			if total := itemsCatalogTotal(t, firstPayload); total != 2 {
				t.Fatalf("first page total = %d, want the 2 frozen members", total)
			}
			if first.Header().Get("X-EIO-Results-Incomplete") != "" {
				t.Fatalf("complete first page was marked incomplete: %v", first.Header())
			}
			scans := len(a.itemRequests()) + len(b.itemRequests())

			// One authorized server drops offline after the round was frozen.
			app.Upstream.ClientByID(app.Upstream.Clients()[1].ID).setOffline("test offline")

			second := doJSONRequest(t, handler, http.MethodGet,
				root+"&StartIndex=1&EioBrowseId="+url.QueryEscape(roundID), nil, token)
			if second.Code != http.StatusOK {
				t.Fatalf("frozen continuation status=%d body=%s", second.Code, second.Body.String())
			}
			secondPayload := compatDecode(t, second.Body.Bytes())
			if total := itemsCatalogTotal(t, secondPayload); total != 2 {
				t.Fatalf("frozen continuation total = %d, want the frozen 2", total)
			}
			if names := itemsCatalogNameSet(t, secondPayload); len(names) != 1 {
				t.Fatalf("frozen continuation names = %v, want the one frozen tail member", names)
			}
			if second.Header().Get("X-EIO-Results-Incomplete") != "" {
				t.Fatalf("frozen continuation inherited the outage as incomplete: %v", second.Header())
			}
			if got := len(a.itemRequests()) + len(b.itemRequests()); got != scans {
				t.Fatalf("frozen continuation re-scanned the upstreams: %d -> %d", scans, got)
			}

			// Implicit paging of the same query also keeps using the stored round.
			third := doJSONRequest(t, handler, http.MethodGet, root+"&StartIndex=2", nil, token)
			if third.Code != http.StatusOK {
				t.Fatalf("implicit frozen continuation status=%d body=%s", third.Code, third.Body.String())
			}
			if total := itemsCatalogTotal(t, compatDecode(t, third.Body.Bytes())); total != 2 {
				t.Fatalf("implicit frozen continuation total = %d, want the frozen 2", total)
			}
			if got := len(a.itemRequests()) + len(b.itemRequests()); got != scans {
				t.Fatalf("implicit frozen continuation re-scanned the upstreams: %d -> %d", scans, got)
			}

			// A new round started after the outage is a lower bound again.
			fresh := doJSONRequest(t, handler, http.MethodGet, root+"&StartIndex=0", nil, token)
			itemsCatalogRequireIncomplete(t, fresh)
			freshPayload := compatDecode(t, fresh.Body.Bytes())
			if names := itemsCatalogNameSet(t, freshPayload); len(names) != 1 || !names["A One"] {
				t.Fatalf("post-outage new round names = %v, want only the online server's item", names)
			}
			if freshRound := itemsCatalogRoundID(t, freshPayload); freshRound == "" || freshRound == roundID {
				t.Fatalf("post-outage round = %q, want a new round distinct from %q", freshRound, roundID)
			}
		})
	})
}
