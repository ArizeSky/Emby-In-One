package backend

// Directory-discovery tests for proxy-local playlists/collections (H1).
//
// A local container has no physical upstream counterpart, so it can only be found
// through the aggregated directory listing the proxy answers itself. These tests
// create containers and then discover them through the official endpoints a client
// actually calls: GET /Items?IncludeItemTypes=Playlist, the user-scoped directory,
// and the no-type ordinary directory. They also prove the card joins the frozen
// browse round (paging/total contract), that the container ID never reaches an
// upstream, and that the discovered container can be opened and its members played
// from both upstreams across a restart.

import (
	"net/http"
	"net/url"
	"testing"
)

// createLocalPlaylistWithMedia is createLocalPlaylist with an explicit MediaType.
func createLocalPlaylistWithMedia(t *testing.T, fixture *localListFixture, token, name, mediaType, ids string) string {
	t.Helper()
	target := "/Playlists?Name=" + url.QueryEscape(name)
	if mediaType != "" {
		target += "&MediaType=" + url.QueryEscape(mediaType)
	}
	if ids != "" {
		target += "&Ids=" + ids
	}
	response := doJSONRequest(t, fixture.handler, http.MethodPost, target, nil, token)
	if response.Code != http.StatusOK {
		t.Fatalf("create playlist %q: status=%d body=%s", name, response.Code, response.Body.String())
	}
	payload := decodeLocalListJSON(t, response)
	id, _ := payload["Id"].(string)
	if id == "" {
		t.Fatalf("playlist creation response has no Id: %s", response.Body.String())
	}
	return id
}

// createUserWithID creates a regular account and returns its login token and
// server-side user ID (the directory route and the admin update need the latter).
func createUserWithID(t *testing.T, fixture *localListFixture, username, password string, servers []string, maxRating int) (string, string) {
	t.Helper()
	body := map[string]any{
		"username":       username,
		"password":       password,
		"allowedServers": servers,
	}
	if maxRating > 0 {
		body["maxParentalRating"] = maxRating
	}
	created := doAuthJSON(t, fixture.handler, http.MethodPost, "/admin/api/users", body, fixture.adminToken)
	if created.Code != http.StatusCreated {
		t.Fatalf("create user %s: status=%d body=%s", username, created.Code, created.Body.String())
	}
	payload := decodeLocalListJSON(t, created)
	id, _ := payload["id"].(string)
	if id == "" {
		t.Fatalf("created user %s has no id: %s", username, created.Body.String())
	}
	return loginTokenAs(t, fixture.handler, username, password), id
}

// findLocalListCard returns the card whose Id is id, or nil.
func findLocalListCard(t *testing.T, items []map[string]any, id string) map[string]any {
	t.Helper()
	for _, item := range items {
		if itemIDOf(t, item) == id {
			return item
		}
	}
	return nil
}

// requireLocalListCard asserts the card exists and returns it.
func requireLocalListCard(t *testing.T, items []map[string]any, id, what string) map[string]any {
	t.Helper()
	card := findLocalListCard(t, items, id)
	if card == nil {
		t.Fatalf("%s card %s not discovered in %#v", what, id, items)
	}
	return card
}

func localListChildCount(t *testing.T, card map[string]any) int {
	t.Helper()
	count, ok := numericInt(card["ChildCount"])
	if !ok {
		t.Fatalf("card has no numeric ChildCount: %#v", card)
	}
	return count
}

func localListImageTags(t *testing.T, card map[string]any) map[string]any {
	t.Helper()
	tags, ok := card["ImageTags"].(map[string]any)
	if !ok {
		t.Fatalf("card has no ImageTags object: %#v", card)
	}
	return tags
}

// TestLocalContainerDiscoveryAcrossDirectoryEndpoints discovers a personal
// playlist and a shared collection through the official typed directory, the
// user-scoped directory and the no-type ordinary directory, then opens and plays
// the discovered container's two upstream members.
func TestLocalContainerDiscoveryAcrossDirectoryEndpoints(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", map[string]any{
			"Name": "Alpha", "ImageTags": map[string]any{"Primary": "tag-a"},
		})
		itemB := fixture.newItemID(1, "movie-b", map[string]any{
			"Name": "Bravo", "ImageTags": map[string]any{"Primary": "tag-b"},
		})
		playlistID := createLocalPlaylistWithMedia(t, fixture, fixture.adminToken, "Queue", "Video", itemA+","+itemB)
		// A playlist created the official-client way carries no MediaType of its own;
		// the card derives it from the cover member so the official DTO still has one.
		inferredID := createLocalPlaylist(t, fixture, fixture.adminToken, "Inferred", itemA)
		collectionID := createLocalCollection(t, fixture, "Shared", itemA+","+itemB)
		adminID := fixture.app.Auth.ProxyUserID()

		// /Items?IncludeItemTypes=Playlist returns the personal playlist card with the
		// official BaseItemDto shape and no collection.
		response := doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Items?IncludeItemTypes=Playlist&Recursive=true", nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("typed playlist directory: status=%d body=%s", response.Code, response.Body.String())
		}
		items := decodeLocalListItems(t, response)
		card := requireLocalListCard(t, items, playlistID, "playlist")
		if card["Type"] != "Playlist" || card["Name"] != "Queue" {
			t.Fatalf("playlist card = %#v", card)
		}
		if card["MediaType"] != "Video" {
			t.Fatalf("playlist card MediaType = %v, want Video", card["MediaType"])
		}
		if got := localListChildCount(t, card); got != 2 {
			t.Fatalf("playlist card ChildCount = %d, want 2", got)
		}
		if tags := localListImageTags(t, card); tags["Primary"] != "tag-a" {
			t.Fatalf("playlist card cover tags = %#v, want the first member's tag-a", tags)
		}
		if _, ok := card["UserData"].(map[string]any); !ok {
			t.Fatalf("playlist card has no UserData block: %#v", card)
		}
		if findLocalListCard(t, items, collectionID) != nil {
			t.Fatalf("IncludeItemTypes=Playlist returned the collection too: %#v", items)
		}
		if inferred := requireLocalListCard(t, items, inferredID, "playlist"); inferred["MediaType"] != "Video" {
			t.Fatalf("playlist card MediaType was not derived from the cover member: %#v", inferred)
		}

		// The user-scoped directory is the other official entry point.
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Users/"+adminID+"/Items?IncludeItemTypes=BoxSet&Recursive=true", nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("user directory BoxSet: status=%d body=%s", response.Code, response.Body.String())
		}
		boxSet := requireLocalListCard(t, decodeLocalListItems(t, response), collectionID, "collection")
		if boxSet["Type"] != "BoxSet" || boxSet["Name"] != "Shared" {
			t.Fatalf("collection card = %#v", boxSet)
		}
		if got := localListChildCount(t, boxSet); got != 2 {
			t.Fatalf("collection card ChildCount = %d, want 2", got)
		}
		if tags := localListImageTags(t, boxSet); tags["Primary"] != "tag-a" {
			t.Fatalf("collection cover tags = %#v, want the first visible member's tag-a", tags)
		}
		if _, exists := boxSet["MediaType"]; exists {
			t.Fatalf("a BoxSet card must not carry a media type: %#v", boxSet)
		}

		// The no-type ordinary directory must still discover both containers.
		response = doJSONRequest(t, fixture.handler, http.MethodGet, "/Items?Recursive=true", nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("no-type directory: status=%d body=%s", response.Code, response.Body.String())
		}
		ordinary := decodeLocalListItems(t, response)
		requireLocalListCard(t, ordinary, playlistID, "playlist")
		requireLocalListCard(t, ordinary, collectionID, "collection")

		// A type filter that names neither container type must not admit them, and a
		// MediaTypes filter must not admit a playlist with a different media type.
		for _, target := range []string{
			"/Items?IncludeItemTypes=Movie&Recursive=true",
			"/Items?IncludeItemTypes=Playlist&MediaTypes=Audio&Recursive=true",
		} {
			response = doJSONRequest(t, fixture.handler, http.MethodGet, target, nil, fixture.adminToken)
			if response.Code != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", target, response.Code, response.Body.String())
			}
			filtered := decodeLocalListItems(t, response)
			if findLocalListCard(t, filtered, playlistID) != nil || findLocalListCard(t, filtered, collectionID) != nil {
				t.Fatalf("%s admitted a local container: %#v", target, filtered)
			}
		}

		// The local container ID was answered locally and never forwarded.
		for index, upstream := range fixture.upstreams {
			paths := upstream.requestedPaths()
			if requestedPathContaining(paths, playlistID) || requestedPathContaining(paths, collectionID) {
				t.Fatalf("upstream %d received a local container id: %v", index, paths)
			}
		}

		// Open the discovered container, read its members and play each member from
		// the upstream that owns it.
		detail := doJSONRequest(t, fixture.handler, http.MethodGet, "/Items/"+playlistID, nil, fixture.adminToken)
		if detail.Code != http.StatusOK {
			t.Fatalf("discovered playlist detail: status=%d body=%s", detail.Code, detail.Body.String())
		}
		if payload := decodeLocalListJSON(t, detail); payload["Type"] != "Playlist" || localListChildCount(t, payload) != 2 {
			t.Fatalf("discovered playlist detail = %#v", payload)
		} else if payload["MediaType"] != "Video" {
			t.Fatalf("discovered playlist detail MediaType = %v, want the stored Video", payload["MediaType"])
		}
		members := doJSONRequest(t, fixture.handler, http.MethodGet, containerParentPath(playlistID), nil, fixture.adminToken)
		if members.Code != http.StatusOK {
			t.Fatalf("discovered playlist members: status=%d body=%s", members.Code, members.Body.String())
		}
		if decoded := decodeLocalListItems(t, members); len(decoded) != 2 {
			t.Fatalf("discovered playlist members = %#v, want two", decoded)
		}

		for _, upstream := range fixture.upstreams {
			upstream.reset()
		}
		if playback := doJSONRequest(t, fixture.handler, http.MethodGet, "/Items/"+itemA+"/PlaybackInfo", nil, fixture.adminToken); playback.Code != http.StatusOK {
			t.Fatalf("member A PlaybackInfo: status=%d body=%s", playback.Code, playback.Body.String())
		}
		if playback := doJSONRequest(t, fixture.handler, http.MethodGet, "/Items/"+itemB+"/PlaybackInfo", nil, fixture.adminToken); playback.Code != http.StatusOK {
			t.Fatalf("member B PlaybackInfo: status=%d body=%s", playback.Code, playback.Body.String())
		}
		if !containsRequestedPath(fixture.upstreams[0].requestedPaths(), "/Items/movie-a/PlaybackInfo") {
			t.Fatalf("server A did not receive the member playback: %v", fixture.upstreams[0].requestedPaths())
		}
		if !containsRequestedPath(fixture.upstreams[1].requestedPaths(), "/Items/movie-b/PlaybackInfo") {
			t.Fatalf("server B did not receive the member playback: %v", fixture.upstreams[1].requestedPaths())
		}
	})
}

// TestLocalContainerDiscoveryJoinsFrozenDirectoryRound proves the container cards
// are part of the frozen directory round: a container created between two pages
// does not grow the current round, while a fresh first page sees it.
func TestLocalContainerDiscoveryJoinsFrozenDirectoryRound(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		first := createLocalPlaylist(t, fixture, fixture.adminToken, "First", itemA)
		second := createLocalPlaylist(t, fixture, fixture.adminToken, "Second", itemA)

		response := doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Items?IncludeItemTypes=Playlist&Recursive=true&StartIndex=0&Limit=1", nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("first page: status=%d body=%s", response.Code, response.Body.String())
		}
		payload := decodeLocalListJSON(t, response)
		if payload["TotalRecordCount"] != float64(2) {
			t.Fatalf("first page total = %v, want 2", payload["TotalRecordCount"])
		}
		items := decodeLocalListItems(t, response)
		if len(items) != 1 {
			t.Fatalf("first page length = %d, want 1", len(items))
		}
		firstID, _ := items[0]["Id"].(string)
		roundID, _ := payload["EioBrowseId"].(string)
		if roundID == "" {
			t.Fatalf("first page has no frozen round id: %s", response.Body.String())
		}

		third := createLocalPlaylist(t, fixture, fixture.adminToken, "Third", itemA)
		if third == first || third == second {
			t.Fatalf("new playlist reused an existing id")
		}

		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Items?IncludeItemTypes=Playlist&Recursive=true&StartIndex=1&Limit=1&EioBrowseId="+url.QueryEscape(roundID),
			nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("second page: status=%d body=%s", response.Code, response.Body.String())
		}
		payload = decodeLocalListJSON(t, response)
		if payload["TotalRecordCount"] != float64(2) {
			t.Fatalf("second page total = %v, want the frozen 2", payload["TotalRecordCount"])
		}
		secondPage := decodeLocalListItems(t, response)
		if len(secondPage) != 1 {
			t.Fatalf("second page length = %d, want 1", len(secondPage))
		}
		if itemIDOf(t, secondPage[0]) == firstID {
			t.Fatalf("second page repeated the first page's container")
		}
		if findLocalListCard(t, secondPage, third) != nil {
			t.Fatalf("second page grew by the playlist created after the round was frozen: %#v", secondPage)
		}

		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Items?IncludeItemTypes=Playlist&Recursive=true&StartIndex=0&Limit=1", nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("fresh first page: status=%d body=%s", response.Code, response.Body.String())
		}
		if payload := decodeLocalListJSON(t, response); payload["TotalRecordCount"] != float64(3) {
			t.Fatalf("fresh first page total = %v, want 3", payload["TotalRecordCount"])
		}
	})
}

// TestLocalContainerDiscoveryPermissionsAndCollectionScope covers the visibility
// rules of the local candidates: personal playlists are owner-only, shared
// collections are visible to every account but their counts and cover follow the
// reading account's grants and parental policy, and a permission change is
// reflected by the next (new) round.
func TestLocalContainerDiscoveryPermissionsAndCollectionScope(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", map[string]any{
			"Name": "Family", "OfficialRating": "G", "ImageTags": map[string]any{"Primary": "tag-a"},
		})
		itemB := fixture.newItemID(1, "movie-b", map[string]any{
			"Name": "Restricted", "OfficialRating": "R", "ImageTags": map[string]any{"Primary": "tag-b"},
		})
		playlistID := createLocalPlaylistWithMedia(t, fixture, fixture.adminToken, "Admin queue", "Video", itemA)
		collectionID := createLocalCollection(t, fixture, "Shared", itemA+","+itemB)
		bobToken, _ := createUserWithID(t, fixture, "discovery-bob", "bobpass123", nil, 0)
		kidToken, kidID := createUserWithID(t, fixture, "discovery-kid", "kidpass123", nil, 5)

		// Bob sees the shared collection, never another account's playlist.
		response := doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Items?IncludeItemTypes=Playlist&Recursive=true", nil, bobToken)
		if response.Code != http.StatusOK {
			t.Fatalf("bob playlist directory: status=%d body=%s", response.Code, response.Body.String())
		}
		if findLocalListCard(t, decodeLocalListItems(t, response), playlistID) != nil {
			t.Fatalf("another account's playlist was discovered")
		}
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Items?IncludeItemTypes=BoxSet&Recursive=true", nil, bobToken)
		if response.Code != http.StatusOK {
			t.Fatalf("bob collection directory: status=%d body=%s", response.Code, response.Body.String())
		}
		bobCollection := requireLocalListCard(t, decodeLocalListItems(t, response), collectionID, "collection")
		if got := localListChildCount(t, bobCollection); got != 2 {
			t.Fatalf("bob collection ChildCount = %d, want 2", got)
		}

		// A restricted account sees the collection, but only its visible member is
		// counted and used as the cover.
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Items?IncludeItemTypes=BoxSet&Recursive=true", nil, kidToken)
		if response.Code != http.StatusOK {
			t.Fatalf("kid collection directory: status=%d body=%s", response.Code, response.Body.String())
		}
		kidCollection := requireLocalListCard(t, decodeLocalListItems(t, response), collectionID, "collection")
		if got := localListChildCount(t, kidCollection); got != 1 {
			t.Fatalf("kid collection ChildCount = %d, want 1 (only the G member)", got)
		}
		if tags := localListImageTags(t, kidCollection); tags["Primary"] != "tag-a" {
			t.Fatalf("kid collection cover tags = %#v, want the visible member's tag-a", tags)
		}

		// The account loses server A: the next round (a different policy view) only
		// reaches the restricted server-B member, which its parental ceiling hides.
		updated := doAuthJSON(t, fixture.handler, http.MethodPut, "/admin/api/users/"+kidID, map[string]any{
			"allowedServers": []string{fixture.serverIDs[1]},
		}, fixture.adminToken)
		if updated.Code != http.StatusOK {
			t.Fatalf("update kid servers: status=%d body=%s", updated.Code, updated.Body.String())
		}
		response = doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Items?IncludeItemTypes=BoxSet&Recursive=true", nil, kidToken)
		if response.Code != http.StatusOK {
			t.Fatalf("kid collection directory after permission change: status=%d body=%s", response.Code, response.Body.String())
		}
		afterChange := requireLocalListCard(t, decodeLocalListItems(t, response), collectionID, "collection")
		if got := localListChildCount(t, afterChange); got != 0 {
			t.Fatalf("kid collection ChildCount after permission change = %d, want 0", got)
		}
		if _, exists := afterChange["ImageTags"]; exists {
			t.Fatalf("collection advertises a cover with no visible member: %#v", afterChange)
		}
	})
}

// TestLocalContainerDiscoverySurvivesRestart creates a playlist through the HTTP
// surface, restarts the process on the same data directory and discovers, opens
// and pages it again.
func TestLocalContainerDiscoverySurvivesRestart(t *testing.T) {
	upstream := newLocalListUpstream(t, "a")
	dir := prepareTempWorkspace(t, singleUpstreamConfig(upstream.server.URL), nil)
	chdirForTest(t, dir)

	firstApp, err := NewApp()
	if err != nil {
		t.Fatalf("first NewApp: %v", err)
	}
	firstHandler := firstApp.Handler()
	clients := firstApp.Upstream.Clients()
	if len(clients) != 1 {
		t.Fatalf("expected one upstream client, got %d", len(clients))
	}
	upstream.addItem("movie-a", map[string]any{"Name": "Alpha"})
	itemID := firstApp.IDStore.GetOrCreateVirtualID("movie-a", clients[0].ID)
	firstToken := loginTokenAs(t, firstHandler, "admin", "secret")
	created := doJSONRequest(t, firstHandler, http.MethodPost,
		"/Playlists?Name=Restart%20queue&MediaType=Video&Ids="+itemID, nil, firstToken)
	if created.Code != http.StatusOK {
		t.Fatalf("create playlist: status=%d body=%s", created.Code, created.Body.String())
	}
	playlistID, _ := decodeLocalListJSON(t, created)["Id"].(string)
	if playlistID == "" {
		t.Fatalf("created playlist has no id: %s", created.Body.String())
	}
	if err := firstApp.Close(); err != nil {
		t.Fatalf("close first app: %v", err)
	}

	secondApp, err := NewApp()
	if err != nil {
		t.Fatalf("second NewApp: %v", err)
	}
	t.Cleanup(func() { _ = secondApp.Close() })
	secondHandler := secondApp.Handler()
	secondToken := loginTokenAs(t, secondHandler, "admin", "secret")

	response := doJSONRequest(t, secondHandler, http.MethodGet,
		"/Items?IncludeItemTypes=Playlist&Recursive=true", nil, secondToken)
	if response.Code != http.StatusOK {
		t.Fatalf("playlist directory after restart: status=%d body=%s", response.Code, response.Body.String())
	}
	if requireLocalListCard(t, decodeLocalListItems(t, response), playlistID, "playlist")["Name"] != "Restart queue" {
		t.Fatalf("restored playlist card has the wrong name: %s", response.Body.String())
	}
	detail := doJSONRequest(t, secondHandler, http.MethodGet, "/Items/"+playlistID, nil, secondToken)
	if detail.Code != http.StatusOK {
		t.Fatalf("restored playlist detail: status=%d body=%s", detail.Code, detail.Body.String())
	}
	members := doJSONRequest(t, secondHandler, http.MethodGet, containerParentPath(playlistID), nil, secondToken)
	if members.Code != http.StatusOK {
		t.Fatalf("restored playlist members: status=%d body=%s", members.Code, members.Body.String())
	}
	decoded := decodeLocalListItems(t, members)
	if len(decoded) != 1 || itemIDOf(t, decoded[0]) != itemID {
		t.Fatalf("restored playlist members = %#v, want the persisted virtual ID", decoded)
	}
}
