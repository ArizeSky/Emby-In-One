package backend

import (
	"errors"
	"testing"
)

func TestRekeyPersistentIDStateUsesPhysicalKeysAcrossStateTables(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a", "server-b")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newLocalMediaListsStore(ids.DB(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := newEpisodeInventoryStore(ids.DB(), nil); err != nil {
		t.Fatal(err)
	}

	oldEpisode := ids.GetOrCreateVirtualID("episode-a", "server-a")
	oldSeries := ids.GetOrCreateVirtualID("series-a", "server-a")
	oldInventoryEpisode := ids.GetOrCreateVirtualID("episode-b", "server-b")
	newEpisode := "new-episode-a"
	newSeries := "new-series-a"
	newInventoryEpisode := "new-episode-b"

	if err := dbInsertRebuildStateFixture(ids.DB(), oldEpisode, oldSeries, oldInventoryEpisode); err != nil {
		t.Fatal(err)
	}
	mappings := []idRebuildStateMapping{
		{OldVirtualID: oldEpisode, ServerID: "server-a", OriginalID: "episode-a", NewVirtualID: newEpisode},
		{OldVirtualID: oldEpisode, ServerID: "server-b", OriginalID: "episode-a-copy", NewVirtualID: newEpisode},
		{OldVirtualID: oldSeries, ServerID: "server-a", OriginalID: "series-a", NewVirtualID: newSeries},
		{OldVirtualID: oldInventoryEpisode, ServerID: "server-b", OriginalID: "episode-b", NewVirtualID: newInventoryEpisode},
	}
	result, err := rekeyPersistentIDState(ids.DB(), mappings)
	if err != nil {
		t.Fatalf("rekey state: %v", err)
	}
	if result.WatchProgress != 1 || result.ItemPreferences != 1 || result.LocalMediaListEntries != 1 || result.EpisodeInventory != 1 {
		t.Fatalf("unexpected rekey counts: %#v", result)
	}
	if progress, err := watch.GetProgress("user-a", newEpisode); err != nil || progress == nil || progress.SeriesVirtualID != newSeries {
		t.Fatalf("watch progress was not rekeyed: progress=%#v error=%v", progress, err)
	}
	if progress, err := watch.GetProgress("user-a", oldEpisode); err != nil || progress != nil {
		t.Fatalf("old watch progress survived: progress=%#v error=%v", progress, err)
	}
	preferences, err := watch.GetItemPreferences("user-a", []string{newEpisode, oldEpisode})
	if err != nil {
		t.Fatal(err)
	}
	if preferences[newEpisode].HideRevision == 0 || preferences[oldEpisode].HideRevision != 0 {
		t.Fatalf("preferences were not rekeyed: %#v", preferences)
	}
	var listItem, inventoryItem string
	if err := ids.DB().withReadLock(func() error {
		listItem, err = queryRebuildStateText(ids.DB(), `SELECT item_virtual_id FROM local_media_list_entries WHERE id = 'entry-a'`)
		if err != nil {
			return err
		}
		inventoryItem, err = queryRebuildStateText(ids.DB(), `SELECT virtual_item_id FROM episode_inventory_entries WHERE episode_original_id = 'episode-b'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if listItem != newEpisode || inventoryItem != newInventoryEpisode {
		t.Fatalf("other state tables were not rekeyed: list=%q inventory=%q", listItem, inventoryItem)
	}
}

func TestRekeyPersistentIDStateRejectsConflictsWithoutChanges(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	first := ids.GetOrCreateVirtualID("episode-a", "server-a")
	second := ids.GetOrCreateVirtualID("episode-b", "server-a")
	if err := ids.DB().withWriteTx(func() error {
		return ids.DB().exec(`
			INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision) VALUES ('user-a', '` + first + `', 1, 1);
			INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision) VALUES ('user-a', '` + second + `', 0, 2);
		`)
	}); err != nil {
		t.Fatal(err)
	}
	_, err = rekeyPersistentIDState(ids.DB(), []idRebuildStateMapping{
		{OldVirtualID: first, ServerID: "server-a", OriginalID: "episode-a", NewVirtualID: "same-target"},
		{OldVirtualID: second, ServerID: "server-a", OriginalID: "episode-b", NewVirtualID: "same-target"},
	})
	if !errors.Is(err, errIDRebuildStateConflict) {
		t.Fatalf("error=%v want rekey conflict", err)
	}
	preferences, err := watch.GetItemPreferences("user-a", []string{first, second, "same-target"})
	if err != nil {
		t.Fatal(err)
	}
	if len(preferences) != 2 || preferences[first].HideRevision != 1 || preferences[second].HideRevision != 2 {
		t.Fatalf("conflict changed preferences: %#v", preferences)
	}
}

func TestRekeyPersistentIDStateRollsBackEarlierTableOnLaterFailure(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newLocalMediaListsStore(ids.DB(), nil); err != nil {
		t.Fatal(err)
	}
	old := ids.GetOrCreateVirtualID("episode-a", "server-a")
	if err := dbInsertRebuildStateFixture(ids.DB(), old, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := ids.DB().withWriteTx(func() error {
		return ids.DB().exec(`CREATE TRIGGER fail_rebuild_state AFTER UPDATE OF item_virtual_id ON local_media_list_entries BEGIN SELECT RAISE(ABORT, 'forced rekey failure'); END`)
	}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = ids.DB().withWriteTx(func() error { return ids.DB().exec(`DROP TRIGGER fail_rebuild_state`) })
	}()
	_, err = rekeyPersistentIDState(ids.DB(), []idRebuildStateMapping{{
		OldVirtualID: old, ServerID: "server-a", OriginalID: "episode-a", NewVirtualID: "new-episode-a",
	}})
	if err == nil {
		t.Fatal("rekey unexpectedly succeeded")
	}
	if progress, err := watch.GetProgress("user-a", old); err != nil || progress == nil {
		t.Fatalf("watch update was not rolled back: progress=%#v error=%v", progress, err)
	}
	if progress, err := watch.GetProgress("user-a", "new-episode-a"); err != nil || progress != nil {
		t.Fatalf("rolled-back target watch row exists: progress=%#v error=%v", progress, err)
	}
}

func TestTolerantRekeyUsesNewestRevisionAndPreservesWinnerMetadata(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ids.DB().withWriteTx(func() error {
		if err := ids.DB().execParams("INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id, name, provider_tmdb, played, played_revision) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", "u", "old-a", "server-a", "orig-a", "Episode", "series-a", "series-a-original", "winner", "tmdb-winner", 0, 8); err != nil {
			return err
		}
		if err := ids.DB().execParams("INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id, name, provider_tmdb, played, played_revision) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", "u", "old-b", "server-a", "orig-b", "Episode", "series-b", "series-b-original", "stale", "tmdb-stale", 1, 3); err != nil {
			return err
		}
		if err := ids.DB().execParams("INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision) VALUES (?, ?, ?, ?)", "u", "old-a", 0, 8); err != nil {
			return err
		}
		return ids.DB().execParams("INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision) VALUES (?, ?, ?, ?)", "u", "old-b", 1, 3)
	}); err != nil {
		t.Fatal(err)
	}
	mappings := []idRebuildStateMapping{
		{OldVirtualID: "old-a", ServerID: "server-a", OriginalID: "orig-a", NewVirtualID: "target", Primary: true},
		{OldVirtualID: "old-b", ServerID: "server-a", OriginalID: "orig-b", NewVirtualID: "target", Primary: true},
		{OldVirtualID: "series-a", ServerID: "server-a", OriginalID: "series-a-original", NewVirtualID: "new-series-a", Primary: true},
		{OldVirtualID: "series-b", ServerID: "server-a", OriginalID: "series-b-original", NewVirtualID: "new-series-b", Primary: true},
	}
	if err := ids.DB().withWriteTx(func() error {
		_, err := rekeyPersistentIDStateInTransactionWithOptions(ids.DB(), mappings, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	progress, err := watch.GetProgress("u", "target")
	if err != nil || progress == nil {
		t.Fatalf("progress=%#v err=%v", progress, err)
	}
	if progress.Played || progress.PlayedRevision != 8 || progress.Name != "winner" || progress.ProviderTmdb != "tmdb-winner" || progress.SeriesVirtualID != "new-series-a" || progress.SeriesOriginalID != "series-a-original" {
		t.Fatalf("newest row did not win: %#v", progress)
	}
	prefs, err := watch.GetItemPreferences("u", []string{"target"})
	if err != nil || prefs["target"].HideFromResume || prefs["target"].HideRevision != 8 {
		t.Fatalf("preference=%#v err=%v", prefs, err)
	}
}

func TestTolerantRekeyNewerTrueAndEqualRevisionTie(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ids.DB().withWriteTx(func() error {
		rows := []struct {
			user, id, name   string
			played, revision int
		}{
			{"newer", "old-c", "older-false", 0, 2}, {"newer", "old-d", "newer-true", 1, 9},
			{"tie", "old-e", "tie-first", 0, 5}, {"tie", "old-f", "tie-second", 1, 5},
		}
		for _, row := range rows {
			if err := ids.DB().execParams("INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, name, played, played_revision) VALUES (?, ?, 'server-a', ?, 'Episode', ?, ?, ?)", row.user, row.id, row.id, row.name, row.played, row.revision); err != nil {
				return err
			}
		}
		for _, row := range []struct {
			user, id       string
			hide, revision int
		}{{"newer", "old-c", 0, 2}, {"newer", "old-d", 1, 9}} {
			if err := ids.DB().execParams("INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision) VALUES (?, ?, ?, ?)", row.user, row.id, row.hide, row.revision); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mappings := []idRebuildStateMapping{
		{OldVirtualID: "old-c", ServerID: "server-a", OriginalID: "old-c", NewVirtualID: "newer-target", Primary: true},
		{OldVirtualID: "old-d", ServerID: "server-a", OriginalID: "old-d", NewVirtualID: "newer-target", Primary: true},
		{OldVirtualID: "old-e", ServerID: "server-a", OriginalID: "old-e", NewVirtualID: "tie-target", Primary: true},
		{OldVirtualID: "old-f", ServerID: "server-a", OriginalID: "old-f", NewVirtualID: "tie-target", Primary: true},
	}
	if err := ids.DB().withWriteTx(func() error {
		_, err := rekeyPersistentIDStateInTransactionWithOptions(ids.DB(), mappings, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	newer, err := watch.GetProgress("newer", "newer-target")
	if err != nil || newer == nil || !newer.Played || newer.PlayedRevision != 9 || newer.Name != "newer-true" {
		t.Fatalf("newer true did not win: %#v err=%v", newer, err)
	}
	prefs, err := watch.GetItemPreferences("newer", []string{"newer-target"})
	if err != nil || !prefs["newer-target"].HideFromResume || prefs["newer-target"].HideRevision != 9 {
		t.Fatalf("newer hide=true did not win: %#v err=%v", prefs, err)
	}
	tied, err := watch.GetProgress("tie", "tie-target")
	if err != nil || tied == nil || tied.Played || tied.PlayedRevision != 5 || tied.Name != "tie-first" {
		t.Fatalf("equal revision tie was not deterministic: %#v err=%v", tied, err)
	}
}

func dbInsertRebuildStateFixture(db *sqliteDB, episode, series, inventoryEpisode string) error {
	return db.withWriteTx(func() error {
		if episode != "" {
			if err := db.execParams(`INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id) VALUES (?, ?, 'server-a', 'episode-a', 'Episode', ?, 'series-a')`, "user-a", episode, series); err != nil {
				return err
			}
			if err := db.execParams(`INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision) VALUES ('user-a', ?, 1, 1)`, episode); err != nil {
				return err
			}
			if err := db.execParams(`INSERT INTO local_media_list_entries (id, list_id, item_virtual_id, ordinal) VALUES ('entry-a', 'list-a', ?, 0)`, episode); err != nil {
				return err
			}
		}
		if inventoryEpisode != "" {
			if err := db.execParams(`INSERT INTO episode_inventory_entries (server_id, series_original_id, source_view_hash, generation, episode_original_id, season_original_id, season_number, episode_number, virtual_item_id, metadata_json) VALUES ('server-b', 'series-b', 'view-a', 1, 'episode-b', 'season-b', 1, 1, ?, '{}')`, inventoryEpisode); err != nil {
				return err
			}
		}
		return nil
	})
}

func queryRebuildStateText(db *sqliteDB, query string) (string, error) {
	stmt, err := db.prepare(query)
	if err != nil {
		return "", err
	}
	defer stmt.finalize()
	hasRow, err := stmt.step()
	if err != nil {
		return "", err
	}
	if !hasRow {
		return "", errors.New("query returned no row")
	}
	return stmt.columnText(0), nil
}
