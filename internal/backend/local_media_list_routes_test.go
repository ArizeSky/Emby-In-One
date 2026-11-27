package backend

// HTTP contract tests for proxy-local playlists and shared collections
// (execution package H). These exercise the official Playlist/Collection member
// surfaces, the parent/detail/image routing of local container IDs, per-user
// visibility filtering and the "local ID never reaches an upstream" invariant.
//
// The shared fake upstreams are defined in local_media_lists_test_helpers_test.go.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func createLocalPlaylist(t *testing.T, fixture *localListFixture, token, name, ids string) string {
	t.Helper()
	target := "/Playlists?Name=" + url.QueryEscape(name)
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

func createLocalCollection(t *testing.T, fixture *localListFixture, name, ids string) string {
	t.Helper()
	target := "/Collections?Name=" + url.QueryEscape(name)
	if ids != "" {
		target += "&Ids=" + ids
	}
	response := doJSONRequest(t, fixture.handler, http.MethodPost, target, nil, fixture.adminToken)
	if response.Code != http.StatusOK {
		t.Fatalf("create collection %q: status=%d body=%s", name, response.Code, response.Body.String())
	}
	payload := decodeLocalListJSON(t, response)
	id, _ := payload["Id"].(string)
	if id == "" {
		t.Fatalf("collection creation response has no Id: %s", response.Body.String())
	}
	return id
}

// TestLocalPlaylistCrudAndPaging covers create, duplicate members, PlaylistItemId,
// frozen paging, move (valid/invalid/cross-container) and both remove spellings.
func TestLocalPlaylistCrudAndPaging(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", map[string]any{"Name": "Alpha"})
		itemB := fixture.newItemID(1, "movie-b", map[string]any{"Name": "Bravo"})
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Queue", itemA)

		detail := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+playlistID, nil, fixture.adminToken)
		if detail.Code != http.StatusOK {
			t.Fatalf("playlist detail: status=%d body=%s", detail.Code, detail.Body.String())
		}
		detailPayload := decodeLocalListJSON(t, detail)
		if detailPayload["Type"] != "Playlist" || detailPayload["Name"] != "Queue" {
			t.Fatalf("playlist detail payload = %#v", detailPayload)
		}
		if detailPayload["ChildCount"] != float64(1) {
			t.Fatalf("playlist detail ChildCount = %v, want 1", detailPayload["ChildCount"])
		}

		// The same item may be added twice to a personal playlist.
		added := doJSONRequest(t, fixture.handler, http.MethodPost,
			"/Playlists/"+playlistID+"/Items?Ids="+itemA+","+itemB, nil, fixture.adminToken)
		if added.Code != http.StatusOK {
			t.Fatalf("add items: status=%d body=%s", added.Code, added.Body.String())
		}
		if payload := decodeLocalListJSON(t, added); payload["ItemAddedCount"] != float64(2) {
			t.Fatalf("add items payload = %#v, want ItemAddedCount 2", payload)
		}

		firstPage := doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Playlists/"+playlistID+"/Items?StartIndex=0&Limit=2", nil, fixture.adminToken)
		if firstPage.Code != http.StatusOK {
			t.Fatalf("first page: status=%d body=%s", firstPage.Code, firstPage.Body.String())
		}
		firstPayload := decodeLocalListJSON(t, firstPage)
		if firstPayload["TotalRecordCount"] != float64(3) {
			t.Fatalf("first page total = %v, want 3", firstPayload["TotalRecordCount"])
		}
		firstItems := decodeLocalListItems(t, firstPage)
		if len(firstItems) != 2 {
			t.Fatalf("first page length=%d, want 2", len(firstItems))
		}
		seenEntryIDs := map[string]bool{}
		for _, item := range firstItems {
			entryID, _ := item["PlaylistItemId"].(string)
			if entryID == "" {
				t.Fatalf("playlist member has no PlaylistItemId: %#v", item)
			}
			if seenEntryIDs[entryID] {
				t.Fatalf("duplicate PlaylistItemId %q", entryID)
			}
			seenEntryIDs[entryID] = true
		}
		roundID, _ := firstPayload["EioBrowseId"].(string)
		if roundID == "" {
			t.Fatalf("first page has no frozen browse id: %s", firstPage.Body.String())
		}
		secondPage := doJSONRequest(t, fixture.handler, http.MethodGet,
			"/Playlists/"+playlistID+"/Items?StartIndex=2&Limit=2&EioBrowseId="+url.QueryEscape(roundID), nil, fixture.adminToken)
		if secondPage.Code != http.StatusOK {
			t.Fatalf("second page: status=%d body=%s", secondPage.Code, secondPage.Body.String())
		}
		secondItems := decodeLocalListItems(t, secondPage)
		if len(secondItems) != 1 {
			t.Fatalf("second page length=%d, want 1", len(secondItems))
		}
		if payload := decodeLocalListJSON(t, secondPage); payload["TotalRecordCount"] != float64(3) {
			t.Fatalf("second page total = %v, want 3", payload["TotalRecordCount"])
		}

		snapshot, err := fixture.app.LocalMediaLists.Get(playlistID)
		if err != nil {
			t.Fatalf("read playlist snapshot: %v", err)
		}
		firstEntry := snapshot.Entries[0]
		move := doJSONRequest(t, fixture.handler, http.MethodPost,
			"/Playlists/"+playlistID+"/Items/"+firstEntry.ID+"/Move/2", nil, fixture.adminToken)
		if move.Code != http.StatusNoContent {
			t.Fatalf("move: status=%d body=%s", move.Code, move.Body.String())
		}
		movedSnapshot, err := fixture.app.LocalMediaLists.Get(playlistID)
		if err != nil {
			t.Fatalf("read moved snapshot: %v", err)
		}
		if movedSnapshot.Entries[2].ID != firstEntry.ID {
			t.Fatalf("moved entry is not at index 2: %#v", movedSnapshot.Entries)
		}
		outOfRange := doJSONRequest(t, fixture.handler, http.MethodPost,
			"/Playlists/"+playlistID+"/Items/"+firstEntry.ID+"/Move/99", nil, fixture.adminToken)
		if outOfRange.Code != http.StatusBadRequest {
			t.Fatalf("out-of-range move: status=%d, want 400", outOfRange.Code)
		}

		otherPlaylist := createLocalPlaylist(t, fixture, fixture.adminToken, "Other", itemB)
		otherSnapshot, err := fixture.app.LocalMediaLists.Get(otherPlaylist)
		if err != nil {
			t.Fatalf("read other playlist: %v", err)
		}
		crossMove := doJSONRequest(t, fixture.handler, http.MethodPost,
			"/Playlists/"+playlistID+"/Items/"+otherSnapshot.Entries[0].ID+"/Move/0", nil, fixture.adminToken)
		if crossMove.Code != http.StatusBadRequest {
			t.Fatalf("cross-container move: status=%d, want 400", crossMove.Code)
		}

		removeEntryID := movedSnapshot.Entries[0].ID
		remove := doJSONRequest(t, fixture.handler, http.MethodDelete,
			"/Playlists/"+playlistID+"/Items?EntryIds="+removeEntryID, nil, fixture.adminToken)
		if remove.Code != http.StatusNoContent {
			t.Fatalf("remove entry: status=%d body=%s", remove.Code, remove.Body.String())
		}
		aliasEntryID := movedSnapshot.Entries[1].ID
		postRemove := doJSONRequest(t, fixture.handler, http.MethodPost,
			"/Playlists/"+playlistID+"/Items/Delete?EntryIds="+aliasEntryID, nil, fixture.adminToken)
		if postRemove.Code != http.StatusNoContent {
			t.Fatalf("post-delete alias: status=%d body=%s", postRemove.Code, postRemove.Body.String())
		}
		finalSnapshot, err := fixture.app.LocalMediaLists.Get(playlistID)
		if err != nil {
			t.Fatalf("read final snapshot: %v", err)
		}
		if len(finalSnapshot.Entries) != 1 {
			t.Fatalf("final entries=%d, want 1", len(finalSnapshot.Entries))
		}
	})
}

// TestLocalPlaylistOwnershipIsInvisibleToOthers covers the private-container
// contract: another account (including the administrator) gets 404, not 403.
func TestLocalPlaylistOwnershipIsInvisibleToOthers(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		bobToken := fixture.createUser(t, "bob", "bobpass123", nil, 0)
		bobPlaylist := createLocalPlaylist(t, fixture, bobToken, "Bob private", itemA)

		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+bobPlaylist, nil, fixture.adminToken); response.Code != http.StatusNotFound {
			t.Fatalf("admin reading bob's playlist: status=%d, want 404", response.Code)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+bobPlaylist+"/Items", nil, fixture.adminToken); response.Code != http.StatusNotFound {
			t.Fatalf("admin listing bob's playlist: status=%d, want 404", response.Code)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodDelete, "/Playlists/"+bobPlaylist, nil, fixture.adminToken); response.Code != http.StatusNotFound {
			t.Fatalf("admin deleting bob's playlist: status=%d, want 404", response.Code)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+bobPlaylist, nil, bobToken); response.Code != http.StatusOK {
			t.Fatalf("owner reading own playlist: status=%d body=%s", response.Code, response.Body.String())
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/not-a-local-id", nil, bobToken); response.Code != http.StatusNotFound {
			t.Fatalf("unknown playlist: status=%d, want 404", response.Code)
		}
	})
}

// TestLocalPlaylistCreateRejectsInvalidBatchAtomically proves a bad initial item
// refuses the whole creation instead of writing a partial playlist.
func TestLocalPlaylistCreateRejectsInvalidBatchAtomically(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		response := doJSONRequest(t, fixture.handler, http.MethodPost,
			"/Playlists?Name=Broken&Ids="+itemA+",unknown-item", nil, fixture.adminToken)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("mixed valid/invalid create: status=%d, want 400", response.Code)
		}
		adminID := fixture.app.Auth.ProxyUserID()
		snapshots, err := fixture.app.LocalMediaLists.ListsByOwner(adminID, localMediaListKindPlaylist)
		if err != nil {
			t.Fatalf("list playlists: %v", err)
		}
		if len(snapshots) != 0 {
			t.Fatalf("invalid batch left %d playlist(s) behind", len(snapshots))
		}
		// A local container may not be nested into another local container.
		parent := createLocalPlaylist(t, fixture, fixture.adminToken, "Parent", itemA)
		nested := doJSONRequest(t, fixture.handler, http.MethodPost,
			"/Playlists?Name=Nested&Ids="+parent, nil, fixture.adminToken)
		if nested.Code != http.StatusBadRequest {
			t.Fatalf("nested local container: status=%d, want 400", nested.Code)
		}
	})
}

// TestLocalContainerReadPathsStayLocal covers detail, image and ParentId
// directory reads: they answer from local state, and the container ID never
// appears in an upstream request path.
func TestLocalContainerReadPathsStayLocal(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", map[string]any{"Name": "Alpha"})
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Queue", itemA)
		for _, upstream := range fixture.upstreams {
			upstream.reset()
		}

		detail := doJSONRequest(t, fixture.handler, http.MethodGet, "/Items/"+playlistID, nil, fixture.adminToken)
		if detail.Code != http.StatusOK {
			t.Fatalf("item detail for local playlist: status=%d body=%s", detail.Code, detail.Body.String())
		}
		if payload := decodeLocalListJSON(t, detail); payload["Type"] != "Playlist" || payload["Id"] != playlistID {
			t.Fatalf("local playlist detail = %#v", payload)
		}

		items := doJSONRequest(t, fixture.handler, http.MethodGet, containerParentPath(playlistID), nil, fixture.adminToken)
		if items.Code != http.StatusOK {
			t.Fatalf("parent listing: status=%d body=%s", items.Code, items.Body.String())
		}
		payload := decodeLocalListJSON(t, items)
		if payload["TotalRecordCount"] != float64(1) {
			t.Fatalf("parent listing total = %v, want 1", payload["TotalRecordCount"])
		}
		entries := decodeLocalListItems(t, items)
		if len(entries) != 1 || itemIDOf(t, entries[0]) != itemA {
			t.Fatalf("parent listing entries = %#v", entries)
		}
		if entryID, _ := entries[0]["PlaylistItemId"].(string); entryID == "" {
			t.Fatalf("parent listing member has no PlaylistItemId: %#v", entries[0])
		}

		image := doJSONRequest(t, fixture.handler, http.MethodGet, "/Items/"+playlistID+"/Images/Primary", nil, fixture.adminToken)
		if image.Code != http.StatusOK {
			t.Fatalf("container image: status=%d body=%s", image.Code, image.Body.String())
		}

		for index, upstream := range fixture.upstreams {
			paths := upstream.requestedPaths()
			if requestedPathContaining(paths, playlistID) {
				t.Fatalf("upstream %d received a local container id: %v", index, paths)
			}
		}
		if !containsRequestedPath(fixture.upstreams[0].requestedPaths(), "/Users/user-a/Items/movie-a") {
			t.Fatalf("upstream A did not serve the member detail: %v", fixture.upstreams[0].requestedPaths())
		}
		if !containsRequestedPath(fixture.upstreams[0].requestedPaths(), "/Items/movie-a/Images/Primary") {
			t.Fatalf("upstream A did not serve the cover image: %v", fixture.upstreams[0].requestedPaths())
		}
	})
}

// TestLocalPlaylistVisibilityFiltersHiddenMembers covers the parental filter and
// the cover rule: an unauthorized member is absent from items, totals and cover.
func TestLocalPlaylistVisibilityFiltersHiddenMembers(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		restrictedItem := fixture.newItemID(0, "movie-r", map[string]any{"Name": "Rated R", "OfficialRating": "R"})
		familyItem := fixture.newItemID(0, "movie-g", map[string]any{"Name": "Rated G", "OfficialRating": "G"})
		restrictedToken := fixture.createUser(t, "kid", "kidpass123", nil, 5)

		playlistID := createLocalPlaylist(t, fixture, restrictedToken, "Kid list", restrictedItem+","+familyItem)
		items := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+playlistID+"/Items", nil, restrictedToken)
		if items.Code != http.StatusOK {
			t.Fatalf("restricted playlist items: status=%d body=%s", items.Code, items.Body.String())
		}
		payload := decodeLocalListJSON(t, items)
		if payload["TotalRecordCount"] != float64(1) {
			t.Fatalf("restricted total = %v, want 1 (only the G item)", payload["TotalRecordCount"])
		}
		entries := decodeLocalListItems(t, items)
		if len(entries) != 1 || itemIDOf(t, entries[0]) != familyItem {
			t.Fatalf("restricted entries = %#v", entries)
		}

		collectionID := createLocalCollection(t, fixture, "Shared", restrictedItem+","+familyItem)
		collectionItems := doJSONRequest(t, fixture.handler, http.MethodGet, containerParentPath(collectionID), nil, restrictedToken)
		if collectionItems.Code != http.StatusOK {
			t.Fatalf("restricted collection read: status=%d body=%s", collectionItems.Code, collectionItems.Body.String())
		}
		if collectionPayload := decodeLocalListJSON(t, collectionItems); collectionPayload["TotalRecordCount"] != float64(1) {
			t.Fatalf("restricted collection total = %v, want 1", collectionPayload["TotalRecordCount"])
		}

		for _, upstream := range fixture.upstreams {
			upstream.reset()
		}
		cover := doJSONRequest(t, fixture.handler, http.MethodGet, "/Items/"+collectionID+"/Images/Primary", nil, restrictedToken)
		if cover.Code != http.StatusOK {
			t.Fatalf("restricted cover: status=%d body=%s", cover.Code, cover.Body.String())
		}
		if requestedPathContaining(fixture.upstreams[0].requestedPaths(), "/Items/movie-r/Images/") {
			t.Fatalf("cover leaked the hidden member: %v", fixture.upstreams[0].requestedPaths())
		}
		if !requestedPathContaining(fixture.upstreams[0].requestedPaths(), "/Items/movie-g/Images/") {
			t.Fatalf("cover did not use the visible member: %v", fixture.upstreams[0].requestedPaths())
		}
	})
}

// TestLocalPlaylistAddToPlaylistInfoListsMembership covers the add-to-playlist
// membership lookup: only the caller's playlists that already contain the item,
// each with the matching PlaylistItemId.
func TestLocalPlaylistAddToPlaylistInfoListsMembership(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		itemB := fixture.newItemID(1, "movie-b", nil)
		first := createLocalPlaylist(t, fixture, fixture.adminToken, "First", itemA)
		second := createLocalPlaylist(t, fixture, fixture.adminToken, "Second", itemA)
		createLocalPlaylist(t, fixture, fixture.adminToken, "Without", itemB)

		info := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/AddToPlaylistInfo/"+itemA, nil, fixture.adminToken)
		if info.Code != http.StatusOK {
			t.Fatalf("add-to-playlist info: status=%d body=%s", info.Code, info.Body.String())
		}
		payload := decodeLocalListJSON(t, info)
		if payload["TotalRecordCount"] != float64(2) {
			t.Fatalf("membership total = %v, want 2", payload["TotalRecordCount"])
		}
		items := decodeLocalListItems(t, info)
		found := map[string]bool{}
		for _, item := range items {
			id, _ := item["Id"].(string)
			found[id] = true
			if entryID, _ := item["PlaylistItemId"].(string); entryID == "" {
				t.Fatalf("membership entry has no PlaylistItemId: %#v", item)
			}
			if item["Type"] != "Playlist" {
				t.Fatalf("membership entry type = %v, want Playlist", item["Type"])
			}
		}
		if !found[first] || !found[second] || len(found) != 2 {
			t.Fatalf("membership lists = %#v, want %s and %s", found, first, second)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/AddToPlaylistInfo/unknown-item", nil, fixture.adminToken); response.Code != http.StatusNotFound {
			t.Fatalf("unknown item info: status=%d, want 404", response.Code)
		}
	})
}

// TestLocalCollectionsAdminOnlyDedupeAndPerUserVisibility covers the shared
// collection contract: admin-only writes, alias-family dedupe, per-user member
// filtering, remove-by-alias and the explicit 501 provider stubs.
func TestLocalCollectionsAdminOnlyDedupeAndPerUserVisibility(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", map[string]any{"Name": "Alpha"})
		itemB := fixture.newItemID(1, "movie-b", map[string]any{"Name": "Bravo"})
		// Two virtual ids of the same media item: the collection must fold them
		// into one logical member by verified alias family.
		aliasA := fixture.app.IDStore.GetOrCreateVirtualID("movie-dup", fixture.serverIDs[0])
		aliasB := fixture.app.IDStore.GetOrCreateVirtualID("movie-dup", fixture.serverIDs[1])
		fixture.app.IDStore.AssociateAdditionalInstance(aliasA, "movie-dup", fixture.serverIDs[1])
		fixture.upstreams[0].addItem("movie-dup", map[string]any{"Name": "Duplicate"})
		fixture.upstreams[1].addItem("movie-dup", map[string]any{"Name": "Duplicate"})

		bobToken := fixture.createUser(t, "bob", "bobpass123", nil, 0)
		if response := doJSONRequest(t, fixture.handler, http.MethodPost, "/Collections?Name=No", nil, bobToken); response.Code != http.StatusForbidden {
			t.Fatalf("regular user creating a collection: status=%d, want 403", response.Code)
		}

		collectionID := createLocalCollection(t, fixture, "Shared", aliasA+","+aliasB)
		adminItems := doJSONRequest(t, fixture.handler, http.MethodGet, containerParentPath(collectionID), nil, fixture.adminToken)
		if adminItems.Code != http.StatusOK {
			t.Fatalf("admin collection read: status=%d body=%s", adminItems.Code, adminItems.Body.String())
		}
		if payload := decodeLocalListJSON(t, adminItems); payload["TotalRecordCount"] != float64(1) {
			t.Fatalf("collection dedupe total = %v, want 1", payload["TotalRecordCount"])
		}
		// Adding the alias again is a no-op inside the collection.
		if response := doJSONRequest(t, fixture.handler, http.MethodPost, "/Collections/"+collectionID+"/Items?Ids="+aliasB, nil, fixture.adminToken); response.Code != http.StatusNoContent {
			t.Fatalf("dedupe add: status=%d body=%s", response.Code, response.Body.String())
		}

		collection := createLocalCollection(t, fixture, "Visible", itemA+","+itemB)
		onlyBToken := fixture.createUser(t, "only-b", "onlybpass123", []string{fixture.serverIDs[1]}, 0)
		filtered := doJSONRequest(t, fixture.handler, http.MethodGet, containerParentPath(collection), nil, onlyBToken)
		if filtered.Code != http.StatusOK {
			t.Fatalf("filtered collection read: status=%d body=%s", filtered.Code, filtered.Body.String())
		}
		filteredItems := decodeLocalListItems(t, filtered)
		if len(filteredItems) != 1 || itemIDOf(t, filteredItems[0]) != itemB {
			t.Fatalf("filtered collection entries = %#v, want only the server-B item", filteredItems)
		}

		// Remove by the other verified alias and the family member disappears.
		remove := doJSONRequest(t, fixture.handler, http.MethodDelete,
			"/Collections/"+collection+"/Items?Ids="+itemA, nil, fixture.adminToken)
		if remove.Code != http.StatusNoContent {
			t.Fatalf("collection remove: status=%d body=%s", remove.Code, remove.Body.String())
		}
		remaining := doJSONRequest(t, fixture.handler, http.MethodGet, containerParentPath(collection), nil, fixture.adminToken)
		if payload := decodeLocalListJSON(t, remaining); payload["TotalRecordCount"] != float64(1) {
			t.Fatalf("after collection remove total = %v, want 1", payload["TotalRecordCount"])
		}
		postRemove := doJSONRequest(t, fixture.handler, http.MethodPost,
			"/Collections/"+collection+"/Items/Delete?Ids="+itemB, nil, fixture.adminToken)
		if postRemove.Code != http.StatusNoContent {
			t.Fatalf("collection post-delete alias: status=%d body=%s", postRemove.Code, postRemove.Body.String())
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Collections/"+collection+"/Missing", nil, fixture.adminToken); response.Code != http.StatusNotImplemented {
			t.Fatalf("collection Missing: status=%d, want 501", response.Code)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Collections/"+collection+"/ProviderItems", nil, fixture.adminToken); response.Code != http.StatusNotImplemented {
			t.Fatalf("collection ProviderItems: status=%d, want 501", response.Code)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodDelete, "/Collections/"+collection, nil, fixture.adminToken); response.Code != http.StatusNoContent {
			t.Fatalf("collection delete: status=%d body=%s", response.Code, response.Body.String())
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Items/"+collection, nil, fixture.adminToken); response.Code != http.StatusNotFound {
			t.Fatalf("deleted collection detail: status=%d, want 404", response.Code)
		}
	})
}

// TestLocalPlaylistMembersRouteAcrossUpstreams proves each member's virtual ID
// keeps routing to the upstream that owns it: detail and PlaybackInfo both hit
// the member's own server.
func TestLocalPlaylistMembersRouteAcrossUpstreams(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", map[string]any{"Name": "From A"})
		itemB := fixture.newItemID(1, "movie-b", map[string]any{"Name": "From B"})
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Cross server", itemA+","+itemB)

		items := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+playlistID+"/Items", nil, fixture.adminToken)
		if items.Code != http.StatusOK {
			t.Fatalf("cross-server items: status=%d body=%s", items.Code, items.Body.String())
		}
		decoded := decodeLocalListItems(t, items)
		if len(decoded) != 2 {
			t.Fatalf("cross-server entries=%d, want 2", len(decoded))
		}
		names := map[string]string{}
		for _, item := range decoded {
			name, _ := item["Name"].(string)
			names[itemIDOf(t, item)] = name
		}
		if names[itemA] != "From A" || names[itemB] != "From B" {
			t.Fatalf("member names = %#v, want per-upstream copies", names)
		}

		for _, upstream := range fixture.upstreams {
			upstream.reset()
		}
		playbackA := doJSONRequest(t, fixture.handler, http.MethodGet, "/Items/"+itemA+"/PlaybackInfo", nil, fixture.adminToken)
		if playbackA.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo A: status=%d body=%s", playbackA.Code, playbackA.Body.String())
		}
		playbackB := doJSONRequest(t, fixture.handler, http.MethodGet, "/Items/"+itemB+"/PlaybackInfo", nil, fixture.adminToken)
		if playbackB.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo B: status=%d body=%s", playbackB.Code, playbackB.Body.String())
		}
		if !containsRequestedPath(fixture.upstreams[0].requestedPaths(), "/Items/movie-a/PlaybackInfo") {
			t.Fatalf("server A PlaybackInfo paths = %v", fixture.upstreams[0].requestedPaths())
		}
		if !containsRequestedPath(fixture.upstreams[1].requestedPaths(), "/Items/movie-b/PlaybackInfo") {
			t.Fatalf("server B PlaybackInfo paths = %v", fixture.upstreams[1].requestedPaths())
		}
	})
}

// TestLocalPlaylistDeleteRemovesContainer covers the explicit delete route and
// the disappearance of its read paths.
func TestLocalPlaylistDeleteRemovesContainer(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Bye", itemA)
		response := doJSONRequest(t, fixture.handler, http.MethodDelete, "/Playlists/"+playlistID, nil, fixture.adminToken)
		if response.Code != http.StatusNoContent {
			t.Fatalf("delete playlist: status=%d body=%s", response.Code, response.Body.String())
		}
		for _, path := range []string{"/Playlists/" + playlistID, "/Items/" + playlistID, containerParentPath(playlistID)} {
			if response := doJSONRequest(t, fixture.handler, http.MethodGet, path, nil, fixture.adminToken); response.Code != http.StatusNotFound {
				t.Fatalf("deleted playlist path %s: status=%d, want 404", path, response.Code)
			}
		}
		// The item-route deletion form removes a local container too.
		second := createLocalPlaylist(t, fixture, fixture.adminToken, "Also bye", "")
		if response := doJSONRequest(t, fixture.handler, http.MethodDelete, "/Items/"+second, nil, fixture.adminToken); response.Code != http.StatusNoContent {
			t.Fatalf("delete playlist via item route: status=%d body=%s", response.Code, response.Body.String())
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+second, nil, fixture.adminToken); response.Code != http.StatusNotFound {
			t.Fatalf("item-route deleted playlist: status=%d, want 404", response.Code)
		}
	})
}

// TestLocalPlaylistRejectsBadRequests covers the client-error matrix shared by
// the create/add/remove handlers.
func TestLocalPlaylistRejectsBadRequests(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		if response := doJSONRequest(t, fixture.handler, http.MethodPost, "/Playlists?Ids="+itemA, nil, fixture.adminToken); response.Code != http.StatusBadRequest {
			t.Fatalf("nameless create: status=%d, want 400", response.Code)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodPost, "/Playlists?Name=Bad&MediaType=Book", nil, fixture.adminToken); response.Code != http.StatusBadRequest {
			t.Fatalf("unsupported media type: status=%d, want 400", response.Code)
		}
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Queue", itemA)
		if response := doJSONRequest(t, fixture.handler, http.MethodPost, "/Playlists/"+playlistID+"/Items", nil, fixture.adminToken); response.Code != http.StatusBadRequest {
			t.Fatalf("add without Ids: status=%d, want 400", response.Code)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodDelete, "/Playlists/"+playlistID+"/Items", nil, fixture.adminToken); response.Code != http.StatusBadRequest {
			t.Fatalf("remove without EntryIds: status=%d, want 400", response.Code)
		}
		if response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+playlistID+"/Unknown", nil, fixture.adminToken); response.Code != http.StatusNotFound {
			t.Fatalf("unknown playlist subresource: status=%d, want 404", response.Code)
		}
	})
}

// TestLocalPlaylistItemsRequireFrozenRoundFollowUp covers the round contract: a
// page offset without a published round is refused instead of silently reopening.
func TestLocalPlaylistItemsRequireFrozenRoundFollowUp(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		itemB := fixture.newItemID(1, "movie-b", nil)
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Round", itemA+","+itemB)
		response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+playlistID+"/Items?StartIndex=1", nil, fixture.adminToken)
		if response.Code != http.StatusConflict {
			t.Fatalf("page without round: status=%d, want 409", response.Code)
		}
		var payload map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode round error: %v", err)
		}
		kind, _ := payload["kind"].(string)
		if !strings.Contains(kind, "catalog-browse") {
			t.Fatalf("round error kind = %q, want catalog-browse-*", kind)
		}
	})
}
