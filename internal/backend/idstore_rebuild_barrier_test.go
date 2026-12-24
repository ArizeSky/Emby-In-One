package backend

import (
	"testing"
	"time"
)

func TestRebuildBarrierWaitsForNestedStateWrites(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	lists, err := newLocalMediaListsStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	oldID := ids.GetOrCreateVirtualID("item-a", "server-a")

	finishRequest := ids.beginRebuildOperation()
	rebuildDone := make(chan error, 1)
	go func() { _, err := ids.RebuildDatabase(); rebuildDone <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ids.rebuildMu.Lock()
		rebuilding := ids.rebuilding
		ids.rebuildMu.Unlock()
		if rebuilding {
			break
		}
		if time.Now().After(deadline) {
			finishRequest()
			t.Fatal("rebuild did not enter its barrier")
		}
		time.Sleep(time.Millisecond)
	}

	writeDone := make(chan error, 1)
	go func() {
		if err := watch.RecordProgress(&WatchProgress{ProxyUserID: "u", VirtualItemID: oldID, ServerID: "server-a", OriginalItemID: "item-a", Name: "Saved", PositionTicks: 42}); err != nil {
			writeDone <- err
			return
		}
		_, err := lists.Create(localMediaListKindPlaylist, "u", "Saved", "Video", []string{oldID})
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			finishRequest()
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		finishRequest()
		t.Fatal("nested state operation deadlocked behind active rebuild request")
	}
	finishRequest()
	select {
	case err := <-rebuildDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rebuild did not finish after active state operation")
	}

	newID := ids.existingVirtualID("item-a", "server-a")
	if newID == "" || newID == oldID {
		t.Fatalf("item mapping was not rebuilt: old=%q new=%q", oldID, newID)
	}
	progress, err := watch.GetProgress("u", newID)
	if err != nil || progress == nil || progress.PositionTicks != 42 || progress.Name != "Saved" {
		t.Fatalf("progress lost during rebuild: %#v err=%v", progress, err)
	}
	var entryID, entryItem string
	if err := ids.DB().withReadLock(func() error {
		stmt, err := ids.DB().prepare("SELECT id, item_virtual_id FROM local_media_list_entries")
		if err != nil {
			return err
		}
		defer stmt.finalize()
		hasRow, err := stmt.step()
		if err != nil || !hasRow {
			return err
		}
		entryID, entryItem = stmt.columnText(0), stmt.columnText(1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if entryID == "" || entryItem != newID {
		t.Fatalf("list entry was not rekeyed: id=%q item=%q want=%q", entryID, entryItem, newID)
	}
}
