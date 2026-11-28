package backend

// Continuation-page parental re-check tests (H3).
//
// A local container's frozen browse round stores only member identities; the
// physical copy is resolved again when a later page is hydrated. If the allowed
// copy went offline in between, the failover may select a copy with a different
// parental rating. The continuation page must therefore re-check the newly
// selected copy with the same access/parental helpers the first page used: a
// restricted copy is omitted (and the page marked incomplete, because the frozen
// total was counted with the old copy), while an allowed failover copy is served
// normally.

import (
	"net/http"
	"net/url"
	"testing"
)

// freezeTwoMemberPlaylist creates a playlist for token with the two members in
// the given order, opens its first page (limit 1) and returns the frozen round id
// plus the first page's member id.
func freezeTwoMemberPlaylist(t *testing.T, fixture *localListFixture, token, firstID, secondID string) (playlistID, roundID string) {
	t.Helper()
	playlistID = createLocalPlaylist(t, fixture, token, "Continuation", firstID+","+secondID)
	first := doJSONRequest(t, fixture.handler, http.MethodGet,
		"/Playlists/"+playlistID+"/Items?StartIndex=0&Limit=1", nil, token)
	if first.Code != http.StatusOK {
		t.Fatalf("first page: status=%d body=%s", first.Code, first.Body.String())
	}
	payload := decodeLocalListJSON(t, first)
	roundID, _ = payload["EioBrowseId"].(string)
	if roundID == "" {
		t.Fatalf("first page has no frozen round id: %s", first.Body.String())
	}
	if payload["EioIncompleteResults"] == true {
		t.Fatalf("first page unexpectedly incomplete: %s", first.Body.String())
	}
	return playlistID, roundID
}

func continuationPagePath(playlistID, roundID string) string {
	return "/Playlists/" + playlistID + "/Items?StartIndex=1&Limit=1&EioBrowseId=" + url.QueryEscape(roundID)
}

// TestLocalContainerContinuationRechecksSelectedCopyParental covers the restricted
// failover: page 1 froze a member whose primary copy was allowed, page 2 resolves
// the same member to a restricted copy on the other upstream. The restricted DTO
// must not be returned; the frozen total stays and the page is marked incomplete.
func TestLocalContainerContinuationRechecksSelectedCopyParental(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		// The same item exists on both servers: the primary copy is family-rated, the
		// other copy is restricted.
		fixture.upstreams[0].addItem("movie-m", map[string]any{
			"Name": "Multi", "OfficialRating": "G",
		})
		fixture.upstreams[1].addItem("movie-m", map[string]any{
			"Name": "Multi", "OfficialRating": "R",
		})
		multi := fixture.app.IDStore.GetOrCreateVirtualID("movie-m", fixture.serverIDs[0])
		fixture.app.IDStore.AssociateAdditionalInstance(multi, "movie-m", fixture.serverIDs[1])
		family := fixture.newItemID(0, "movie-family", map[string]any{
			"Name": "Family", "OfficialRating": "G",
		})
		kidToken, _ := createUserWithID(t, fixture, "continuation-kid", "kidpass123", nil, 5)

		playlistID, roundID := freezeTwoMemberPlaylist(t, fixture, kidToken, family, multi)

		// The allowed primary copy disappears; the other copy would be restricted.
		fixture.app.Upstream.GetClient(0).setOffline("test offline during paging")

		second := doJSONRequest(t, fixture.handler, http.MethodGet, continuationPagePath(playlistID, roundID), nil, kidToken)
		if second.Code != http.StatusOK {
			t.Fatalf("second page: status=%d body=%s", second.Code, second.Body.String())
		}
		payload := decodeLocalListJSON(t, second)
		if payload["TotalRecordCount"] != float64(2) {
			t.Fatalf("second page total = %v, want the frozen 2", payload["TotalRecordCount"])
		}
		items := decodeLocalListItems(t, second)
		if len(items) != 0 {
			t.Fatalf("second page returned a member whose newly selected copy is restricted: %#v", items)
		}
		if payload["EioIncompleteResults"] != true {
			t.Fatalf("second page is not marked incomplete after dropping a re-checked member: %s", second.Body.String())
		}
		if second.Header().Get("X-EIO-Results-Incomplete") != "true" {
			t.Fatalf("second page carries no incomplete header: %v", second.Header())
		}
	})
}

// TestLocalContainerContinuationAllowsPermittedFailover proves the re-check does
// not break a legitimate failover: when the newly selected copy is also allowed,
// the continuation page serves it from the other upstream without an incomplete
// marker.
func TestLocalContainerContinuationAllowsPermittedFailover(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		fixture.upstreams[0].addItem("movie-mg", map[string]any{
			"Name": "Multi family", "OfficialRating": "G",
		})
		fixture.upstreams[1].addItem("movie-mg", map[string]any{
			"Name": "Multi family", "OfficialRating": "G",
		})
		multi := fixture.app.IDStore.GetOrCreateVirtualID("movie-mg", fixture.serverIDs[0])
		fixture.app.IDStore.AssociateAdditionalInstance(multi, "movie-mg", fixture.serverIDs[1])
		family := fixture.newItemID(0, "movie-family", map[string]any{
			"Name": "Family", "OfficialRating": "G",
		})
		kidToken, _ := createUserWithID(t, fixture, "continuation-kid-ok", "kidpass123", nil, 5)

		playlistID, roundID := freezeTwoMemberPlaylist(t, fixture, kidToken, family, multi)

		fixture.app.Upstream.GetClient(0).setOffline("test offline during paging")
		fixture.upstreams[1].reset()

		second := doJSONRequest(t, fixture.handler, http.MethodGet, continuationPagePath(playlistID, roundID), nil, kidToken)
		if second.Code != http.StatusOK {
			t.Fatalf("second page: status=%d body=%s", second.Code, second.Body.String())
		}
		payload := decodeLocalListJSON(t, second)
		if payload["TotalRecordCount"] != float64(2) {
			t.Fatalf("second page total = %v, want the frozen 2", payload["TotalRecordCount"])
		}
		items := decodeLocalListItems(t, second)
		if len(items) != 1 || itemIDOf(t, items[0]) != multi {
			t.Fatalf("second page items = %#v, want the failover member %s", items, multi)
		}
		if payload["EioIncompleteResults"] == true {
			t.Fatalf("a fully hydrated failover page must not be marked incomplete: %s", second.Body.String())
		}
		if !containsRequestedPath(fixture.upstreams[1].requestedPaths(), "/Users/user-b/Items/movie-mg") {
			t.Fatalf("the failover copy was not read from server B: %v", fixture.upstreams[1].requestedPaths())
		}
	})
}
