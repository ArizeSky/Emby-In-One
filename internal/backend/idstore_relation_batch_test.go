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

// countRelationRows counts one durable ownership edge.
func countRelationRows(tb testing.TB, store *IDStore, kind, serverID, resourceID, parentID string) int {
	tb.Helper()
	count := 0
	err := store.DB().withReadLock(func() error {
		stmt, err := store.DB().prepare(`SELECT COUNT(*) FROM id_resource_parents
			WHERE kind = ? AND server_id = ? AND resource_id = ? AND parent_id = ?`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(kind, serverID, resourceID, parentID); err != nil {
			return err
		}
		if _, err := stmt.step(); err != nil {
			return err
		}
		count = stmt.columnInt(0)
		return nil
	})
	if err != nil {
		tb.Fatalf("count id_resource_parents: %v", err)
	}
	return count
}

// A batch makes an edge visible before it is durable. A second caller that answers a
// client with that edge must not inherit the first caller's pending commit: it has to
// persist the row itself, or the response depends on another request's batch.
func TestOwnershipEdgeIsPersistedByEveryCallerThatUsesIt(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)

	batch := store.beginWriteBatch()
	store.registerResourceParent("source", "srv-a", "ms-a", "item-a", batch)
	if got := countRelationRows(t, store, "source", "srv-a", "ms-a", "item-a"); got != 0 {
		t.Fatalf("the queued edge is already durable (%d rows)", got)
	}

	// A second request hits the same binding without a batch of its own.
	store.RegisterResourceParent("source", "srv-a", "ms-a", "item-a")
	if got := countRelationRows(t, store, "source", "srv-a", "ms-a", "item-a"); got != 1 {
		t.Fatalf("durable rows after a second caller used the edge = %d, want 1", got)
	}

	// Abandoning the first batch must not lose it either.
	batch.commit()
	restarted := openIDStoreAt(t, dir)
	if _, known := restarted.resourceParentMatches("source", "srv-a", "ms-a", "item-a"); !known {
		t.Fatal("the edge did not survive a restart")
	}
}

// A batch opened before an upstream was removed must not write the edges that
// removal forgot: an edge is only sound while the identity it belongs to exists.
func TestCommitAfterServerRemovalDoesNotResurrectRelations(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	store.GetOrCreateVirtualID("ep-1", "srv-a")

	batch := store.beginWriteBatch()
	store.registerResourceParent("episode-series", "srv-a", "ep-1", "series-1", batch)
	if err := store.RemoveByServerID("srv-a"); err != nil {
		t.Fatalf("RemoveByServerID: %v", err)
	}
	batch.commit()

	if _, known := store.resourceParentMatches("episode-series", "srv-a", "ep-1", "series-1"); known {
		t.Fatal("the late commit resurrected an edge for a removed server")
	}
	if got := countRelationRows(t, store, "episode-series", "srv-a", "ep-1", "series-1"); got != 0 {
		t.Fatalf("durable rows after the late commit = %d, want 0", got)
	}
	restarted := openIDStoreAt(t, dir)
	if _, known := restarted.resourceParentMatches("episode-series", "srv-a", "ep-1", "series-1"); known {
		t.Fatal("the resurrected edge came back after a restart")
	}
}
