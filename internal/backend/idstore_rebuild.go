package backend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

var (
	errIDStoreNotPersistent    = errors.New("ID mappings are not stored in SQLite")
	errIDStoreBatchInvalidated = errors.New("ID mapping batch was invalidated by rebuild")
	errIDStoreRebuildVacuum    = errors.New("ID mappings were cleared but database compaction failed")
)

const idStoreBackupKeep = 3

type idStoreRebuildResult struct {
	BackupFile        string
	ClearedMappings   int64
	ClearedAdditional int64
	// Cleared is true once the mapping reset transaction committed. Vacuumed
	// is reported separately because VACUUM is best-effort post-processing.
	Cleared  bool
	Vacuumed bool
}

type idRebuildPersistRow struct {
	virtualID, originalID, serverID, kind string
	lastSeen                              int64
}

type idRebuildAdditionalRow struct {
	virtualID, originalID, serverID string
}

// idStoreRebuildError deliberately hides filesystem and SQLite diagnostics from
// API/log output. Unwrap keeps errors.Is useful for the poisoned-connection and
// compaction sentinels without exposing paths, SQL or upstream identifiers.
type idStoreRebuildError struct {
	operation string
	cause     error
}

func (e *idStoreRebuildError) Error() string { return "ID mapping rebuild failed: " + e.operation }
func (e *idStoreRebuildError) Unwrap() error { return e.cause }

type idStoreRebuildVacuumError struct{ cause error }

func (e *idStoreRebuildVacuumError) Error() string { return errIDStoreRebuildVacuum.Error() }
func (e *idStoreRebuildVacuumError) Unwrap() error {
	return errors.Join(errIDStoreRebuildVacuum, e.cause)
}

// RebuildDatabase snapshots the shared database, clears persisted ID state and
// its in-memory indexes, and compacts the database. Unrelated tables and the
// server identity registry remain available to the running process. Persistent
// user/catalog state is intentionally left to the independent rekey helper; the
// clear transaction below is its integration boundary.
func (s *IDStore) RebuildDatabase() (*idStoreRebuildResult, error) {
	s.rebuildSerial.Lock()
	defer s.rebuildSerial.Unlock()
	s.enterRebuild()
	barrierHeld := true
	defer func() {
		if barrierHeld {
			s.leaveRebuild()
		}
	}()

	s.mu.Lock()
	if s.db == nil || !s.persistent {
		s.mu.Unlock()
		return nil, errIDStoreNotPersistent
	}
	if s.dataDir == "" || s.dbPath == "" {
		s.mu.Unlock()
		return nil, &idStoreRebuildError{operation: "database path is unavailable", cause: errors.New("database path is unavailable")}
	}
	mappings, primaryRows, additionalRows := s.rebuildMappingPlanLocked()
	s.mu.Unlock()
	result, err := s.rebuildMappings(mappings, primaryRows, additionalRows)
	if err != nil {
		return nil, err
	}

	// The reset is now committed and the in-memory indexes have been replaced.
	// Let new batches proceed while the potentially slow compaction only holds
	// the shared SQLite write lock. Their writes serialize after VACUUM.
	s.leaveRebuild()
	barrierHeld = false

	if err := s.db.withWriteLock(func() error { return s.db.exec("VACUUM") }); err != nil {
		return result, &idStoreRebuildVacuumError{cause: err}
	}
	result.Vacuumed = true
	return result, nil
}

func (s *IDStore) rebuildMappings(mappings []idRebuildStateMapping, primaryRows []idRebuildPersistRow, additionalRows []idRebuildAdditionalRow) (*idStoreRebuildResult, error) {
	// Tighten the directory before VACUUM INTO can create a snapshot. This
	// removes the exposure window that chmod-after-create leaves on old data dirs.
	if err := os.Chmod(s.dataDir, 0o700); err != nil {
		return nil, &idStoreRebuildError{operation: "secure database directory", cause: err}
	}

	db := s.db
	backupPath, err := s.backupDatabaseLocked(db)
	if err != nil {
		return nil, &idStoreRebuildError{operation: "create private database backup", cause: err}
	}
	if err := rotateIDStoreBackups(s.dataDir, backupPath); err != nil {
		return nil, &idStoreRebuildError{operation: "rotate database backups", cause: err}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var clearedAdditional, clearedMappings int64
	err = db.withWriteTx(func() error {
		var countErr error
		clearedAdditional, countErr = countRowsLocked(db, "id_additional_instances")
		if countErr != nil {
			return countErr
		}
		if _, err := rekeyPersistentIDStateInTransactionWithOptions(db, mappings, true); err != nil {
			return err
		}
		clearedMappings, countErr = countRowsLocked(db, "id_mappings")
		if countErr != nil {
			return countErr
		}
		if err := db.exec("DELETE FROM id_additional_instances"); err != nil {
			return err
		}
		if err := db.exec("DELETE FROM id_mappings"); err != nil {
			return err
		}
		for _, table := range []string{"id_resource_parents", "image_sources"} {
			exists, err := tableExists(db, table)
			if err != nil {
				return err
			}
			if exists {
				if err := db.exec("DELETE FROM " + table); err != nil {
					return err
				}
			}
		}
		for _, row := range primaryRows {
			if err := db.execParams(sqliteInsertIDMapping, row.virtualID, row.originalID, row.serverID, row.kind, row.lastSeen); err != nil {
				return err
			}
		}
		for _, row := range additionalRows {
			if err := db.execParams(sqliteInsertAdditionalInstance, row.virtualID, row.originalID, row.serverID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, &idStoreRebuildError{operation: "clear ID mappings", cause: err}
	}

	// Rebuild in-memory indexes directly from the rows committed above. This
	// avoids a partial in-memory state if a post-commit SELECT were to fail.
	s.resetRebuildIndexesLocked()
	for _, row := range primaryRows {
		entry := s.newEntryLocked(row.originalID, row.serverID, row.kind, row.lastSeen)
		entry.markPersisted(row.lastSeen)
		s.virtualToOriginal[row.virtualID] = entry
	}
	for _, row := range additionalRows {
		if entry, ok := s.virtualToOriginal[row.virtualID]; ok {
			i, _ := s.ensureAdditionalLocked(entry, AdditionalInstance{OriginalID: row.originalID, ServerID: row.serverID})
			entry.markAdditionalDurable(i)
		}
	}
	s.rebuildIndexesLocked()
	s.rebuildEpoch.Add(1)
	return &idStoreRebuildResult{
		BackupFile:        filepath.Base(backupPath),
		ClearedMappings:   clearedMappings,
		ClearedAdditional: clearedAdditional,
		Cleared:           true,
	}, nil
}

func (s *IDStore) rebuildMappingPlanLocked() ([]idRebuildStateMapping, []idRebuildPersistRow, []idRebuildAdditionalRow) {
	virtualIDs := make([]string, 0, len(s.virtualToOriginal))
	for virtualID := range s.virtualToOriginal {
		virtualIDs = append(virtualIDs, virtualID)
	}
	sort.Strings(virtualIDs)
	used := make(map[string]struct{}, len(virtualIDs))
	for _, virtualID := range virtualIDs {
		used[virtualID] = struct{}{}
	}
	mappings := make([]idRebuildStateMapping, 0, len(virtualIDs))
	primary := make([]idRebuildPersistRow, 0, len(virtualIDs))
	additional := make([]idRebuildAdditionalRow, 0)
	for _, oldID := range virtualIDs {
		entry := s.virtualToOriginal[oldID]
		newID := ""
		for newID == "" {
			candidate := randomHex(16)
			if _, exists := used[candidate]; !exists {
				newID, used[candidate] = candidate, struct{}{}
			}
		}
		serverID := s.serverIDLocked(entry.server)
		lastSeen := int64(0)
		if entry.times != nil {
			lastSeen = entry.times.lastSeen.Load()
		}
		mappings = append(mappings, idRebuildStateMapping{OldVirtualID: oldID, ServerID: serverID, OriginalID: entry.OriginalID, NewVirtualID: newID, Primary: true})
		primary = append(primary, idRebuildPersistRow{virtualID: newID, originalID: entry.OriginalID, serverID: serverID, kind: entry.kind.storedKind(), lastSeen: lastSeen})
		for _, other := range entry.others {
			otherServer := s.serverIDLocked(other.server)
			additional = append(additional, idRebuildAdditionalRow{virtualID: newID, originalID: other.OriginalID, serverID: otherServer})
		}
	}
	// Add non-primary physical rows only as fallback targets (not virtual mappings).
	for _, row := range additional {
		mappings = append(mappings, idRebuildStateMapping{OldVirtualID: "phys:" + row.virtualID + ":" + row.serverID + ":" + row.originalID, ServerID: row.serverID, OriginalID: row.originalID, NewVirtualID: row.virtualID, PhysicalOnly: true})
	}
	// Deduplicate additional rows by (newID, serverID, originalID) to honor the table UNIQUE constraint.
	seenRows := make(map[idRebuildAdditionalRow]bool)
	uniq := additional[:0]
	for _, row := range additional {
		if seenRows[row] {
			continue
		}
		seenRows[row] = true
		uniq = append(uniq, row)
	}
	additional = uniq
	return mappings, primary, additional
}

// resetRebuildIndexesLocked only resets ID-derived process state. Independent
// user/catalog state remains in SQLite for the separate rekey helper.
func (s *IDStore) resetRebuildIndexesLocked() {
	s.virtualToOriginal = make(map[string]*idEntry)
	s.originalToVirtual = make(map[string]string)
	s.originalIDToVirtual = make(map[string][]string)
	s.resourceParents = make(map[resourceRelationKey]resourceParentSet)
	s.imageSources = make(map[string]imageSourceEntry)
	s.displaySources = make(map[string]AdditionalInstance)
	s.displaySourcesPrev = nil
	s.activeStreamServer = make(map[string]activeStreamEntry)
	if s.imageOrder != nil {
		s.imageOrder = newImageSourceOrder(s.imageOrder.limit)
	}
	s.bumpAliasGenerationLocked()
	s.aliasChanges = nil
	s.aliasChangeFloor = s.aliasGen.Load()
}

func (s *IDStore) backupDatabaseLocked(db *sqliteDB) (string, error) {
	for attempt := 0; attempt < 8; attempt++ {
		stamp := time.Now().UTC().Format("20060102-150405.000000000")
		path := filepath.Join(s.dataDir, fmt.Sprintf("mappings-backup-%s-%s.db", stamp, randomHex(4)))
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return "", err
		}
		err := db.withWriteLock(func() error {
			return db.execParams("VACUUM INTO ?", path)
		})
		if err != nil {
			if _, statErr := os.Lstat(path); statErr == nil {
				_ = removeIfExists(path)
				continue
			}
			return "", err
		}
		if err := chmodPrivateStrict(path); err != nil {
			_ = removeIfExists(path)
			return "", err
		}
		syncParentDir(s.dataDir)
		return path, nil
	}
	return "", errors.New("could not allocate a unique database backup")
}

func rotateIDStoreBackups(dataDir, newest string) error {
	paths, err := filepath.Glob(filepath.Join(dataDir, "mappings-backup-*.db"))
	if err != nil {
		return err
	}
	regular := paths[:0]
	for _, path := range paths {
		info, statErr := os.Lstat(path)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			return statErr
		}
		if info.Mode().IsRegular() {
			regular = append(regular, path)
		}
	}
	sort.Strings(regular)
	if len(regular) <= idStoreBackupKeep {
		return nil
	}
	for _, path := range regular[:len(regular)-idStoreBackupKeep] {
		if path == newest {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	syncParentDir(dataDir)
	return nil
}

func countRowsLocked(db *sqliteDB, table string) (int64, error) {
	stmt, err := db.conn.Prepare("SELECT COUNT(*) FROM " + table)
	if err != nil {
		return 0, err
	}
	defer stmt.Finalize()
	row, err := stmt.Step()
	if err != nil {
		return 0, err
	}
	if !row {
		return 0, errors.New("count query returned no row")
	}
	return stmt.ColumnInt64(0), nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
