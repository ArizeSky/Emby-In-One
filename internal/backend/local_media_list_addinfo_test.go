package backend

// Official AddToPlaylistInfo contract tests (H2).
//
// Emby's web client calls GET /Playlists/{Id}/AddToPlaylistInfo?Ids=... before
// adding items and expects {ItemCount, ContainsDuplicates}: ContainsDuplicates says
// whether the client has to show its "already in playlist" dialog, and ItemCount
// (the size of the batch the client asked about) only selects that dialog's plural
// wording. The route must work for proxy-local playlists (answered from local
// state, owner-only) and for upstream playlists (translated and forwarded to the
// owning server). The older reverse membership listing stays untouched and is
// covered by local_media_list_routes_test.go.

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// decodeAddToPlaylistInfo decodes and validates the official DTO shape.
func decodeAddToPlaylistInfo(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	payload := decodeLocalListJSON(t, response)
	itemCount, ok := numericInt(payload["ItemCount"])
	if !ok {
		t.Fatalf("AddToPlaylistInfo has no numeric ItemCount: %s", response.Body.String())
	}
	if _, ok := payload["ContainsDuplicates"].(bool); !ok {
		t.Fatalf("AddToPlaylistInfo has no ContainsDuplicates boolean: %s", response.Body.String())
	}
	if itemCount < 0 {
		t.Fatalf("AddToPlaylistInfo ItemCount = %d, want >= 0", itemCount)
	}
	return payload
}

func addToPlaylistInfoPath(playlistID, ids string) string {
	target := "/Playlists/" + playlistID + "/AddToPlaylistInfo"
	if ids != "" {
		target += "?Ids=" + url.QueryEscape(ids)
	}
	return target
}

// TestLocalPlaylistAddToPlaylistInfoOfficialContract covers the local playlist
// answer: official DTO, multi/repeated Ids, alias-family duplicates, client-error
// validation, unknown/private-container 404 and collection rejection.
func TestLocalPlaylistAddToPlaylistInfoOfficialContract(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		itemB := fixture.newItemID(1, "movie-b", nil)
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Queue", itemA)

		response := doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, itemA), nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("member lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		payload := decodeAddToPlaylistInfo(t, response)
		if payload["ItemCount"] != float64(1) || payload["ContainsDuplicates"] != true {
			t.Fatalf("member lookup = %#v, want ItemCount 1 / ContainsDuplicates true", payload)
		}

		// An item that is not a member answers false, not an error; ItemCount still
		// describes the one item the client asked about.
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, itemB), nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("non-member lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		if payload := decodeAddToPlaylistInfo(t, response); payload["ItemCount"] != float64(1) || payload["ContainsDuplicates"] != false {
			t.Fatalf("non-member lookup = %#v, want 1/false", payload)
		}

		// Multiple Ids: only the already-present one counts.
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, itemA+","+itemB), nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("mixed lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		if payload := decodeAddToPlaylistInfo(t, response); payload["ItemCount"] != float64(2) || payload["ContainsDuplicates"] != true {
			t.Fatalf("mixed lookup = %#v, want 2/true", payload)
		}

		// Repeated Ids are accepted and describe one logical item.
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, itemA+","+itemA), nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("repeated Ids lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		if payload := decodeAddToPlaylistInfo(t, response); payload["ItemCount"] != float64(2) || payload["ContainsDuplicates"] != true {
			t.Fatalf("repeated Ids lookup = %#v, want the two requested occurrences and a duplicate", payload)
		}

		// Repeated query parameters are accepted too (some clients do not join).
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Playlists/"+playlistID+"/AddToPlaylistInfo?Ids="+itemA+"&Ids="+itemB, nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("repeated parameter lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		if payload := decodeAddToPlaylistInfo(t, response); payload["ItemCount"] != float64(2) {
			t.Fatalf("repeated parameter lookup = %#v, want ItemCount 2", payload)
		}

		// Duplicate detection follows the verified alias family: the playlist holds
		// one virtual ID of the item and the client asks with the other one.
		fixture.upstreams[0].addItem("movie-dup", nil)
		fixture.upstreams[1].addItem("movie-dup", nil)
		aliasA := fixture.app.IDStore.GetOrCreateVirtualID("movie-dup", fixture.serverIDs[0])
		aliasB := fixture.app.IDStore.GetOrCreateVirtualID("movie-dup", fixture.serverIDs[1])
		fixture.app.IDStore.AssociateAdditionalInstance(aliasA, "movie-dup", fixture.serverIDs[1])
		aliasPlaylist := createLocalPlaylist(t, fixture, fixture.adminToken, "Alias", aliasA)
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(aliasPlaylist, aliasB), nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("alias lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		if payload := decodeAddToPlaylistInfo(t, response); payload["ItemCount"] != float64(1) || payload["ContainsDuplicates"] != true {
			t.Fatalf("alias lookup = %#v, want the alias family to count as a duplicate", payload)
		}

		// Missing / blank / oversized Ids are client errors.
		for _, target := range []string{
			"/Playlists/" + playlistID + "/AddToPlaylistInfo",
			"/Playlists/" + playlistID + "/AddToPlaylistInfo?Ids=",
			"/Playlists/" + playlistID + "/AddToPlaylistInfo?Ids=" + url.QueryEscape(itemA+",,"+itemB),
		} {
			if response := doJSONRequest(t, fixture.handler, http.MethodGet, target, nil, fixture.adminToken); response.Code != http.StatusBadRequest {
				t.Fatalf("%s: status=%d, want 400", target, response.Code)
			}
		}
		oversized := make([]string, 0, localAddToPlaylistInfoMaxIDs+1)
		for index := 0; index <= localAddToPlaylistInfoMaxIDs; index++ {
			oversized = append(oversized, "bogus-id-"+strconv.Itoa(index))
		}
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, strings.Join(oversized, ",")), nil, fixture.adminToken)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("oversized Ids: status=%d, want 400", response.Code)
		}

		// Unknown local playlist, wrong local kind and another account's playlist are
		// all indistinguishable 404s.
		collectionID := createLocalCollection(t, fixture, "Shared", itemA)
		bobToken := fixture.createUser(t, "bob", "bobpass123", nil, 0)
		bobPlaylist := createLocalPlaylist(t, fixture, bobToken, "Bob private", itemA)
		for _, target := range []string{
			addToPlaylistInfoPath("eio_pl_doesnotexist", itemA),
			addToPlaylistInfoPath(collectionID, itemA),
			addToPlaylistInfoPath(bobPlaylist, itemA),
		} {
			if response := doJSONRequest(t, fixture.handler, http.MethodGet, target, nil, fixture.adminToken); response.Code != http.StatusNotFound {
				t.Fatalf("%s: status=%d, want 404", target, response.Code)
			}
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, addToPlaylistInfoPath(bobPlaylist, itemA), nil, bobToken); response.Code != http.StatusOK {
			t.Fatalf("owner lookup: status=%d body=%s", response.Code, response.Body.String())
		}
	})
}

// TestLocalPlaylistAddToPlaylistInfoUpstreamCompat covers the compatibility path:
// an upstream playlist is answered by its own server, with the requested item IDs
// translated to that server's physical copies; untranslatable IDs are not
// duplicates and an offline/forbidden server stays invisible.
func TestLocalPlaylistAddToPlaylistInfoUpstreamCompat(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		itemB := fixture.newItemID(1, "movie-b", nil)
		fixture.upstreams[0].addItem("playlist-a", map[string]any{"Type": "Playlist", "Name": "Upstream list"})
		playlistID := fixture.app.IDStore.GetOrCreateVirtualID("playlist-a", fixture.serverIDs[0])

		response := doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, itemA), nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("upstream playlist lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		payload := decodeAddToPlaylistInfo(t, response)
		if payload["ItemCount"] != float64(1) || payload["ContainsDuplicates"] != true {
			t.Fatalf("upstream playlist lookup = %#v, want the upstream duplicate answer", payload)
		}
		recorded, ok := fixture.upstreams[0].rawRequestContaining("/Playlists/playlist-a/AddToPlaylistInfo")
		if !ok {
			t.Fatalf("upstream did not receive the official lookup: %v", fixture.upstreams[0].requestedPaths())
		}
		if !strings.Contains(recorded, "Ids=movie-a") {
			t.Fatalf("upstream lookup did not carry the translated physical id: %s", recorded)
		}
		if requestedPathContaining(fixture.upstreams[1].requestedPaths(), "/AddToPlaylistInfo") {
			t.Fatalf("server B received the server-A playlist lookup: %v", fixture.upstreams[1].requestedPaths())
		}

		// Only the item that exists on the playlist's server translates; the other
		// server's item cannot be a member there and is not forwarded.
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, itemA+","+itemB), nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("mixed upstream lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		recorded, ok = fixture.upstreams[0].rawRequestContaining("/Playlists/playlist-a/AddToPlaylistInfo?Ids=movie-a")
		if !ok {
			t.Fatalf("mixed lookup did not forward only the translated id: %s", recorded)
		}

		// An item with no copy on the playlist's server is answered locally without
		// an upstream round trip.
		before := countAddToPlaylistInfoRequests(fixture.upstreams[0])
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, itemB), nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("untranslatable lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		if payload := decodeAddToPlaylistInfo(t, response); payload["ItemCount"] != float64(1) || payload["ContainsDuplicates"] != false {
			t.Fatalf("untranslatable lookup = %#v, want 1/false", payload)
		}
		if after := countAddToPlaylistInfoRequests(fixture.upstreams[0]); after != before {
			t.Fatalf("untranslatable lookup still called the upstream: %d -> %d", before, after)
		}

		// Only the official fields leave the proxy.
		fixture.upstreams[0].setAddToPlaylistInfoResponse(map[string]any{
			"ItemCount": 3, "ContainsDuplicates": true, "UpstreamOnlyField": "ignored",
		})
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, itemA), nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("normalized lookup: status=%d body=%s", response.Code, response.Body.String())
		}
		normalized := decodeAddToPlaylistInfo(t, response)
		if normalized["ItemCount"] != float64(3) || normalized["ContainsDuplicates"] != true {
			t.Fatalf("normalized lookup = %#v, want the upstream numbers", normalized)
		}
		if _, exists := normalized["UpstreamOnlyField"]; exists {
			t.Fatalf("upstream-only field leaked through the official DTO: %#v", normalized)
		}

		// Unknown upstream playlist and a playlist on a server this account cannot
		// use are both invisible.
		if response := doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath("deadbeefdeadbeefdeadbeefdeadbeef", itemA), nil, fixture.adminToken); response.Code != http.StatusNotFound {
			t.Fatalf("unknown upstream playlist: status=%d, want 404", response.Code)
		}
		bobToken, _ := createUserWithID(t, fixture, "addinfo-bob", "bobpass123", []string{fixture.serverIDs[1]}, 0)
		if response := doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, itemA), nil, bobToken); response.Code != http.StatusNotFound {
			t.Fatalf("forbidden server playlist: status=%d, want 404", response.Code)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet,
			addToPlaylistInfoPath(playlistID, ""), nil, fixture.adminToken); response.Code != http.StatusBadRequest {
			t.Fatalf("upstream path without Ids: status=%d, want 400", response.Code)
		}
	})
}

// countAddToPlaylistInfoRequests counts how often one upstream served the official
// lookup route (the paths slice stores "METHOD path").
func countAddToPlaylistInfoRequests(upstream *localListUpstream) int {
	count := 0
	for _, path := range upstream.requestedPaths() {
		if strings.HasSuffix(path, "/AddToPlaylistInfo") {
			count++
		}
	}
	return count
}
