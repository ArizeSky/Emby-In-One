package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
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

// Use the real aggregation handler: only the base response's native session gets
// a public ID; the other native sessions are reachable through source-session.
func TestCleanupAggregatedPlaybackSessionRelations(t *testing.T) {
	withReviewUpstreams(t, func(w http.ResponseWriter, r *http.Request) {
		server := r.Header.Get("Test-Server")
		if strings.HasSuffix(r.URL.Path, "/PlaybackInfo") {
			writeJSON(w, 200, map[string]any{"PlaySessionId": "native-" + server, "MediaSources": []any{map[string]any{"Id": "source-" + server, "Name": "synthetic"}}})
			return
		}
		http.NotFound(w, r)
	}, func(app *App, handler http.Handler, token string) {
		clients := app.Upstream.Clients()
		item := app.IDStore.GetOrCreateVirtualID("film-a", clients[0].ID)
		app.IDStore.AssociateAdditionalInstance(item, "film-b", clients[1].ID)
		rr := doJSONRequest(t, handler, "GET", "/Items/"+item+"/PlaybackInfo", nil, token)
		if rr.Code != 200 {
			t.Fatalf("PlaybackInfo=%d %s", rr.Code, rr.Body.String())
		}
		var info map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &info); err != nil {
			t.Fatal(err)
		}
		if sources := asItems(map[string]any{"Items": info["MediaSources"]}); len(sources) != 2 {
			t.Fatalf("sources=%#v", sources)
		}
		pub, _ := info["PlaySessionId"].(string)
		ageSessionMapping(t, app.IDStore, pub, 2*sessionMappingTTL)
		if n, e := app.IDStore.CleanupSessionMappings(0); e != nil || n != 1 {
			t.Fatalf("GC=%d,%v", n, e)
		}
		reopened := openIDStoreAt(t, "data")
		for i, server := range []string{"a", "b"} {
			for _, edge := range []struct{ kind, resource, parent string }{
				{"session", "native-" + server, "film-" + server},
				{"session-source", "native-" + server, "source-" + server},
				{"source-session", pub + "|source-" + server, "native-" + server},
			} {
				for _, store := range []*IDStore{app.IDStore, reopened} {
					if _, known := store.resourceParentMatches(edge.kind, clients[i].ID, edge.resource, edge.parent); known {
						t.Errorf("%s on %s survived GC or reopen", edge.kind, server)
					}
					if n := countRelationRows(t, store, edge.kind, clients[i].ID, edge.resource, edge.parent); n != 0 {
						t.Errorf("%s on %s: durable rows=%d, want 0", edge.kind, server, n)
					}
				}
			}
		}
	})
}

// A native session can be shared by a still-live public session or have its own
// live mapping. Reclaim its ownership only after the last such owner expires.
func TestCleanupSessionRelationsPreservesLiveOwners(t *testing.T) {
	for _, owner := range []string{"public-relation", "native-mapping"} {
		t.Run(owner, func(t *testing.T) {
			dir := t.TempDir()
			store := openIDStoreAt(t, dir)
			expired := store.GetOrCreateSessionVirtualID("expired-base", "srv-a")
			store.RegisterResourceParent("session", "srv-b", "shared-native", "film")
			store.RegisterResourceParent("session-source", "srv-b", "shared-native", "source")
			store.RegisterResourceParent("source-session", "srv-b", expired+"|source", "shared-native")
			var live string
			if owner == "public-relation" {
				live = store.GetOrCreateSessionVirtualID("live-base", "srv-c")
				store.RegisterResourceParent("source-session", "srv-b", live+"|source", "shared-native")
			} else {
				live = store.GetOrCreateSessionVirtualID("shared-native", "srv-b")
			}
			ageSessionMapping(t, store, expired, 2*sessionMappingTTL)
			if n, e := store.CleanupSessionMappings(0); e != nil || n != 1 {
				t.Fatalf("first GC=%d,%v", n, e)
			}
			reopened := openIDStoreAt(t, dir)
			for _, s := range []*IDStore{store, reopened} {
				if n := countRelationRows(t, s, "session", "srv-b", "shared-native", "film"); n != 1 {
					t.Fatalf("live native session ownership rows=%d, want 1", n)
				}
				if n := countRelationRows(t, s, "session-source", "srv-b", "shared-native", "source"); n != 1 {
					t.Fatalf("live native source ownership rows=%d, want 1", n)
				}
				if _, known := s.resourceParentMatches("session", "srv-b", "shared-native", "film"); !known {
					t.Fatal("live binding disappeared from memory")
				}
			}
			ageSessionMapping(t, store, live, 2*sessionMappingTTL)
			if n, e := store.CleanupSessionMappings(0); e != nil || n != 1 {
				t.Fatalf("last-owner GC=%d,%v", n, e)
			}
			reopened = openIDStoreAt(t, dir)
			for _, s := range []*IDStore{store, reopened} {
				for _, edge := range []struct{ kind, parent string }{{"session", "film"}, {"session-source", "source"}} {
					if _, known := s.resourceParentMatches(edge.kind, "srv-b", "shared-native", edge.parent); known {
						t.Errorf("%s survived last-owner GC", edge.kind)
					}
					if n := countRelationRows(t, s, edge.kind, "srv-b", "shared-native", edge.parent); n != 0 {
						t.Errorf("%s rows after last-owner GC=%d", edge.kind, n)
					}
				}
			}
		})
	}
}

func TestCleanupSessionRelationsFailureIsAtomic(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	public := store.GetOrCreateSessionVirtualID("base", "srv-a")
	edges := []struct{ kind, resource, parent string }{
		{"session", "native-b", "film"},
		{"session-source", "native-b", "source"},
		{"source-session", public + "|source", "native-b"},
	}
	for _, edge := range edges {
		store.RegisterResourceParent(edge.kind, "srv-b", edge.resource, edge.parent)
	}
	// A concurrent response may still owe an edge when the owning session expires.
	batch := store.beginWriteBatch()
	store.registerResourceParent("session-source", "srv-b", "native-b", "pending-source", batch)
	ageSessionMapping(t, store, public, 2*sessionMappingTTL)
	if err := store.DB().exec(`CREATE TRIGGER reject_session_cleanup BEFORE DELETE ON id_resource_parents
		WHEN OLD.kind = 'session-source' BEGIN SELECT RAISE(ABORT, 'synthetic delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	if n, err := store.CleanupSessionMappings(0); err == nil || n != 0 {
		t.Fatalf("rejected GC=%d,%v", n, err)
	}
	if n := countIDMappingRows(t, store); n != 1 {
		t.Fatalf("failed GC removed the public mapping: rows=%d", n)
	}
	for _, edge := range edges {
		if _, known := store.resourceParentMatches(edge.kind, "srv-b", edge.resource, edge.parent); !known {
			t.Fatalf("failed GC removed %s in memory", edge.kind)
		}
		if n := countRelationRows(t, store, edge.kind, "srv-b", edge.resource, edge.parent); n != 1 {
			t.Fatalf("failed GC removed %s from SQLite", edge.kind)
		}
	}
	if err := store.DB().exec(`DROP TRIGGER reject_session_cleanup`); err != nil {
		t.Fatal(err)
	}
	if n, err := store.CleanupSessionMappings(0); err != nil || n != 1 {
		t.Fatalf("retried GC=%d,%v", n, err)
	}
	batch.commit()
	edges = append(edges, struct{ kind, resource, parent string }{"session-source", "native-b", "pending-source"})
	for _, s := range []*IDStore{store, openIDStoreAt(t, dir)} {
		for _, edge := range edges {
			if _, known := s.resourceParentMatches(edge.kind, "srv-b", edge.resource, edge.parent); known {
				t.Fatalf("%s survived successful retry or late commit", edge.kind)
			}
			if n := countRelationRows(t, s, edge.kind, "srv-b", edge.resource, edge.parent); n != 0 {
				t.Fatalf("%s rows after successful retry and late commit=%d", edge.kind, n)
			}
		}
	}
}
