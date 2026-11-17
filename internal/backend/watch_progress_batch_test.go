package backend

import (
	"fmt"
	"testing"
)

func newWatchStoreForBatchTest(t *testing.T) (*IDStore, *WatchStore) {
	t.Helper()
	store := openIDStoreAt(t, t.TempDir())
	watch, err := NewWatchStore(store.DB(), nil)
	if err != nil {
		t.Fatalf("NewWatchStore: %v", err)
	}
	return store, watch
}

// The list filter reads the alias family of every candidate on the page. It used to
// issue one statement per candidate; the batched read has to answer exactly what the
// per-item read answered.
func TestGetProgressBatchMatchesPerItemReads(t *testing.T) {
	store, watch := newWatchStoreForBatchTest(t)
	ids := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		originalID := fmt.Sprintf("movie-%d", i)
		virtualID := store.GetOrCreateVirtualID(originalID, "srv-a")
		if err := watch.RecordProgress(&WatchProgress{
			ProxyUserID:    "user",
			VirtualItemID:  virtualID,
			ServerID:       "srv-a",
			OriginalItemID: originalID,
			ItemType:       "Movie",
			PositionTicks:  int64(100 + i),
			RuntimeTicks:   9000,
			Played:         i%2 == 0,
		}); err != nil {
			t.Fatalf("RecordProgress: %v", err)
		}
		ids = append(ids, virtualID)
	}
	batch, err := watch.GetProgressBatch("user", append(ids, "no-such-item"))
	if err != nil {
		t.Fatalf("GetProgressBatch: %v", err)
	}
	if len(batch) != len(ids) {
		t.Fatalf("batch returned %d rows, want %d", len(batch), len(ids))
	}
	if _, ok := batch["no-such-item"]; ok {
		t.Fatal("an unknown ID must not appear in the batch result")
	}
	for _, id := range ids {
		single, err := watch.GetProgress("user", id)
		if err != nil || single == nil {
			t.Fatalf("GetProgress(%s): %v", id, err)
		}
		if got, ok := batch[id]; !ok || got != *single {
			t.Fatalf("batch row for %s = %+v (present=%v), want %+v", id, got, ok, *single)
		}
	}
}

// The IN list is chunked, so an ID in a later chunk must still be found.
func TestGetProgressBatchChunksLongIDLists(t *testing.T) {
	store, watch := newWatchStoreForBatchTest(t)
	first := store.GetOrCreateVirtualID("movie-first", "srv-a")
	last := store.GetOrCreateVirtualID("movie-last", "srv-a")
	for _, id := range []struct{ virtualID, originalID string }{{first, "movie-first"}, {last, "movie-last"}} {
		if err := watch.RecordProgress(&WatchProgress{
			ProxyUserID: "user", VirtualItemID: id.virtualID, ServerID: "srv-a",
			OriginalItemID: id.originalID, ItemType: "Movie", Played: true,
		}); err != nil {
			t.Fatalf("RecordProgress: %v", err)
		}
	}
	query := make([]string, 0, progressBatchIDs*2)
	query = append(query, first)
	for i := 0; i < progressBatchIDs+3; i++ {
		query = append(query, fmt.Sprintf("filler-%d", i))
	}
	query = append(query, last)
	batch, err := watch.GetProgressBatch("user", query)
	if err != nil {
		t.Fatalf("GetProgressBatch: %v", err)
	}
	for _, id := range []string{first, last} {
		if _, ok := batch[id]; !ok {
			t.Fatalf("%s was lost: a multi-chunk ID list must still find every row", id)
		}
	}
}

// The union rules are what the overlay answers with, so they live in one function and
// are pinned here: favorite/played are unions, and a favorite-only row never displaces
// the position of a played one.
func TestMergeWatchProgressUnionsAliasesAndKeepsThePlayedPosition(t *testing.T) {
	rows := map[string]WatchProgress{
		"a": {ProxyUserID: "user", VirtualItemID: "a", ServerID: "srv-a", IsFavorite: true, LastPlayed: 500},
		"b": {ProxyUserID: "user", VirtualItemID: "b", ServerID: "srv-b", Played: true, PositionTicks: 900, RuntimeTicks: 1000, LastPlayed: 50},
	}
	merged := mergeWatchProgress([]string{"a", "b"}, rows)
	if merged == nil {
		t.Fatal("merge returned nil for a non-empty family")
	}
	if !merged.IsFavorite || !merged.Played {
		t.Fatalf("flags are not a union: favorite=%v played=%v", merged.IsFavorite, merged.Played)
	}
	if merged.PositionTicks != 900 || merged.RuntimeTicks != 1000 {
		t.Fatalf("position = %d/%d, want 900/1000 from the played row", merged.PositionTicks, merged.RuntimeTicks)
	}
	if merged.LastPlayed != 500 {
		t.Fatalf("last played = %d, want the newest 500", merged.LastPlayed)
	}
	if merged := mergeWatchProgress([]string{"missing"}, rows); merged != nil {
		t.Fatalf("a family with no rows must merge to nil, got %+v", merged)
	}
}

// The local state filter must match every alias of a record, not only the ID the row
// is stored under.
func TestLocalFilterStateRowsMatchesEveryAlias(t *testing.T) {
	store, watch := newWatchStoreForBatchTest(t)
	primary := store.GetOrCreateVirtualID("movie-a", "srv-a")
	alias := store.GetOrCreateVirtualID("movie-b", "srv-b")
	store.AssociateAdditionalInstance(primary, "movie-b", "srv-b")

	if err := watch.RecordProgress(&WatchProgress{
		ProxyUserID: "user", VirtualItemID: primary, ServerID: "srv-a",
		OriginalItemID: "movie-a", ItemType: "Movie", Played: true, PositionTicks: 10,
	}); err != nil {
		t.Fatalf("RecordProgress: %v", err)
	}

	app := &App{IDStore: store, WatchStore: watch}
	matched, err := app.localFilterStateRows("user", userStateFilter{played: true})
	if err != nil {
		t.Fatalf("localFilterStateRows: %v", err)
	}
	for _, id := range []string{primary, alias} {
		if _, ok := matched[id]; !ok {
			t.Fatalf("alias %s is missing from the matched set %v", id, matched)
		}
	}
}
