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

// An edge is only useful while it also exists on disk, so the unbatched path writes
// first and fails closed: a failed write never becomes visible.
func TestFailedUnbatchedRelationWriteLeavesNoBinding(t *testing.T) {
	unbatched := openIDStoreAt(t, t.TempDir())
	if err := unbatched.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	unbatched.RegisterResourceParent("source", "srv-a", "ms-x", "item-x")
	if _, known := unbatched.resourceParentMatches("source", "srv-a", "ms-x", "item-x"); known {
		t.Fatal("an edge that could not be persisted must not be visible")
	}
}

// A failed commit must not erase an edge another batch still owes. Here both batches
// register the same relation, the first write is rejected, the database recovers and the
// second batch commits. Deleting the binding on failure made the second batch skip it as
// already known, so the row was lost for good.
func TestFailedCommitKeepsEdgeForTheOtherBatch(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	if err := store.DB().exec(`CREATE TRIGGER reject_relation BEFORE INSERT ON id_resource_parents
		BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END`); err != nil {
		t.Fatalf("create reject trigger: %v", err)
	}

	batchA := store.beginWriteBatch()
	store.registerResourceParent("source", "srv-a", "ms-a", "item-a", batchA)
	batchB := store.beginWriteBatch()
	store.registerResourceParent("source", "srv-a", "ms-a", "item-a", batchB)

	batchA.commit() // rejected by the trigger
	if _, known := store.resourceParentMatches("source", "srv-a", "ms-a", "item-a"); !known {
		t.Fatal("the failed commit removed a binding another batch is still responsible for")
	}
	if got := countRelationRows(t, store, "source", "srv-a", "ms-a", "item-a"); got != 0 {
		t.Fatalf("the rejected write left %d rows", got)
	}

	// The database recovers and the second batch commits.
	if err := store.DB().exec(`DROP TRIGGER reject_relation`); err != nil {
		t.Fatalf("drop reject trigger: %v", err)
	}
	batchB.commit()
	if got := countRelationRows(t, store, "source", "srv-a", "ms-a", "item-a"); got != 1 {
		t.Fatalf("durable rows after the second batch = %d, want 1", got)
	}
	restarted := openIDStoreAt(t, dir)
	if _, known := restarted.resourceParentMatches("source", "srv-a", "ms-a", "item-a"); !known {
		t.Fatal("the edge did not survive a restart")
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

// The play-attempt ownership edges live exactly as long as the session row, in both
// key shapes: session/session-source use the upstream session id, source-session uses
// "<public session>|<source id>". Reclaiming the mapping without them left the one
// table that never stopped growing.
func TestCleanupSessionMappingsReclaimsPlayAttemptRelations(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	publicSession := store.GetOrCreateSessionVirtualID("play-session-upstream", "srv-a")
	store.RegisterResourceParent("session", "srv-a", "play-session-upstream", "item-a")
	store.RegisterResourceParent("session-source", "srv-a", "play-session-upstream", "ms-a")
	store.RegisterResourceParent("source-session", "srv-a", publicSession+"|ms-a", "upstream-session")
	// A resource edge that must survive the session cleanup.
	store.RegisterResourceParent("episode-series", "srv-a", "ep-1", "series-1")

	ageSessionMapping(t, store, publicSession, 2*sessionMappingTTL)
	removed, err := store.CleanupSessionMappings(0)
	if err != nil {
		t.Fatalf("CleanupSessionMappings: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed %d mappings, want 1", removed)
	}

	sessionEdges := []struct{ kind, resourceID, parentID string }{
		{"session", "play-session-upstream", "item-a"},
		{"session-source", "play-session-upstream", "ms-a"},
		{"source-session", publicSession + "|ms-a", "upstream-session"},
	}
	for _, edge := range sessionEdges {
		if _, known := store.resourceParentMatches(edge.kind, "srv-a", edge.resourceID, edge.parentID); known {
			t.Fatalf("%s edge survived the session cleanup in memory", edge.kind)
		}
		if got := countRelationRows(t, store, edge.kind, "srv-a", edge.resourceID, edge.parentID); got != 0 {
			t.Fatalf("%s edge survived the session cleanup in the database", edge.kind)
		}
	}
	if _, known := store.resourceParentMatches("episode-series", "srv-a", "ep-1", "series-1"); !known {
		t.Fatal("a resource edge was reclaimed together with the session")
	}
}

// Aggregated playback mints one public session but registers a source-session edge per
// source, on that source's own server. Reclaiming the session has to clear all of them:
// scoping the delete to the session's server leaves the other servers' rows in the table,
// so they reappear after a restart even though memory already forgot them.
func TestCleanupSessionMappingsReclaimsRelationsOnEveryServer(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	publicSession := store.GetOrCreateSessionVirtualID("play-session-upstream", "srv-a")
	store.RegisterResourceParent("source-session", "srv-a", publicSession+"|ms-a", "upstream-session-a")
	store.RegisterResourceParent("source-session", "srv-b", publicSession+"|ms-b", "upstream-session-b")

	ageSessionMapping(t, store, publicSession, 2*sessionMappingTTL)
	if _, err := store.CleanupSessionMappings(0); err != nil {
		t.Fatalf("CleanupSessionMappings: %v", err)
	}

	for _, edge := range []struct{ serverID, resourceID, parentID string }{
		{"srv-a", publicSession + "|ms-a", "upstream-session-a"},
		{"srv-b", publicSession + "|ms-b", "upstream-session-b"},
	} {
		if _, known := store.resourceParentMatches("source-session", edge.serverID, edge.resourceID, edge.parentID); known {
			t.Fatalf("source-session edge on %s survived the cleanup in memory", edge.serverID)
		}
		if got := countRelationRows(t, store, "source-session", edge.serverID, edge.resourceID, edge.parentID); got != 0 {
			t.Fatalf("source-session edge on %s survived the cleanup in the database", edge.serverID)
		}
	}

	restarted := openIDStoreAt(t, dir)
	if _, known := restarted.resourceParentMatches("source-session", "srv-b", publicSession+"|ms-b", "upstream-session-b"); known {
		t.Fatal("the other server's edge came back after a restart")
	}
}
