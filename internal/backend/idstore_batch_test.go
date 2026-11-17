package backend

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// commitRecorder installs a commit observer on a store's connection and counts
// commits, and how many of them were explicit transactions. Tests assert the
// number of transactions an operation costs instead of inferring it from
// timings, which would be flaky on a tmpfs or a warm page cache.
type commitRecorder struct {
	total    atomic.Int64
	explicit atomic.Int64
}

func (c *commitRecorder) install(tb testing.TB, store *IDStore) {
	tb.Helper()
	db := store.DB()
	if db == nil {
		tb.Fatal("store has no SQLite handle to observe")
	}
	observer := func(explicit bool) {
		c.total.Add(1)
		if explicit {
			c.explicit.Add(1)
		}
	}
	db.commitObserver.Store(&observer)
	tb.Cleanup(func() { db.commitObserver.Store(nil) })
}

func (c *commitRecorder) reset() {
	c.total.Store(0)
	c.explicit.Store(0)
}

func openIDStoreAt(tb testing.TB, dir string) *IDStore {
	tb.Helper()
	store, err := NewIDStore(dir, nil)
	if err != nil {
		tb.Fatalf("NewIDStore(%s): %v", dir, err)
	}
	tb.Cleanup(func() { _ = store.Close() })
	return store
}

func countIDMappingRows(tb testing.TB, store *IDStore) int {
	tb.Helper()
	count := 0
	err := store.DB().withReadLock(func() error {
		stmt, err := store.DB().prepare(`SELECT COUNT(*) FROM id_mappings`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if _, err := stmt.step(); err != nil {
			return err
		}
		count = stmt.columnInt(0)
		return nil
	})
	if err != nil {
		tb.Fatalf("count id_mappings: %v", err)
	}
	return count
}

// idBatchFixturePayload builds a list response of count items whose rewrite mints
// three mappings per item plus one shared series mapping.
func idBatchFixturePayload(count int) []any {
	payload := make([]any, 0, count)
	for i := 0; i < count; i++ {
		payload = append(payload, map[string]any{
			"Id":        fmt.Sprintf("item-%02d", i),
			"ParentId":  fmt.Sprintf("library-%02d", i),
			"SeriesId":  "series-1",
			"SessionId": fmt.Sprintf("session-%02d", i),
			"Type":      "Movie",
			"Name":      fmt.Sprintf("Item %02d", i),
		})
	}
	return payload
}

const idBatchFixtureItemCount = 25

// idBatchFixtureMappingCount is 3 per item plus the shared series mapping.
const idBatchFixtureMappingCount = 3*idBatchFixtureItemCount + 1

// TestRewriteResponseIDsBatchesMappingsIntoOneTransaction is the P1-4 regression:
// rewriting one list response must cost one transaction, not one per new ID.
func TestRewriteResponseIDsBatchesMappingsIntoOneTransaction(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	var recorder commitRecorder
	recorder.install(t, store)

	rewritten, ok := rewriteResponseIDs(idBatchFixturePayload(idBatchFixtureItemCount), "srv-0", store, "proxy-server", "proxy-user").([]any)
	if !ok || len(rewritten) != idBatchFixtureItemCount {
		t.Fatalf("rewritten payload = %T with %d items", rewritten, len(rewritten))
	}
	if got := recorder.total.Load(); got != 1 {
		t.Fatalf("commits = %d, want 1 for a response minting %d mappings", got, idBatchFixtureMappingCount)
	}
	if got := recorder.explicit.Load(); got != 1 {
		t.Fatalf("explicit transactions = %d, want 1", got)
	}
	if got := store.Stats().MappingCount; got != idBatchFixtureMappingCount {
		t.Fatalf("in-memory mappings = %d, want %d", got, idBatchFixtureMappingCount)
	}
	if got := countIDMappingRows(t, store); got != idBatchFixtureMappingCount {
		t.Fatalf("id_mappings rows = %d, want %d (batch commit must persist every row)", got, idBatchFixtureMappingCount)
	}

	// The IDs handed to the client are the ones the committed rows describe.
	for i, raw := range rewritten {
		item := raw.(map[string]any)
		virtualID, _ := item["Id"].(string)
		if len(virtualID) != 32 {
			t.Fatalf("item %d Id = %q, want a 32 hex character virtual ID", i, virtualID)
		}
		resolved := store.ResolveVirtualID(virtualID)
		if resolved == nil || resolved.OriginalID != fmt.Sprintf("item-%02d", i) || resolved.ServerID != "srv-0" {
			t.Fatalf("item %d resolves to %#v, want item-%02d@srv-0", i, resolved, i)
		}
	}

	// Reloading from disk is what a restart does; every minted ID must survive it.
	_ = store.Close()
	reloaded := openIDStoreAt(t, dir)
	if got := reloaded.Stats().MappingCount; got != idBatchFixtureMappingCount {
		t.Fatalf("mappings after reopen = %d, want %d", got, idBatchFixtureMappingCount)
	}
	persisted, _ := rewritten[0].(map[string]any)["Id"].(string)
	if reloaded.ResolveVirtualID(persisted) == nil {
		t.Fatalf("virtual ID %q did not survive the restart", persisted)
	}
}

// TestRewriteResponseIDsSingleNewIDStaysAutocommit keeps the other half of the
// contract: a response that mints exactly one mapping must not pay for a
// transaction it does not need.
func TestRewriteResponseIDsSingleNewIDStaysAutocommit(t *testing.T) {
	store := openIDStoreAt(t, t.TempDir())
	var recorder commitRecorder
	recorder.install(t, store)

	payload := map[string]any{"Id": "only-item", "Type": "Movie", "Name": "Only"}
	rewriteResponseIDs(payload, "srv-0", store, "proxy-server", "proxy-user")
	if got := recorder.total.Load(); got != 1 {
		t.Fatalf("commits = %d, want 1", got)
	}
	if got := recorder.explicit.Load(); got != 0 {
		t.Fatalf("explicit transactions = %d, want 0: a single INSERT must stay autocommit", got)
	}
	if got := countIDMappingRows(t, store); got != 1 {
		t.Fatalf("id_mappings rows = %d, want 1", got)
	}
}

// TestVirtualIDBatchSkipsExistingMappings proves the INSERT OR IGNORE semantics
// are unchanged: a second pass over the same payload writes nothing at all.
func TestVirtualIDBatchSkipsExistingMappings(t *testing.T) {
	store := openIDStoreAt(t, t.TempDir())
	var recorder commitRecorder
	recorder.install(t, store)

	first := rewriteResponseIDs(idBatchFixturePayload(idBatchFixtureItemCount), "srv-0", store, "proxy-server", "proxy-user")
	recorder.reset()
	second := rewriteResponseIDs(idBatchFixturePayload(idBatchFixtureItemCount), "srv-0", store, "proxy-server", "proxy-user")
	if got := recorder.total.Load(); got != 0 {
		t.Fatalf("commits = %d, want 0 when every mapping already exists", got)
	}
	if got := countIDMappingRows(t, store); got != idBatchFixtureMappingCount {
		t.Fatalf("id_mappings rows = %d, want %d", got, idBatchFixtureMappingCount)
	}
	firstItems, secondItems := first.([]any), second.([]any)
	for i := range firstItems {
		if a, b := firstItems[i].(map[string]any)["Id"], secondItems[i].(map[string]any)["Id"]; a != b {
			t.Fatalf("item %d Id changed on the second rewrite: %v != %v", i, a, b)
		}
	}
}

// TestVirtualIDBatchDropsRowsRemovedByServerID covers the only new hazard of
// deferring rows: a batch that is still open when the mapping is removed must not
// resurrect it at commit time.
func TestVirtualIDBatchDropsRowsRemovedByServerID(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)

	batch := store.beginWriteBatch()
	virtualID := batch.GetOrCreateVirtualID("film", "srv-gone")
	if err := store.RemoveByServerID("srv-gone"); err != nil {
		t.Fatalf("RemoveByServerID: %v", err)
	}
	batch.commit()

	if store.ResolveVirtualID(virtualID) != nil {
		t.Fatal("removed mapping is still resolvable in memory after the batch commit")
	}
	_ = store.Close()
	reloaded := openIDStoreAt(t, dir)
	if reloaded.ResolveVirtualID(virtualID) != nil {
		t.Fatal("batch commit resurrected a mapping RemoveByServerID had removed")
	}
	if got := reloaded.Stats().MappingCount; got != 0 {
		t.Fatalf("mappings after reopen = %d, want 0", got)
	}
}

// TestVirtualIDBatchReportsPersistFailure keeps the failure contract of the
// unbatched path: the mapping stays usable in this process and the durability
// loss is logged, not swallowed.
func TestVirtualIDBatchReportsPersistFailure(t *testing.T) {
	dir := t.TempDir()
	logger := NewLogger(LogConfig{Level: "error", FileLevel: "error", DataDir: dir})
	t.Cleanup(func() { _ = logger.Close() })
	store, err := NewIDStore(dir, logger)
	if err != nil {
		t.Fatalf("NewIDStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	batch := store.beginWriteBatch()
	virtualID := batch.GetOrCreateVirtualID("film", "srv-0")
	// Closing the connection makes the deferred write fail exactly like a SQLite
	// write error at commit time.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	batch.commit()

	if store.ResolveVirtualID(virtualID) == nil {
		t.Fatal("a failed batch commit must leave the mapping resolvable in this process")
	}
	var messages []string
	for _, entry := range logger.Entries(0) {
		messages = append(messages, entry.Message)
	}
	if logged := strings.Join(messages, "\n"); !strings.Contains(logged, "idstore: persist mapping") {
		t.Fatalf("durability loss was not reported; log = %s", logged)
	}
}

// TestVirtualIDBatchResolverPersistsUncommittedID is the P1 regression for
// cross-request exposure: batch A mints the mapping of shared-film@server-a and has
// not committed yet, and a second request rewrites the same (original, server) pair
// through the real response rewriter. That second response carries the shared
// virtual ID, so it must be durable on its own instead of depending on A's pending
// commit.
func TestVirtualIDBatchResolverPersistsUncommittedID(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)

	pending := store.beginWriteBatch()
	virtualID := pending.GetOrCreateVirtualID("shared-film", "server-a")
	if got := countIDMappingRows(t, store); got != 0 {
		t.Fatalf("id_mappings rows = %d before the owning batch committed, want 0: the fixture must expose the uncommitted window", got)
	}

	payload := map[string]any{"Id": "shared-film"}
	rewriteResponseIDs(payload, "server-a", store, "proxy-server", "proxy-user")
	if got := payload["Id"]; got != virtualID {
		t.Fatalf("second response Id = %v, want the shared mapping %q", got, virtualID)
	}
	if got := countIDMappingRows(t, store); got != 1 {
		t.Fatalf("id_mappings rows = %d after the second response committed, want 1: its ID must not depend on another request's pending commit", got)
	}
	pending.commit()
	if got := countIDMappingRows(t, store); got != 1 {
		t.Fatalf("id_mappings rows = %d after the owning batch committed too, want 1 (the primary row is idempotent)", got)
	}

	_ = store.Close()
	reopened := openIDStoreAt(t, dir)
	resolved := reopened.ResolveVirtualID(virtualID)
	if resolved == nil || resolved.OriginalID != "shared-film" || resolved.ServerID != "server-a" {
		t.Fatalf("resolved after reopen = %+v, want shared-film@server-a", resolved)
	}
}

// TestVirtualIDUnbatchedResolvePersistsUncommittedID covers the other independent
// path: a caller with no batch of its own resolves the pair while another batch
// still holds the mint. It has nothing to defer to, so it has to write the primary
// row before it returns.
func TestVirtualIDUnbatchedResolvePersistsUncommittedID(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)

	pending := store.beginWriteBatch()
	virtualID := pending.GetOrCreateVirtualID("shared-film", "server-a")
	if got := store.GetOrCreateVirtualID("shared-film", "server-a"); got != virtualID {
		t.Fatalf("unbatched resolve = %q, want the shared mapping %q", got, virtualID)
	}
	if got := countIDMappingRows(t, store); got != 1 {
		t.Fatalf("id_mappings rows = %d, want 1: an unbatched caller must persist the mapping before returning", got)
	}
	pending.commit()

	_ = store.Close()
	reopened := openIDStoreAt(t, dir)
	if got := reopened.ResolveVirtualID(virtualID); got == nil || got.ServerID != "server-a" {
		t.Fatalf("resolved after reopen = %+v, want server-a", got)
	}
}

// TestVirtualIDBatchRemovePromotesSurvivingInstanceDurably is the P1 regression for
// the real removal order: a page mints film-a@server-a in its batch, links
// film-b@server-b as an additional instance, and the server is removed before the
// batch commits. The promotion then exists only in memory, so the commit has to
// serialize the live entry instead of the row recorded at mint time.
func TestVirtualIDBatchRemovePromotesSurvivingInstanceDurably(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)

	batch := store.beginWriteBatch()
	virtualID := batch.GetOrCreateVirtualID("film-a", "server-a")
	batch.AssociateAdditionalInstance(virtualID, "film-b", "server-b")
	if err := store.RemoveByServerID("server-a"); err != nil {
		t.Fatalf("RemoveByServerID(server-a): %v", err)
	}
	batch.commit()

	resolved := store.ResolveVirtualID(virtualID)
	if resolved == nil || resolved.OriginalID != "film-b" || resolved.ServerID != "server-b" || len(resolved.OtherInstances) != 0 {
		t.Fatalf("surviving identity in memory = %+v, want film-b@server-b as the only instance", resolved)
	}
	if got := countIDMappingRows(t, store); got != 1 {
		t.Fatalf("id_mappings rows = %d, want 1 primary row for the surviving instance", got)
	}

	_ = store.Close()
	reopened := openIDStoreAt(t, dir)
	resolved = reopened.ResolveVirtualID(virtualID)
	if resolved == nil || resolved.OriginalID != "film-b" || resolved.ServerID != "server-b" {
		t.Fatalf("surviving virtual identity after reopen = %+v, want film-b@server-b: the pending primary was dropped and the promotion only lived in memory", resolved)
	}
	if len(resolved.OtherInstances) != 0 {
		t.Fatalf("reopened identity still lists the promoted copy as an additional instance: %+v", resolved.OtherInstances)
	}
	if got := reopened.ResolveByOriginalID("film-a"); got != nil {
		t.Fatalf("removed upstream identity came back after reopen: %+v", got)
	}
}

// TestVirtualIDBatchDoesNotOverwritePromotedPrimary keeps two open batches of the
// same identity from fighting over the durable primary: both recorded a row for
// film-a@server-a, the live state is film-b@server-b, and neither commit may put
// the superseded primary back.
func TestVirtualIDBatchDoesNotOverwritePromotedPrimary(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)

	minting := store.beginWriteBatch()
	virtualID := minting.GetOrCreateVirtualID("film-a", "server-a")
	minting.AssociateAdditionalInstance(virtualID, "film-b", "server-b")
	resolving := store.beginWriteBatch()
	if got := resolving.GetOrCreateVirtualID("film-a", "server-a"); got != virtualID {
		t.Fatalf("second batch minted %q, want the shared mapping %q", got, virtualID)
	}
	if err := store.RemoveByServerID("server-a"); err != nil {
		t.Fatalf("RemoveByServerID(server-a): %v", err)
	}
	resolving.commit()
	minting.commit()

	if resolved := store.ResolveVirtualID(virtualID); resolved == nil || resolved.ServerID != "server-b" {
		t.Fatalf("surviving identity in memory = %+v, want film-b@server-b", resolved)
	}
	if got := countIDMappingRows(t, store); got != 1 {
		t.Fatalf("id_mappings rows = %d, want 1", got)
	}

	_ = store.Close()
	reopened := openIDStoreAt(t, dir)
	resolved := reopened.ResolveVirtualID(virtualID)
	if resolved == nil || resolved.OriginalID != "film-b" || resolved.ServerID != "server-b" {
		t.Fatalf("reopened primary = %+v, want film-b@server-b: a batch replayed its mint-time row over the promoted primary", resolved)
	}
	if got := reopened.ResolveByOriginalID("film-a"); got != nil {
		t.Fatalf("superseded primary film-a@server-a is durable again: %+v", got)
	}
}

// TestVirtualIDBatchPersistsAdditionalInstances keeps the ordinary batched
// association durable: the merge path links a second copy inside its batch, and
// both rows must exist again after a reopen.
func TestVirtualIDBatchPersistsAdditionalInstances(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)

	batch := store.beginWriteBatch()
	virtualID := batch.GetOrCreateVirtualID("film-a", "server-a")
	batch.AssociateAdditionalInstance(virtualID, "film-b", "server-b")
	batch.commit()

	_ = store.Close()
	reopened := openIDStoreAt(t, dir)
	resolved := reopened.ResolveVirtualID(virtualID)
	if resolved == nil || resolved.OriginalID != "film-a" || resolved.ServerID != "server-a" {
		t.Fatalf("primary after reopen = %+v, want film-a@server-a", resolved)
	}
	if len(resolved.OtherInstances) != 1 || resolved.OtherInstances[0].OriginalID != "film-b" || resolved.OtherInstances[0].ServerID != "server-b" {
		t.Fatalf("additional instances after reopen = %+v, want film-b@server-b", resolved.OtherInstances)
	}
	// The linked copy resolves to the same virtual identity, whose primary stays
	// film-a@server-a; the additional row is what makes the pair known again.
	if got := reopened.ResolveByOriginalID("film-b"); got == nil || got.OriginalID != "film-a" || got.ServerID != "server-a" {
		t.Fatalf("linked copy does not resolve to the shared identity after reopen: %+v", got)
	}
}

// TestVirtualIDConcurrentResolversPersistOneMapping exercises the concurrent half
// of the durability contract: batches and unbatched callers racing for the same
// (original, server) pair must still end with exactly one durable row describing
// the live mapping, because every committer serializes the row from the live entry
// and INSERT OR IGNORE keeps the write idempotent.
func TestVirtualIDConcurrentResolversPersistOneMapping(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)

	const workers = 8
	ids := make([]string, workers)
	var wait sync.WaitGroup
	for i := 0; i < workers; i++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			if index%2 == 0 {
				batch := store.beginWriteBatch()
				ids[index] = batch.GetOrCreateVirtualID("concurrent-film", "server-a")
				batch.commit()
				return
			}
			ids[index] = store.GetOrCreateVirtualID("concurrent-film", "server-a")
		}(i)
	}
	wait.Wait()

	for i, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("worker %d got %q, want the shared mapping %q", i, id, ids[0])
		}
	}
	if got := countIDMappingRows(t, store); got != 1 {
		t.Fatalf("id_mappings rows = %d, want 1 for one (original, server) pair", got)
	}

	_ = store.Close()
	reopened := openIDStoreAt(t, dir)
	if got := reopened.ResolveVirtualID(ids[0]); got == nil || got.OriginalID != "concurrent-film" || got.ServerID != "server-a" {
		t.Fatalf("resolved after reopen = %+v, want concurrent-film@server-a", got)
	}
}

// The benchmark writes the same number of new mappings in both modes so the only
// difference is how many commits they cost.
const idBatchBenchmarkMappings = 200

func newIDBatchBenchStore(tb testing.TB) (*IDStore, *commitRecorder) {
	tb.Helper()
	dir := tb.TempDir()
	logger := NewLogger(LogConfig{Level: "error", FileLevel: "error", DataDir: dir})
	tb.Cleanup(func() { _ = logger.Close() })
	store, err := NewIDStore(dir, logger)
	if err != nil {
		tb.Fatalf("NewIDStore: %v", err)
	}
	tb.Cleanup(func() { _ = store.Close() })
	recorder := &commitRecorder{}
	recorder.install(tb, store)
	return store, recorder
}

// BenchmarkVirtualIDWriteUnbatched is the pre-P1-4 shape: one commit (one fsync in
// WAL mode) per new mapping.
func BenchmarkVirtualIDWriteUnbatched(b *testing.B) {
	store, recorder := newIDBatchBenchStore(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		recorder.reset()
		b.StartTimer()
		for n := 0; n < idBatchBenchmarkMappings; n++ {
			store.GetOrCreateVirtualID(fmt.Sprintf("unbatched-%d-%d", i, n), "srv-bench")
		}
		b.StopTimer()
		if got := recorder.total.Load(); got != idBatchBenchmarkMappings {
			b.Fatalf("commits = %d, want %d (one per mapping)", got, idBatchBenchmarkMappings)
		}
		b.ReportMetric(float64(recorder.total.Load()), "txns/op")
		b.ReportMetric(1, "txns/id")
		b.StartTimer()
	}
	b.StopTimer()
	if got, want := countIDMappingRows(b, store), b.N*idBatchBenchmarkMappings; got != want {
		b.Fatalf("persisted rows = %d, want %d", got, want)
	}
}

// BenchmarkVirtualIDWriteBatch is the P1-4 shape: the same mappings, one commit.
func BenchmarkVirtualIDWriteBatch(b *testing.B) {
	store, recorder := newIDBatchBenchStore(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		recorder.reset()
		b.StartTimer()
		batch := store.beginWriteBatch()
		for n := 0; n < idBatchBenchmarkMappings; n++ {
			batch.GetOrCreateVirtualID(fmt.Sprintf("batched-%d-%d", i, n), "srv-bench")
		}
		batch.commit()
		b.StopTimer()
		if got := recorder.total.Load(); got != 1 {
			b.Fatalf("commits = %d, want 1 for %d mappings", got, idBatchBenchmarkMappings)
		}
		if got := recorder.explicit.Load(); got != 1 {
			b.Fatalf("explicit transactions = %d, want 1", got)
		}
		b.ReportMetric(float64(recorder.total.Load()), "txns/op")
		b.ReportMetric(1.0/idBatchBenchmarkMappings, "txns/id")
		b.StartTimer()
	}
	b.StopTimer()
	if got, want := countIDMappingRows(b, store), b.N*idBatchBenchmarkMappings; got != want {
		b.Fatalf("persisted rows = %d, want %d (the batch must not skip writes)", got, want)
	}
}
