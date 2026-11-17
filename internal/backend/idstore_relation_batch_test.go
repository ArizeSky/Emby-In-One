package backend

import (
	"fmt"
	"testing"
)

// relationFixturePayload builds a page whose rewrite registers one ownership edge
// per episode (episode-series, season, season-series, source).
func relationFixturePayload(count int) []any {
	payload := make([]any, 0, count)
	for i := 0; i < count; i++ {
		payload = append(payload, map[string]any{
			"Id":           fmt.Sprintf("ep-%02d", i),
			"Type":         "Episode",
			"SeriesId":     fmt.Sprintf("series-%d", i%2),
			"SeasonId":     fmt.Sprintf("season-%d", i%2),
			"MediaSources": []any{map[string]any{"Id": fmt.Sprintf("ms-%02d", i)}},
		})
	}
	return payload
}

// A page of episodes registers one ownership edge per item. Those edges used to be
// written with their own commit each, so the page cost one fsync per episode on top
// of the mapping batch.
func TestRewriteResponseRelationsJoinTheOperationBatch(t *testing.T) {
	store := openIDStoreAt(t, t.TempDir())
	recorder := &commitRecorder{}
	recorder.install(t, store)
	recorder.reset()

	rewriteResponseIDs(relationFixturePayload(6), "srv-a", store, "proxy-server", "")

	if got := recorder.total.Load(); got != 1 {
		t.Fatalf("the page cost %d commits, want 1 (mappings and ownership edges share it)", got)
	}
	if got := recorder.explicit.Load(); got != 1 {
		t.Fatalf("the page cost %d explicit transactions, want 1", got)
	}

	// A second pass re-registers the same edges: everything is already known, so it
	// must not write at all.
	recorder.reset()
	rewriteResponseIDs(relationFixturePayload(6), "srv-a", store, "proxy-server", "")
	if got := recorder.total.Load(); got != 0 {
		t.Fatalf("re-registering known edges cost %d commits, want 0", got)
	}
}

// The batched edges have to be durable, not just cached in memory.
func TestBatchedRelationsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	rewriteResponseIDs(relationFixturePayload(1), "srv-a", store, "proxy-server", "")

	if _, known := store.resourceParentMatches("source", "srv-a", "ms-00", "ep-00"); !known {
		t.Fatal("the ownership edge is missing in memory after the commit")
	}
	restarted := openIDStoreAt(t, dir)
	if _, known := restarted.resourceParentMatches("source", "srv-a", "ms-00", "ep-00"); !known {
		t.Fatal("the ownership edge was not persisted by the batch commit")
	}
}

// An edge is only useful while it also exists on disk: a write that fails must not
// leave the binding visible, neither on the unbatched path nor through a batch.
func TestFailedRelationWriteLeavesNoBinding(t *testing.T) {
	unbatched := openIDStoreAt(t, t.TempDir())
	if err := unbatched.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	unbatched.RegisterResourceParent("source", "srv-a", "ms-x", "item-x")
	if _, known := unbatched.resourceParentMatches("source", "srv-a", "ms-x", "item-x"); known {
		t.Fatal("an edge that could not be persisted must not be visible")
	}

	batched := openIDStoreAt(t, t.TempDir())
	batch := batched.beginWriteBatch()
	batched.registerResourceParent("source", "srv-a", "ms-y", "item-y", batch)
	if _, known := batched.resourceParentMatches("source", "srv-a", "ms-y", "item-y"); !known {
		t.Fatal("the edge must be visible while its batch is open")
	}
	if err := batched.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	batch.commit()
	if _, known := batched.resourceParentMatches("source", "srv-a", "ms-y", "item-y"); known {
		t.Fatal("a batch commit that failed must drop the edge it could not persist")
	}
}
