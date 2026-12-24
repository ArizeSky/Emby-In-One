package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRebuildDatabaseClearsMappingsAndPreservesWatchProgress(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "state'with-quote")
	ids, err := NewIDStore(dataDir, nil, "server-a", "server-b")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()

	virtualID := ids.GetOrCreateVirtualID("episode-a", "server-a")
	ids.AssociateAdditionalInstance(virtualID, "episode-b", "server-b")
	ids.RegisterResourceParent("episode-series", "server-b", "episode-b", "series-b")
	ids.SetImageSource(virtualID, "Primary", "tag-a", "server-b", "episode-b")
	ids.SetDisplaySource(virtualID, "server-b", "episode-b")
	ids.SetActiveStream(virtualID, "server-b")
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := watch.RecordProgress(&WatchProgress{
		ProxyUserID: "user-a", VirtualItemID: virtualID, ServerID: "server-a",
		OriginalItemID: "episode-a", ItemType: "Episode", PositionTicks: 12345,
	}); err != nil {
		t.Fatal(err)
	}

	aliasGeneration := ids.AliasGeneration()
	result, err := ids.RebuildDatabase()
	if err != nil {
		t.Fatalf("RebuildDatabase: %v", err)
	}
	if result.ClearedMappings != 1 || result.ClearedAdditional != 1 {
		t.Fatalf("unexpected cleared row counts: %#v", result)
	}
	if !strings.HasPrefix(result.BackupFile, "mappings-backup-") || !strings.HasSuffix(result.BackupFile, ".db") {
		t.Fatalf("unexpected backup file name: %q", result.BackupFile)
	}
	backupPath := filepath.Join(dataDir, result.BackupFile)
	backupInfo, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("stat backup database: %v", err)
	}
	if backupInfo.Mode().Perm() != 0o600 {
		t.Fatalf("backup permissions=%#o want 0600", backupInfo.Mode().Perm())
	}
	backupDB, err := openSQLite(backupPath)
	if err != nil {
		t.Fatalf("open backup database: %v", err)
	}
	if got := countRowsForTest(t, backupDB, "id_mappings"); got != 1 {
		t.Fatalf("backup primary mapping count=%d want 1", got)
	}
	if got := countRowsForTest(t, backupDB, "id_additional_instances"); got != 1 {
		t.Fatalf("backup additional mapping count=%d want 1", got)
	}
	if err := closeSQLite(backupDB); err != nil {
		t.Fatalf("close backup database: %v", err)
	}
	if got := countRowsForTest(t, ids.DB(), "id_mappings"); got != 1 {
		t.Fatalf("live primary mapping count=%d want 1", got)
	}
	if got := countRowsForTest(t, ids.DB(), "id_additional_instances"); got != 1 {
		t.Fatalf("live additional mapping count=%d want 1", got)
	}
	if got := countRowsForTest(t, ids.DB(), "id_resource_parents"); got != 0 {
		t.Fatalf("live resource parent count=%d want 0", got)
	}
	if got := countRowsForTest(t, ids.DB(), "image_sources"); got != 0 {
		t.Fatalf("live image source count=%d want 0", got)
	}
	newVirtualID := ids.existingVirtualID("episode-a", "server-a")
	if newVirtualID == "" || newVirtualID == virtualID {
		t.Fatalf("rebuild did not remint primary mapping: old=%q new=%q", virtualID, newVirtualID)
	}
	if resolved := ids.ResolveVirtualID(virtualID); resolved != nil {
		t.Fatalf("old mapping survived rebuild: %#v", resolved)
	}
	if got := ids.existingVirtualID("episode-a", "server-a"); got != newVirtualID {
		t.Fatalf("live primary reverse mapping=%q want %q", got, newVirtualID)
	}
	if got := ids.existingVirtualID("episode-b", "server-b"); got != newVirtualID {
		t.Fatalf("live additional reverse mapping=%q want %q", got, newVirtualID)
	}
	if matches, known := ids.resourceParentMatches("episode-series", "server-b", "episode-b", "series-b"); matches || known {
		t.Fatalf("resource parent mapping survived rebuild: match=%v known=%v", matches, known)
	}
	if source, ok := ids.ResolveImageSource(virtualID, "Primary", "tag-a"); ok {
		t.Fatalf("image source survived rebuild: source=%#v", source)
	}
	if _, ok := ids.ResolveDisplaySource(virtualID); ok {
		t.Fatal("display source survived rebuild")
	}
	if _, ok := ids.GetActiveStream(virtualID); ok {
		t.Fatal("active stream server survived rebuild")
	}
	if ids.AliasGeneration() == aliasGeneration || !ids.AliasFamiliesChangedSince(aliasGeneration, []string{virtualID}) {
		t.Fatal("rebuild did not invalidate the previous alias generation")
	}
	progress, err := watch.GetProgress("user-a", virtualID)
	if err != nil {
		t.Fatalf("read watch progress after rebuild: %v", err)
	}
	if progress != nil {
		t.Fatalf("old watch progress was not rekeyed: %#v", progress)
	}
	progress, err = watch.GetProgress("user-a", newVirtualID)
	if err != nil || progress == nil || progress.OriginalItemID != "episode-a" || progress.PositionTicks != 12345 {
		t.Fatalf("watch progress was not preserved: %#v", progress)
	}
	if err := watch.UpdatePosition("user-a", newVirtualID, 54321, 0); err != nil {
		t.Fatalf("shared watch store connection stopped working: %v", err)
	}
	if err := ids.Close(); err != nil {
		t.Fatalf("close rebuilt database: %v", err)
	}
	ids, err = NewIDStore(dataDir, nil, "server-a", "server-b")
	if err != nil {
		t.Fatalf("reopen rebuilt database: %v", err)
	}
	watch, err = NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resolved := ids.ResolveVirtualID(virtualID); resolved != nil {
		t.Fatalf("old mapping unexpectedly reloaded: %#v", resolved)
	}
	newVirtualID = ids.existingVirtualID("episode-a", "server-a")
	if newVirtualID == "" || newVirtualID == virtualID {
		t.Fatalf("reopened mapping=%q want a new mapping", newVirtualID)
	}
	if got := ids.existingVirtualID("episode-b", "server-b"); got != newVirtualID {
		t.Fatalf("additional reverse mapping=%q want %q", got, newVirtualID)
	}
	if matches, known := ids.resourceParentMatches("episode-series", "server-b", "episode-b", "series-b"); matches || known {
		t.Fatalf("resource parent row unexpectedly reloaded: match=%v known=%v", matches, known)
	}
	if source, ok := ids.ResolveImageSource(virtualID, "Primary", "tag-a"); ok {
		t.Fatalf("image source unexpectedly reloaded: source=%#v", source)
	}
	progress, err = watch.GetProgress("user-a", newVirtualID)
	if err != nil || progress == nil || progress.PositionTicks != 54321 {
		t.Fatalf("watch progress row was not persisted by rebuild: progress=%#v error=%v", progress, err)
	}
}

func countRowsForTest(t *testing.T, db *sqliteDB, table string) int64 {
	t.Helper()
	var count int64
	if err := db.withReadLock(func() error {
		var err error
		count, err = countRowsLocked(db, table)
		return err
	}); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func TestAdminIDMappingsRebuildResponse(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a", "server-b")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	virtualID := ids.GetOrCreateVirtualID("episode-a", "server-a")
	ids.AssociateAdditionalInstance(virtualID, "episode-b", "server-b")

	app := &App{IDStore: ids}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/id-mappings/rebuild", nil)
	response := httptest.NewRecorder()
	app.handleAdminIDMappingsRebuild(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Success           bool         `json:"success"`
		BackupFile        string       `json:"backupFile"`
		ClearedMappings   int64        `json:"clearedMappings"`
		ClearedAdditional int64        `json:"clearedAdditional"`
		IDMappings        IDStoreStats `json:"idMappings"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !payload.Success || payload.BackupFile == "" || payload.ClearedMappings != 1 || payload.ClearedAdditional != 1 {
		t.Fatalf("unexpected rebuild response: %#v", payload)
	}
	if payload.IDMappings.MappingCount != 1 {
		t.Fatalf("in-memory mapping stats changed: %#v", payload.IDMappings)
	}
}
