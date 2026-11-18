package backend

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestEpisodeInventoryRefreshRecordsVerifiedLibraryAncestry covers R11 on the
// refresh scan path: one bounded ancestor read proves which home library the
// physical series belongs to, and that proof is stored on the generation head.
func TestEpisodeInventoryRefreshRecordsVerifiedLibraryAncestry(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	user, err := harness.userStore.Create("viewer", "secret", nil)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	harness.upstream.setEpisodes([]map[string]any{{
		"Id": "ep-1", "Type": "Episode", "SeriesId": "series-1", "SeasonId": "season-1",
		"ParentIndexNumber": 1, "IndexNumber": 1,
	}}, 1)
	harness.upstream.setAncestors([]map[string]any{
		{"Id": "folder-in-between", "Type": "Folder"},
		{"Id": "lib-2", "Type": "CollectionFolder", "Name": "Shows"},
		{"Id": "lib-1", "Type": "CollectionFolder", "Name": "TV"},
		{"Id": "lib-1", "Type": "CollectionFolder", "Name": "duplicate"},
		{"Id": "user-view", "Type": "UserView"},
	})
	refresher := newEpisodeInventoryRefresher(harness.app)
	harness.app.episodeRefresher = refresher
	defer refresher.close()
	key := episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-1", ViewHash: harness.viewHash()}
	if !refresher.enqueue(user.ID, key) {
		t.Fatalf("the refresh request was refused")
	}
	refresher.wg.Wait()

	head, found, err := harness.store.head(key)
	if err != nil || !found {
		t.Fatalf("head after refresh: found=%v err=%v", found, err)
	}
	if !head.Complete {
		t.Fatalf("the complete scan was not published: %+v", head)
	}
	if !head.LibraryVerified {
		t.Fatalf("a resolved ancestor chain was stored as unverified: %+v", head)
	}
	if len(head.LibraryIDs) != 2 || head.LibraryIDs[0] != "lib-1" || head.LibraryIDs[1] != "lib-2" {
		t.Fatalf("LibraryIDs = %v, want the deduplicated library roots [lib-1 lib-2]", head.LibraryIDs)
	}
}

// TestEpisodeInventoryRefreshAncestryFailureLeavesAttributionUnverified covers the
// other half of R11: an unreadable ancestor chain must never be mistaken for
// "belongs to no hidden library", and it must not block the publish either.
func TestEpisodeInventoryRefreshAncestryFailureLeavesAttributionUnverified(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	user, err := harness.userStore.Create("viewer", "secret", nil)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	harness.upstream.setEpisodes([]map[string]any{{
		"Id": "ep-1", "Type": "Episode", "SeriesId": "series-1", "SeasonId": "season-1",
		"ParentIndexNumber": 1, "IndexNumber": 1,
	}}, 1)
	harness.upstream.setAncestryStatus(http.StatusInternalServerError)
	refresher := newEpisodeInventoryRefresher(harness.app)
	harness.app.episodeRefresher = refresher
	defer refresher.close()
	key := episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-1", ViewHash: harness.viewHash()}
	if !refresher.enqueue(user.ID, key) {
		t.Fatalf("the refresh request was refused")
	}
	refresher.wg.Wait()

	head, found, err := harness.store.head(key)
	if err != nil || !found {
		t.Fatalf("head after refresh: found=%v err=%v", found, err)
	}
	if !head.Complete {
		t.Fatalf("a failed ancestor read blocked a complete publish: %+v", head)
	}
	if head.LibraryVerified || len(head.LibraryIDs) != 0 {
		t.Fatalf("a failed ancestor read was stored as verified attribution: %+v", head)
	}
}

// TestEpisodeInventoryScanPublishRecordsAncestry proves the request-owned scan also
// stores the attribution it resolved, so a first render is not left permanently
// unverified.
func TestEpisodeInventoryScanPublishRecordsAncestry(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	harness.upstream.setAncestors([]map[string]any{{"Id": "lib-7", "Type": "CollectionFolder"}})
	instance := seriesInstance{OriginalID: "series-1", ServerID: "server-a", Client: harness.client}
	rows := []map[string]any{{
		"Id": "ep-1", "Type": "Episode", "SeriesId": "series-1", "SeasonId": "season-1",
		"ParentIndexNumber": 1, "IndexNumber": 1,
	}}
	published, reason := harness.app.publishScannedEpisodeInventory(instance, url.Values{"UserId": {"user-1"}}, rows)
	if !published {
		t.Fatalf("a complete whole-series scan did not publish: %s", reason)
	}
	key := episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-1", ViewHash: harness.viewHash()}
	head, found, err := harness.store.head(key)
	if err != nil || !found {
		t.Fatalf("head after publish: found=%v err=%v", found, err)
	}
	if !head.LibraryVerified || len(head.LibraryIDs) != 1 || head.LibraryIDs[0] != "lib-7" {
		t.Fatalf("request-owned scan stored %v verified=%v, want [lib-7] verified", head.LibraryIDs, head.LibraryVerified)
	}
}

// TestEpisodeLibraryIDsFromAncestorsKeepsOnlyLibraryRoots pins the parser: only a
// CollectionFolder ancestor proves a library, casing is irrelevant, IDs are
// deduplicated and bounded, and an empty chain is no proof at all.
func TestEpisodeLibraryIDsFromAncestorsKeepsOnlyLibraryRoots(t *testing.T) {
	envelope := map[string]any{"Items": []any{
		map[string]any{"Id": "folder", "Type": "Folder"},
		map[string]any{"Id": " lib-1 ", "Type": "collectionfolder"},
		map[string]any{"Id": "lib-1", "Type": "CollectionFolder"},
		map[string]any{"Id": "", "Type": "CollectionFolder"},
		map[string]any{"Id": strings.Repeat("x", episodeInventoryMaxLibraryIDLen+1), "Type": "CollectionFolder"},
		map[string]any{"Id": "lib-2", "Type": "CollectionFolder"},
	}}
	ids := episodeLibraryIDsFromAncestors(envelope)
	if len(ids) != 2 || ids[0] != "lib-1" || ids[1] != "lib-2" {
		t.Fatalf("parsed ids = %v, want [lib-1 lib-2]", ids)
	}
	if ids := episodeLibraryIDsFromAncestors(nil); ids != nil {
		t.Fatalf("a nil payload proved libraries: %v", ids)
	}
	if ids := episodeLibraryIDsFromAncestors([]any{"not-a-map"}); ids != nil {
		t.Fatalf("a malformed payload proved libraries: %v", ids)
	}
	if ids := episodeLibraryIDsFromAncestors([]any{map[string]any{"Id": "folder", "Type": "Folder"}}); ids != nil {
		t.Fatalf("a non-library chain proved libraries: %v", ids)
	}
	many := make([]any, 0, episodeInventoryMaxLibraries+4)
	for index := 0; index < episodeInventoryMaxLibraries+4; index++ {
		many = append(many, map[string]any{"Id": "lib-" + intToString(index), "Type": "CollectionFolder"})
	}
	if ids := episodeLibraryIDsFromAncestors(many); len(ids) != episodeInventoryMaxLibraries {
		t.Fatalf("parsed %d ids, want the bound %d", len(ids), episodeInventoryMaxLibraries)
	}
}
