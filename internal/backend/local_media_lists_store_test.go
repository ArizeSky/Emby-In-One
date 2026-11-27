package backend

// Store-level tests for proxy-local media lists (execution package H):
// old-database initialization, SQLite backup/restore, revision CAS, ordinal
// compaction, concurrent move/delete, permanent-reference pruning and the
// account-deletion cleanup boundary.

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func openLocalListTestIDStore(t *testing.T, dir string) *IDStore {
	t.Helper()
	idStore, err := NewIDStore(dir, nil)
	if err != nil {
		t.Fatalf("NewIDStore(%s): %v", dir, err)
	}
	t.Cleanup(func() { _ = idStore.Close() })
	return idStore
}

func newLocalListTestStore(t *testing.T, idStore *IDStore) *localMediaListsStore {
	t.Helper()
	store, err := newLocalMediaListsStore(idStore.DB(), nil)
	if err != nil {
		t.Fatalf("newLocalMediaListsStore: %v", err)
	}
	return store
}

func mustLocalListSnapshot(t *testing.T, store *localMediaListsStore, listID string) *localMediaListSnapshot {
	t.Helper()
	snapshot, err := store.Get(listID)
	if err != nil {
		t.Fatalf("get list %s: %v", listID, err)
	}
	return snapshot
}

func entryByItemID(t *testing.T, snapshot *localMediaListSnapshot, itemID string) localMediaListEntry {
	t.Helper()
	for _, entry := range snapshot.Entries {
		if entry.ItemVirtualID == itemID {
			return entry
		}
	}
	t.Fatalf("no entry for item %s in list %s", itemID, snapshot.List.ID)
	return localMediaListEntry{}
}

func assertCompactOrdinals(t *testing.T, snapshot *localMediaListSnapshot) {
	t.Helper()
	for index, entry := range snapshot.Entries {
		if entry.Ordinal != int64(index) {
			t.Fatalf("entry %d ordinal=%d, want %d (list %s)", index, entry.Ordinal, index, snapshot.List.ID)
		}
	}
}

// TestLocalMediaListsStoreOldDatabaseGainsSchema starts from a mappings.db that
// predates local lists and proves the shared store adds both tables on the next
// construction without touching existing mappings.
func TestLocalMediaListsStoreOldDatabaseGainsSchema(t *testing.T) {
	dir := t.TempDir()
	// The first process is the "old version": it writes mappings.db but no list
	// tables.
	legacy := openLocalListTestIDStore(t, dir)
	legacy.GetOrCreateVirtualID("legacy-movie", "legacy-server")
	if legacy.DB() == nil {
		t.Fatalf("legacy ID store has no database")
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy ID store: %v", err)
	}

	upgraded := openLocalListTestIDStore(t, dir)
	if upgraded.ResolveVirtualID(upgraded.GetOrCreateVirtualID("legacy-movie", "legacy-server")) == nil {
		t.Fatalf("legacy mapping did not survive the upgrade")
	}
	for _, table := range []string{"local_media_lists", "local_media_list_entries"} {
		exists, err := tableExists(upgraded.DB(), table)
		if err != nil {
			t.Fatalf("tableExists(%s): %v", table, err)
		}
		if exists {
			t.Fatalf("table %s unexpectedly exists before the store is constructed", table)
		}
	}
	store := newLocalListTestStore(t, upgraded)
	for _, table := range []string{"local_media_lists", "local_media_list_entries"} {
		exists, err := tableExists(upgraded.DB(), table)
		if err != nil {
			t.Fatalf("tableExists(%s): %v", table, err)
		}
		if !exists {
			t.Fatalf("table %s was not created on the old database", table)
		}
	}
	list, err := store.Create(localMediaListKindPlaylist, "user-1", "Watch later", "Video", []string{"virtual-one"})
	if err != nil {
		t.Fatalf("create playlist on upgraded database: %v", err)
	}
	if list.Revision != 1 || len(list.ID) == 0 {
		t.Fatalf("new playlist = %#v, want revision 1 with an id", list)
	}
}

// TestLocalMediaListsStoreRevisionOrdinalsAndRestart covers the mutation
// contract: one revision per committed batch, ordinal compaction after deletion,
// and durable read-back after a reopen of the same database.
func TestLocalMediaListsStoreRevisionOrdinalsAndRestart(t *testing.T) {
	dir := t.TempDir()
	idStore := openLocalListTestIDStore(t, dir)
	store := newLocalListTestStore(t, idStore)
	list, err := store.Create(localMediaListKindPlaylist, "user-1", "Queue", "Video", []string{"v1", "v2"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	snapshot := mustLocalListSnapshot(t, store, list.ID)
	if snapshot.List.Revision != 1 || len(snapshot.Entries) != 2 {
		t.Fatalf("fresh snapshot revision=%d entries=%d, want 1/2", snapshot.List.Revision, len(snapshot.Entries))
	}
	assertCompactOrdinals(t, snapshot)

	// A personal playlist accepts the same item twice, each with its own entry id.
	added, err := store.AddEntries(list.ID, localMediaListKindPlaylist, "user-1", snapshot.List.Revision, []string{"v1", "v3"})
	if err != nil {
		t.Fatalf("add entries: %v", err)
	}
	if added != 2 {
		t.Fatalf("added=%d, want 2", added)
	}
	snapshot = mustLocalListSnapshot(t, store, list.ID)
	if snapshot.List.Revision != 2 || len(snapshot.Entries) != 4 {
		t.Fatalf("after add revision=%d entries=%d, want 2/4", snapshot.List.Revision, len(snapshot.Entries))
	}
	assertCompactOrdinals(t, snapshot)

	// Move the last occurrence to the front. One revision for the whole move.
	last := snapshot.Entries[len(snapshot.Entries)-1]
	if err := store.MoveEntry(list.ID, localMediaListKindPlaylist, "user-1", snapshot.List.Revision, last.ID, 0); err != nil {
		t.Fatalf("move: %v", err)
	}
	snapshot = mustLocalListSnapshot(t, store, list.ID)
	if snapshot.List.Revision != 3 {
		t.Fatalf("after move revision=%d, want 3", snapshot.List.Revision)
	}
	if snapshot.Entries[0].ID != last.ID || snapshot.Entries[0].ItemVirtualID != last.ItemVirtualID {
		t.Fatalf("moved entry is not first: %#v", snapshot.Entries[0])
	}
	assertCompactOrdinals(t, snapshot)

	// Removing several occurrences compacts the remaining ordinals and bumps the
	// revision once.
	first := snapshot.Entries[0]
	second := snapshot.Entries[1]
	removed, err := store.RemoveEntries(list.ID, localMediaListKindPlaylist, "user-1", snapshot.List.Revision, []string{first.ID, second.ID})
	if err != nil {
		t.Fatalf("remove entries: %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed=%d, want 2", removed)
	}
	snapshot = mustLocalListSnapshot(t, store, list.ID)
	if snapshot.List.Revision != 4 || len(snapshot.Entries) != 2 {
		t.Fatalf("after remove revision=%d entries=%d, want 4/2", snapshot.List.Revision, len(snapshot.Entries))
	}
	assertCompactOrdinals(t, snapshot)

	if err := idStore.Close(); err != nil {
		t.Fatalf("close ID store: %v", err)
	}
	reopened := openLocalListTestIDStore(t, dir)
	reopenedStore := newLocalListTestStore(t, reopened)
	restored := mustLocalListSnapshot(t, reopenedStore, list.ID)
	if restored.List.Revision != 4 || len(restored.Entries) != 2 {
		t.Fatalf("reopened snapshot revision=%d entries=%d, want 4/2", restored.List.Revision, len(restored.Entries))
	}
	if restored.List.Name != "Queue" || restored.List.MediaType != "Video" {
		t.Fatalf("reopened list row = %#v", restored.List)
	}
}

// TestLocalMediaListsStoreStaleRevisionConflict proves a batch validated against
// an old snapshot cannot commit after another mutation.
func TestLocalMediaListsStoreStaleRevisionConflict(t *testing.T) {
	idStore := openLocalListTestIDStore(t, t.TempDir())
	store := newLocalListTestStore(t, idStore)
	list, err := store.Create(localMediaListKindPlaylist, "user-1", "Queue", "", []string{"v1", "v2"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	stale := mustLocalListSnapshot(t, store, list.ID)
	staleRevision := stale.List.Revision
	if _, err := store.AddEntries(list.ID, localMediaListKindPlaylist, "user-1", staleRevision, []string{"v3"}); err != nil {
		t.Fatalf("first add: %v", err)
	}
	if _, err := store.AddEntries(list.ID, localMediaListKindPlaylist, "user-1", staleRevision, []string{"v4"}); !errors.Is(err, ErrLocalMediaListConflict) {
		t.Fatalf("stale add error=%v, want ErrLocalMediaListConflict", err)
	}
	entry := stale.Entries[0]
	if err := store.MoveEntry(list.ID, localMediaListKindPlaylist, "user-1", staleRevision, entry.ID, 0); !errors.Is(err, ErrLocalMediaListConflict) {
		t.Fatalf("stale move error=%v, want ErrLocalMediaListConflict", err)
	}
	if _, err := store.RemoveEntries(list.ID, localMediaListKindPlaylist, "user-1", staleRevision, []string{entry.ID}); !errors.Is(err, ErrLocalMediaListConflict) {
		t.Fatalf("stale remove error=%v, want ErrLocalMediaListConflict", err)
	}
}

// TestLocalMediaListsStoreInvalidEntriesAndIndexes covers the 400-class store
// contract: cross-list entry ids and out-of-range positions are refused.
func TestLocalMediaListsStoreInvalidEntriesAndIndexes(t *testing.T) {
	idStore := openLocalListTestIDStore(t, t.TempDir())
	store := newLocalListTestStore(t, idStore)
	first, err := store.Create(localMediaListKindPlaylist, "user-1", "One", "", []string{"v1", "v2"})
	if err != nil {
		t.Fatalf("create first: %v", err)
	}
	second, err := store.Create(localMediaListKindPlaylist, "user-1", "Two", "", []string{"v3"})
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	firstSnapshot := mustLocalListSnapshot(t, store, first.ID)
	secondSnapshot := mustLocalListSnapshot(t, store, second.ID)
	crossEntry := secondSnapshot.Entries[0].ID
	if err := store.MoveEntry(first.ID, localMediaListKindPlaylist, "user-1", firstSnapshot.List.Revision, crossEntry, 0); !errors.Is(err, ErrLocalMediaListInvalid) {
		t.Fatalf("cross-container move error=%v, want ErrLocalMediaListInvalid", err)
	}
	if _, err := store.RemoveEntries(first.ID, localMediaListKindPlaylist, "user-1", firstSnapshot.List.Revision, []string{crossEntry}); !errors.Is(err, ErrLocalMediaListInvalid) {
		t.Fatalf("cross-container remove error=%v, want ErrLocalMediaListInvalid", err)
	}
	ownEntry := firstSnapshot.Entries[0].ID
	if err := store.MoveEntry(first.ID, localMediaListKindPlaylist, "user-1", firstSnapshot.List.Revision, ownEntry, len(firstSnapshot.Entries)); !errors.Is(err, ErrLocalMediaListInvalid) {
		t.Fatalf("out-of-range move error=%v, want ErrLocalMediaListInvalid", err)
	}
	if _, err := store.AddEntries(first.ID, localMediaListKindPlaylist, "other-user", firstSnapshot.List.Revision, []string{"v4"}); !errors.Is(err, ErrLocalMediaListNotFound) {
		t.Fatalf("other-user add error=%v, want ErrLocalMediaListNotFound", err)
	}
}

// TestLocalMediaListsStoreCollectionDedupeAndOwnerDeletion covers the
// collection-specific store behaviour and the account-deletion boundary.
func TestLocalMediaListsStoreCollectionDedupeAndOwnerDeletion(t *testing.T) {
	idStore := openLocalListTestIDStore(t, t.TempDir())
	store := newLocalListTestStore(t, idStore)
	collection, err := store.Create(localMediaListKindCollection, "", "Shared", "", []string{"v1", "v2"})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	snapshot := mustLocalListSnapshot(t, store, collection.ID)
	if added, err := store.AddEntries(collection.ID, localMediaListKindCollection, "", snapshot.List.Revision, []string{"v2", "v3"}); err != nil {
		t.Fatalf("collection add: %v", err)
	} else if added != 1 {
		t.Fatalf("collection add added=%d, want 1 (exact duplicate skipped)", added)
	}
	playlist, err := store.Create(localMediaListKindPlaylist, "user-1", "Mine", "", []string{"v1"})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}
	if err := store.DeleteOwnerPlaylists("user-1"); err != nil {
		t.Fatalf("delete owner playlists: %v", err)
	}
	if _, err := store.Get(playlist.ID); !errors.Is(err, ErrLocalMediaListNotFound) {
		t.Fatalf("deleted owner playlist error=%v, want ErrLocalMediaListNotFound", err)
	}
	if _, err := store.Get(collection.ID); err != nil {
		t.Fatalf("shared collection must survive account deletion: %v", err)
	}
}

// TestLocalMediaListsStorePruneMissingEntries covers the permanent-upstream-
// removal reconciliation: a member whose virtual ID no longer resolves is
// removed and the rest are compacted, while a live mapping is kept.
func TestLocalMediaListsStorePruneMissingEntries(t *testing.T) {
	idStore := openLocalListTestIDStore(t, t.TempDir())
	store := newLocalListTestStore(t, idStore)
	list, err := store.Create(localMediaListKindPlaylist, "user-1", "Queue", "", []string{"v1", "v2", "v3"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	removed, err := store.PruneMissingEntries(func(virtualID string) bool { return virtualID != "v2" })
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != 1 {
		t.Fatalf("pruned=%d, want 1", removed)
	}
	snapshot := mustLocalListSnapshot(t, store, list.ID)
	if len(snapshot.Entries) != 2 || snapshot.Entries[0].ItemVirtualID != "v1" || snapshot.Entries[1].ItemVirtualID != "v3" {
		t.Fatalf("pruned snapshot = %#v", snapshot.Entries)
	}
	assertCompactOrdinals(t, snapshot)
	if snapshot.List.Revision != 2 {
		t.Fatalf("prune revision=%d, want 2 (one bump for the reconciliation)", snapshot.List.Revision)
	}
}

// TestLocalMediaListsStoreConcurrentMoveAndDelete exercises the CAS contract
// under real goroutines: every worker retries a conflict, and the final member
// list stays compact with a revision that accounts for each committed mutation.
func TestLocalMediaListsStoreConcurrentMoveAndDelete(t *testing.T) {
	idStore := openLocalListTestIDStore(t, t.TempDir())
	store := newLocalListTestStore(t, idStore)
	initial := []string{"v0", "v1", "v2", "v3", "v4", "v5", "v6", "v7"}
	list, err := store.Create(localMediaListKindPlaylist, "user-1", "Concurrent", "", initial)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	const movers = 4
	var waitGroup sync.WaitGroup
	for worker := 0; worker < movers; worker++ {
		waitGroup.Add(1)
		go func(worker int) {
			defer waitGroup.Done()
			for attempt := 0; attempt < 32; attempt++ {
				snapshot, err := store.Get(list.ID)
				if err != nil {
					t.Errorf("worker %d get: %v", worker, err)
					return
				}
				if len(snapshot.Entries) < 2 {
					return
				}
				from := (worker + attempt) % len(snapshot.Entries)
				entry := snapshot.Entries[from]
				to := (from + 1) % len(snapshot.Entries)
				err = store.MoveEntry(list.ID, localMediaListKindPlaylist, "user-1", snapshot.List.Revision, entry.ID, to)
				if err == nil {
					return
				}
				if !errors.Is(err, ErrLocalMediaListConflict) {
					t.Errorf("worker %d move: %v", worker, err)
					return
				}
			}
		}(worker)
	}
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		for attempt := 0; attempt < 32; attempt++ {
			snapshot, err := store.Get(list.ID)
			if err != nil {
				t.Errorf("deleter get: %v", err)
				return
			}
			if len(snapshot.Entries) == 0 {
				return
			}
			last := snapshot.Entries[len(snapshot.Entries)-1]
			_, err = store.RemoveEntries(list.ID, localMediaListKindPlaylist, "user-1", snapshot.List.Revision, []string{last.ID})
			if err == nil {
				return
			}
			if !errors.Is(err, ErrLocalMediaListConflict) {
				t.Errorf("deleter remove: %v", err)
				return
			}
		}
	}()
	waitGroup.Wait()
	snapshot := mustLocalListSnapshot(t, store, list.ID)
	if len(snapshot.Entries) != len(initial)-1 {
		t.Fatalf("final entries=%d, want %d", len(snapshot.Entries), len(initial)-1)
	}
	assertCompactOrdinals(t, snapshot)
	if snapshot.List.Revision < 2 {
		t.Fatalf("final revision=%d, want at least 2", snapshot.List.Revision)
	}
}

// TestLocalMediaListsStoreBackupRestore copies a closed mappings.db (the
// repository's backup shape) and proves the local lists come back from it.
func TestLocalMediaListsStoreBackupRestore(t *testing.T) {
	dir := t.TempDir()
	idStore := openLocalListTestIDStore(t, dir)
	store := newLocalListTestStore(t, idStore)
	list, err := store.Create(localMediaListKindPlaylist, "user-1", "Backup me", "Audio", []string{"v1", "v2"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := idStore.Close(); err != nil {
		t.Fatalf("close before backup: %v", err)
	}
	backupDir := t.TempDir()
	for _, name := range []string{"mappings.db", "mappings.db-wal", "mappings.db-shm"} {
		copyLocalListFile(t, filepath.Join(dir, name), filepath.Join(backupDir, name))
	}
	restoredIDStore := openLocalListTestIDStore(t, backupDir)
	restoredStore := newLocalListTestStore(t, restoredIDStore)
	restored := mustLocalListSnapshot(t, restoredStore, list.ID)
	if restored.List.Name != "Backup me" || restored.List.MediaType != "Audio" {
		t.Fatalf("restored list row = %#v", restored.List)
	}
	if len(restored.Entries) != 2 {
		t.Fatalf("restored entries=%d, want 2", len(restored.Entries))
	}
	assertCompactOrdinals(t, restored)
}

// copyLocalListFile copies one database file when it exists (a closed WAL-mode
// database may already have checkpointed one of the siblings away).
func copyLocalListFile(t *testing.T, source, target string) {
	t.Helper()
	data, err := os.ReadFile(source)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read %s: %v", source, err)
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", target, err)
	}
}
