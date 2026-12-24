package backend

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRebuildDatabaseBackupFailurePreservesMappings(t *testing.T) {
	dataDir := t.TempDir()
	ids, err := NewIDStore(dataDir, nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()

	virtualID := ids.GetOrCreateVirtualID("episode-a", "server-a")
	ids.dataDir = filepath.Join(dataDir, "missing-backup-directory")
	if _, err := ids.RebuildDatabase(); err == nil {
		t.Fatal("RebuildDatabase succeeded without a writable backup directory")
	}
	if got := countRowsForTest(t, ids.DB(), "id_mappings"); got != 1 {
		t.Fatalf("mapping count after backup failure=%d want 1", got)
	}
	if ids.ResolveVirtualID(virtualID) == nil {
		t.Fatal("in-memory mapping was cleared after backup failure")
	}
}

func TestRebuildDatabaseDeleteFailureRollsBackMappings(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()

	virtualID := ids.GetOrCreateVirtualID("episode-a", "server-a")
	ids.AssociateAdditionalInstance(virtualID, "episode-b", "server-b")
	if err := ids.DB().exec(`CREATE TRIGGER reject_id_mapping_delete BEFORE DELETE ON id_mappings BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatalf("create abort trigger: %v", err)
	}
	if _, err := ids.RebuildDatabase(); err == nil {
		t.Fatal("RebuildDatabase succeeded despite an aborted mapping delete")
	}
	for _, table := range []string{"id_mappings", "id_additional_instances"} {
		if got := countRowsForTest(t, ids.DB(), table); got != 1 {
			t.Errorf("%s rows after rollback=%d want 1", table, got)
		}
	}
	if ids.ResolveVirtualID(virtualID) == nil {
		t.Fatal("in-memory mapping was cleared after delete rollback")
	}
	if !ids.DB().conn.Autocommit() {
		t.Fatal("database remained in a transaction after rollback")
	}
}

func TestRebuildDatabaseDoesNotResurrectPendingBatch(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()

	batch := ids.beginWriteBatch()
	batchFinished := false
	defer func() {
		if !batchFinished {
			_ = batch.commit()
		}
	}()
	staleID := batch.GetOrCreateVirtualID("episode-a", "server-a")
	if got := countRowsForTest(t, ids.DB(), "id_mappings"); got != 0 {
		t.Fatalf("pending mapping reached SQLite before batch commit: %d rows", got)
	}
	type rebuildOutcome struct {
		result *idStoreRebuildResult
		err    error
	}
	rebuildDone := make(chan rebuildOutcome, 1)
	go func() {
		result, err := ids.RebuildDatabase()
		rebuildDone <- rebuildOutcome{result: result, err: err}
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		ids.rebuildMu.Lock()
		waitingForBatch := ids.rebuilding && ids.rebuildActive > 0
		ids.rebuildMu.Unlock()
		if waitingForBatch {
			break
		}
		select {
		case outcome := <-rebuildDone:
			t.Fatalf("RebuildDatabase returned before the open batch drained: result=%#v err=%v", outcome.result, outcome.err)
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("RebuildDatabase did not close the batch gate")
		}
	}
	if err := batch.commit(); err != nil {
		t.Fatalf("commit stale batch: %v", err)
	}
	batchFinished = true
	select {
	case outcome := <-rebuildDone:
		if outcome.err != nil {
			t.Fatalf("RebuildDatabase: %v", outcome.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RebuildDatabase did not finish after the batch drained")
	}
	if got := countRowsForTest(t, ids.DB(), "id_mappings"); got != 1 {
		t.Fatalf("rebuilt mapping count=%d want 1", got)
	}
	if ids.ResolveVirtualID(staleID) != nil {
		t.Fatal("stale batch mapping survived in memory")
	}

	currentID := ids.GetOrCreateVirtualID("episode-a", "server-a")
	if currentID == staleID {
		t.Fatal("rebuild reused the pre-rebuild virtual ID")
	}
	if got := countRowsForTest(t, ids.DB(), "id_mappings"); got != 1 {
		t.Fatalf("mapping count after fresh lookup=%d want 1", got)
	}
}

func TestLoggerSetLevelHotSwitchChangesFileFiltering(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("FILE_LOG_LEVEL", "")
	dataDir := t.TempDir()
	logger := NewLogger(LogConfig{Level: "error", FileLevel: "error", DataDir: dataDir})
	defer func() { _ = logger.Close() }()

	logger.Infof("filtered-before-switch")
	logger.SetLevel("warn")
	logger.Infof("filtered-at-warn")
	logger.Warnf("warning-after-switch")
	logger.SetLevel("debug")
	logger.Debugf("debug-after-switch")
	logger.SetLevel("off")
	logger.Errorf("filtered-at-off")
	if err := logger.Close(); err != nil {
		t.Fatalf("close logger: %v", err)
	}

	contents, err := os.ReadFile(filepath.Join(dataDir, "emby-in-one.log"))
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	logText := string(contents)
	for _, want := range []string{"warning-after-switch", "debug-after-switch"} {
		if !strings.Contains(logText, want) {
			t.Errorf("log file missing %q after level switch", want)
		}
	}
	for _, unwanted := range []string{"filtered-before-switch", "filtered-at-warn", "filtered-at-off"} {
		if strings.Contains(logText, unwanted) {
			t.Errorf("log file unexpectedly contains %q", unwanted)
		}
	}
}
