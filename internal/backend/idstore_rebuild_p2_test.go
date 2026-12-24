package backend

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRebuildDatabaseBackupErrorIsRedacted(t *testing.T) {
	dataDir := t.TempDir()
	ids, err := NewIDStore(dataDir, nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	virtualID := ids.GetOrCreateVirtualID("episode-a", "server-a")
	missingDir := filepath.Join(dataDir, "private-secret-directory", "missing")
	ids.dataDir = missingDir
	_, err = ids.RebuildDatabase()
	if err == nil {
		t.Fatal("RebuildDatabase unexpectedly succeeded")
	}
	if strings.Contains(err.Error(), missingDir) || strings.Contains(err.Error(), "private-secret") {
		t.Fatalf("rebuild error leaked a filesystem path: %v", err)
	}
	if ids.ResolveVirtualID(virtualID) == nil {
		t.Fatal("mapping was cleared after backup failure")
	}
}

func TestRotateIDStoreBackupsKeepsNewestPrivateSet(t *testing.T) {
	dataDir := t.TempDir()
	paths := make([]string, 0, idStoreBackupKeep+2)
	for i := 0; i < idStoreBackupKeep+2; i++ {
		path := filepath.Join(dataDir, "mappings-backup-20260101-00000"+strconv.Itoa(i)+".db")
		if err := os.WriteFile(path, []byte("snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	newest := paths[len(paths)-1]
	if err := rotateIDStoreBackups(dataDir, newest); err != nil {
		t.Fatal(err)
	}
	entries, err := filepath.Glob(filepath.Join(dataDir, "mappings-backup-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != idStoreBackupKeep {
		t.Fatalf("backup count=%d want %d", len(entries), idStoreBackupKeep)
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("newest backup was rotated away: %v", err)
	}
	for _, path := range entries {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("backup %q mode=%#o want 0600", filepath.Base(path), info.Mode().Perm())
		}
	}
}

func TestRebuildVacuumErrorKeepsClearSentinel(t *testing.T) {
	wrapped := &idStoreRebuildVacuumError{cause: errors.New("path=/private/token")}
	if !errors.Is(wrapped, errIDStoreRebuildVacuum) {
		t.Fatal("vacuum error lost its partial-success sentinel")
	}
	if strings.Contains(wrapped.Error(), "/private/token") {
		t.Fatalf("vacuum error leaked cause: %v", wrapped)
	}
}
