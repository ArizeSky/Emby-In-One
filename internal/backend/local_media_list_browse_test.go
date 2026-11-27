package backend

// Lifecycle tests for proxy-local media lists (execution package H): the lists
// survive a process restart, an account deletion removes only that account's
// personal playlists, a permanently removed upstream prunes dead member
// references (a temporarily offline one must not), and an offline member keeps
// its persisted reference while the response is marked incomplete.

import (
	"net/http"
	"strings"
	"testing"
)

// TestLocalMediaListsSurviveRestart writes a playlist, closes the process and
// reopens the same data directory: the container, its members and its revision
// come back from the shared database.
func TestLocalMediaListsSurviveRestart(t *testing.T) {
	upstream := newLocalListUpstream(t, "a")
	dir := prepareTempWorkspace(t, singleUpstreamConfig(upstream.server.URL), nil)
	chdirForTest(t, dir)

	firstApp, err := NewApp()
	if err != nil {
		t.Fatalf("first NewApp: %v", err)
	}
	clients := firstApp.Upstream.Clients()
	if len(clients) == 0 {
		t.Fatalf("no upstream client")
	}
	memberID := firstApp.IDStore.GetOrCreateVirtualID("movie-a", clients[0].ID)
	list, err := firstApp.LocalMediaLists.Create(localMediaListKindPlaylist, firstApp.Auth.ProxyUserID(), "Restart", "Video", []string{memberID})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	before, err := firstApp.LocalMediaLists.Get(list.ID)
	if err != nil {
		t.Fatalf("read before restart: %v", err)
	}
	if err := firstApp.Close(); err != nil {
		t.Fatalf("close first app: %v", err)
	}

	secondApp, err := NewApp()
	if err != nil {
		t.Fatalf("second NewApp: %v", err)
	}
	t.Cleanup(func() { _ = secondApp.Close() })
	after, err := secondApp.LocalMediaLists.Get(list.ID)
	if err != nil {
		t.Fatalf("read after restart: %v", err)
	}
	if after.List.Name != "Restart" || after.List.Revision != before.List.Revision {
		t.Fatalf("restored list = %#v, want name Restart revision %d", after.List, before.List.Revision)
	}
	if len(after.Entries) != 1 || after.Entries[0].ItemVirtualID != memberID {
		t.Fatalf("restored entries = %#v", after.Entries)
	}
}

// TestUserDeletionRemovesPlaylistsKeepsCollections covers the cleanup boundary:
// a deleted account loses its personal playlists; shared collections remain.
func TestUserDeletionRemovesPlaylistsKeepsCollections(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		created := doAuthJSON(t, fixture.handler, http.MethodPost, "/admin/api/users", map[string]any{
			"username": "cleanup-user",
			"password": "cleanuppass123",
		}, fixture.adminToken)
		if created.Code != http.StatusCreated {
			t.Fatalf("create user: status=%d body=%s", created.Code, created.Body.String())
		}
		userPayload := decodeLocalListJSON(t, created)
		userID, _ := userPayload["id"].(string)
		if userID == "" {
			t.Fatalf("created user has no id: %s", created.Body.String())
		}
		personal, err := fixture.app.LocalMediaLists.Create(localMediaListKindPlaylist, userID, "Personal", "", []string{itemA})
		if err != nil {
			t.Fatalf("create personal playlist: %v", err)
		}
		shared, err := fixture.app.LocalMediaLists.Create(localMediaListKindCollection, "", "Shared", "", []string{itemA})
		if err != nil {
			t.Fatalf("create shared collection: %v", err)
		}

		deleted := doJSONRequest(t, fixture.handler, http.MethodDelete, "/admin/api/users/"+userID, nil, fixture.adminToken)
		if deleted.Code != http.StatusOK {
			t.Fatalf("delete user: status=%d body=%s", deleted.Code, deleted.Body.String())
		}
		if _, err := fixture.app.LocalMediaLists.Get(personal.ID); err == nil {
			t.Fatalf("deleted account's playlist still exists")
		}
		if _, err := fixture.app.LocalMediaLists.Get(shared.ID); err != nil {
			t.Fatalf("shared collection must survive account deletion: %v", err)
		}
	})
}

// TestPermanentUpstreamRemovalPrunesOnlyDeadReferences proves the IDStore removal
// call chain converges list member references: a copy that survives on another
// server keeps its member, an item with no surviving copy is pruned.
func TestPermanentUpstreamRemovalPrunesOnlyDeadReferences(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		onlyOnA := fixture.newItemID(0, "movie-a", nil)
		fixture.upstreams[1].addItem("movie-shared", nil)
		survivor := fixture.app.IDStore.GetOrCreateVirtualID("movie-shared", fixture.serverIDs[0])
		fixture.upstreams[0].addItem("movie-shared", nil)
		fixture.app.IDStore.AssociateAdditionalInstance(survivor, "movie-shared", fixture.serverIDs[1])
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Removal", onlyOnA+","+survivor)

		deleted := doJSONRequest(t, fixture.handler, http.MethodDelete, "/admin/api/upstream/"+fixture.serverIDs[0], nil, fixture.adminToken)
		if deleted.Code != http.StatusOK {
			t.Fatalf("delete upstream: status=%d body=%s", deleted.Code, deleted.Body.String())
		}
		snapshot, err := fixture.app.LocalMediaLists.Get(playlistID)
		if err != nil {
			t.Fatalf("read playlist after removal: %v", err)
		}
		if len(snapshot.Entries) != 1 {
			t.Fatalf("entries after permanent removal = %#v, want only the surviving copy", snapshot.Entries)
		}
		if snapshot.Entries[0].ItemVirtualID != survivor {
			t.Fatalf("surviving entry = %#v, want %s", snapshot.Entries[0], survivor)
		}
		if resolved := fixture.app.IDStore.ResolveVirtualID(survivor); resolved == nil || resolved.ServerID != fixture.serverIDs[1] {
			t.Fatalf("survivor was not promoted to the remaining server: %#v", resolved)
		}
		if fixture.app.IDStore.ResolveVirtualID(onlyOnA) != nil {
			t.Fatalf("removed upstream's item mapping still resolves")
		}
	})
}

// TestOfflineUpstreamKeepsMemberReferenceAndMarksIncomplete proves an offline
// server never deletes persisted membership: the member stays in the list row,
// the read filters it out and carries the incomplete marker.
func TestOfflineUpstreamKeepsMemberReferenceAndMarksIncomplete(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		itemA := fixture.newItemID(0, "movie-a", nil)
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Offline", itemA)
		fixture.app.Upstream.GetClient(0).setOffline("test offline")

		response := doJSONRequest(t, fixture.handler, http.MethodGet, "/Playlists/"+playlistID+"/Items", nil, fixture.adminToken)
		if response.Code != http.StatusOK {
			t.Fatalf("offline read: status=%d body=%s", response.Code, response.Body.String())
		}
		if response.Header().Get("X-EIO-Results-Incomplete") != "true" {
			t.Fatalf("offline read did not carry the incomplete marker: %v", response.Header())
		}
		payload := decodeLocalListJSON(t, response)
		if payload["EioIncompleteResults"] != true {
			t.Fatalf("offline read payload is not marked incomplete: %#v", payload)
		}
		if payload["TotalRecordCount"] != float64(0) {
			t.Fatalf("offline read total = %v, want 0 (lower bound)", payload["TotalRecordCount"])
		}
		snapshot, err := fixture.app.LocalMediaLists.Get(playlistID)
		if err != nil {
			t.Fatalf("read snapshot: %v", err)
		}
		if len(snapshot.Entries) != 1 || snapshot.Entries[0].ItemVirtualID != itemA {
			t.Fatalf("offline server's member reference was not kept: %#v", snapshot.Entries)
		}
		if snapshot.List.Revision != 1 {
			t.Fatalf("an offline read must not bump the revision: %d", snapshot.List.Revision)
		}
	})
}

// TestLocalContainerParentRoundsStayStableAcrossPages proves a frozen round keeps
// the same members and total across pages even when the upstream paginates.
func TestLocalContainerParentRoundsStayStableAcrossPages(t *testing.T) {
	withLocalListFixture(t, func(fixture *localListFixture) {
		var ids []string
		for index, original := range []string{"movie-1", "movie-2", "movie-3", "movie-4"} {
			serverIndex := index % 2
			ids = append(ids, fixture.newItemID(serverIndex, original, nil))
		}
		playlistID := createLocalPlaylist(t, fixture, fixture.adminToken, "Paged", strings.Join(ids, ","))
		first := doJSONRequest(t, fixture.handler, http.MethodGet, containerParentPath(playlistID)+"&StartIndex=0&Limit=2", nil, fixture.adminToken)
		if first.Code != http.StatusOK {
			t.Fatalf("first page: status=%d body=%s", first.Code, first.Body.String())
		}
		firstPayload := decodeLocalListJSON(t, first)
		if firstPayload["TotalRecordCount"] != float64(4) {
			t.Fatalf("first page total = %v, want 4", firstPayload["TotalRecordCount"])
		}
		roundID, _ := firstPayload["EioBrowseId"].(string)
		if roundID == "" {
			t.Fatalf("first page has no round id: %s", first.Body.String())
		}
		firstIDs := map[string]bool{}
		for _, item := range decodeLocalListItems(t, first) {
			firstIDs[itemIDOf(t, item)] = true
		}
		second := doJSONRequest(t, fixture.handler, http.MethodGet,
			containerParentPath(playlistID)+"&StartIndex=2&Limit=2&EioBrowseId="+roundID, nil, fixture.adminToken)
		if second.Code != http.StatusOK {
			t.Fatalf("second page: status=%d body=%s", second.Code, second.Body.String())
		}
		if payload := decodeLocalListJSON(t, second); payload["TotalRecordCount"] != float64(4) {
			t.Fatalf("second page total = %v, want 4", payload["TotalRecordCount"])
		}
		secondItems := decodeLocalListItems(t, second)
		if len(secondItems) != 2 {
			t.Fatalf("second page length=%d, want 2", len(secondItems))
		}
		for _, item := range secondItems {
			if firstIDs[itemIDOf(t, item)] {
				t.Fatalf("member repeated across pages: %#v", item)
			}
		}
	})
}
