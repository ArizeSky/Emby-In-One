package backend

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type AdditionalInstance struct {
	OriginalID string
	ServerID   string
}

type ResolvedID struct {
	OriginalID     string
	ServerID       string
	OtherInstances []AdditionalInstance
}

type IDStoreStats struct {
	MappingCount int  `json:"mappingCount"`
	Persistent   bool `json:"persistent"`
}

type activeStreamEntry struct {
	OriginalID string
	ServerID   string
	CreatedAt  time.Time
}

type imageSourceEntry struct {
	ServerID   string
	OriginalID string
	// UpdatedAt is the freshness used by PruneImageSources. Zero values (a hint
	// restored from a pre-TTL table) are pruned on the first tick.
	UpdatedAt time.Time
	persisted bool // the image_sources row matches this hint
}

// activeStreamTTL bounds how long a recorded playback server stays valid.
const activeStreamTTL = 4 * time.Hour

type IDStore struct {
	mu sync.RWMutex
	// rebuildSerial prevents two administrative rebuilds from interleaving
	// their snapshots, epoch changes and post-reset compactions.
	rebuildSerial sync.Mutex
	// rebuildMu guards the rebuild barrier. A rebuild closes the gate for new
	// batches and epochs out in-flight batches before replacing mapping indexes.
	rebuildMu     sync.Mutex
	rebuildCond   *sync.Cond
	rebuildActive int
	rebuilding    bool
	rebuildEpoch  atomic.Uint64
	db            *sqliteDB
	dataDir       string
	dbPath        string
	persistent    bool
	logger        *Logger

	serverNumbers       map[string]serverNumber
	serverIDs           []string
	virtualToOriginal   map[string]*idEntry
	originalToVirtual   map[string]string
	originalIDToVirtual map[string][]string           // originalID → virtual IDs known for it
	activeStreamServer  map[string]activeStreamEntry  // virtualItemID → last-chosen server
	imageSources        map[string]imageSourceEntry   // virtualID|type|tag → real image source
	displaySources      map[string]AdditionalInstance // virtualID → display winner's real instance (current generation)
	// Two-generation approximate LRU for displaySources: writes fill the current
	// map up to half the limit and rotate it into displaySourcesPrev, dropping the
	// older generation in O(1) without per-entry list nodes. Both maps are guarded
	// by mu and hold disjoint keys.
	displaySourcesPrev map[string]AdditionalInstance
	imageOrder         *imageSourceOrder
	displayLimit       int // configured before use; zero selects displaySourceMaxEntries
	// Pending ownership is visible immediately. Each caller must still
	// persist the edge itself until a commit marks it durable under mu.
	resourceParents map[resourceRelationKey]resourceParentSet
	// aliasGen changes whenever an existing alias family may have changed: an
	// entry gained or lost a physical copy, a mapping was dropped, or the indexes
	// were rebuilt. Minting a mapping for a pair no entry holds yet cannot join an
	// existing family and leaves it alone. It is bumped under the write lock and
	// read without it; see AliasGeneration.
	aliasGen atomic.Uint64
	// aliasChanges is the bounded log of recent generation steps, oldest first;
	// aliasChangeFloor is the newest generation no longer covered by it. Both
	// are guarded by mu.
	aliasChanges     []aliasChange
	aliasChangeFloor uint64
}

func NewIDStore(dataDir string, logger *Logger, upstreamIDs ...string) (*IDStore, error) {
	return newIDStoreWithProfile(dataDir, logger, profileFor(standardProfile), upstreamIDs...)
}

func newIDStoreWithProfile(dataDir string, logger *Logger, p resourceProfile, upstreamIDs ...string) (*IDStore, error) {
	if dataDir == "" {
		dataDir = defaultDataDir()
	}
	// The data directory carries password hashes and per-user watch history; a
	// world-traversable directory would let a local user read whatever the files
	// expose. Only the service user (and root) may enter it.
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}

	store := &IDStore{
		dataDir:             dataDir,
		dbPath:              filepath.Join(dataDir, "mappings.db"),
		logger:              logger,
		virtualToOriginal:   map[string]*idEntry{},
		originalToVirtual:   map[string]string{},
		originalIDToVirtual: map[string][]string{},
		activeStreamServer:  map[string]activeStreamEntry{},
		imageSources:        map[string]imageSourceEntry{},
		displaySources:      map[string]AdditionalInstance{},
	}
	store.rebuildCond = sync.NewCond(&store.rebuildMu)

	store.displayLimit = p.display
	if p.images < imageSourceMaxEntries {
		store.imageOrder = newImageSourceOrder(p.images)
	}
	dbPath := store.dbPath
	// Pre-create the database (and its journal siblings) with owner-only mode so a
	// permissive umask cannot leave a readable window before openSQLite runs.
	if err := ensurePrivateDatabaseFile(dbPath); err != nil {
		return nil, err
	}
	db, err := openSQLite(dbPath)
	if err != nil {
		if logger != nil {
			logger.Errorf("SQLite unavailable (%v): persistent storage is disabled for this process; ID mappings, watch history and client preferences will not survive a restart", err)
		}
		return store, nil
	}
	if p.sqlitePragmas != "" {
		if err := db.exec(p.sqlitePragmas); err != nil {
			_ = closeSQLite(db)
			return nil, fmt.Errorf("SQLite resource profile: %w", err)
		}
	}
	if err := migrateDatabaseToServerID(db, dbPath, upstreamIDs, logger); err != nil {
		if logger != nil {
			logger.Errorf("SQLite database migration failed: %v", err)
		}
		_ = closeSQLite(db)
		return nil, fmt.Errorf("migrate database to server_id: %w", err)
	}
	if err := db.exec(`
        PRAGMA journal_mode = WAL;
        CREATE TABLE IF NOT EXISTS pending_upstream_deletions (
            server_id TEXT PRIMARY KEY NOT NULL,
            operation_id TEXT NOT NULL UNIQUE,
            request_key TEXT NOT NULL
        );
        CREATE TABLE IF NOT EXISTS id_mappings (
            virtual_id TEXT PRIMARY KEY,
            original_id TEXT NOT NULL,
            server_id TEXT NOT NULL,
            kind TEXT NOT NULL DEFAULT 'resource',
            last_seen INTEGER NOT NULL DEFAULT 0
        );
        -- Lookups by original id are answered from memory; the index only cost
        -- a second B-tree write per mapping.
        DROP INDEX IF EXISTS idx_original;
        CREATE TABLE IF NOT EXISTS id_additional_instances (
            virtual_id TEXT NOT NULL,
            original_id TEXT NOT NULL,
            server_id TEXT NOT NULL,
            UNIQUE(virtual_id, original_id, server_id)
        );
        -- The UNIQUE index above already covers virtual_id-prefixed lookups.
        DROP INDEX IF EXISTS idx_additional_virtual;
    `); err != nil {
		_ = closeSQLite(db)
		return nil, err
	}
	// PRAGMA journal_mode returns the mode actually in effect; ignore the result
	// and a filesystem that refuses WAL would silently run a different
	// durability/concurrency profile than the code assumes. Verify it instead,
	// and state the real mode when it is not WAL (the single-connection design
	// does not depend on WAL for correctness, but operators must not be told
	// "WAL" when it is not).
	switch mode, modeErr := db.queryText(`PRAGMA journal_mode`); {
	case modeErr != nil:
		_ = closeSQLite(db)
		return nil, fmt.Errorf("sqlite journal_mode: %w", modeErr)
	case !strings.EqualFold(mode, "wal"):
		if logger != nil {
			logger.Warnf("SQLite journal_mode is %q, not WAL; continuing with the mode the filesystem accepted", mode)
		}
	default:
		// In WAL mode NORMAL syncs only at checkpoints: a process crash loses
		// nothing, a power loss may lose the last commits but never corrupts the
		// database. Outside WAL the default FULL stays.
		// A checkpoint resets the WAL but leaves the file at its high-water mark;
		// the limit truncates it back after a burst (for example an upstream scan).
		if err := db.exec(`PRAGMA synchronous = NORMAL; PRAGMA journal_size_limit = 67108864`); err != nil {
			_ = closeSQLite(db)
			return nil, fmt.Errorf("sqlite synchronous: %w", err)
		}
	}
	// CREATE TABLE IF NOT EXISTS leaves an existing table alone, so a database
	// written before the mapping life cycle existed still needs the two columns.
	if err := ensureIDMappingLifecycleSchema(db); err != nil {
		_ = closeSQLite(db)
		return nil, err
	}
	store.db = db
	db.rebuildOwner = store
	store.persistent = true
	// The database holds user password hashes and per-user watch history. SQLite
	// may create files with the process umask, and rollback-journal mode (used
	// during the migration above) adds a -journal sibling. Tighten every current
	// and potential sibling; a failure here is a startup error, not a warning.
	if err := chmodPrivateStrict(dbPath, dbPath+"-wal", dbPath+"-shm", dbPath+"-journal"); err != nil {
		_ = closeSQLite(db)
		return nil, fmt.Errorf("sqlite file permissions: %w", err)
	}
	if err := store.load(); err != nil {
		_ = closeSQLite(db)
		return nil, err
	}
	if err := store.loadResourceRelations(); err != nil {
		_ = closeSQLite(db)
		return nil, err
	}
	if err := store.loadImageSources(); err != nil {
		_ = closeSQLite(db)
		return nil, err
	}
	if logger != nil {
		logger.Infof("SQLite ID store initialized: %d primary mapping(s), %d additional instance mapping(s) loaded", len(store.virtualToOriginal), store.additionalCount())
	}
	return store, nil
}

// DB returns the underlying database handle for shared access.
func (s *IDStore) DB() *sqliteDB {
	return s.db
}

func (s *IDStore) additionalCount() int {
	count := 0
	for _, entry := range s.virtualToOriginal {
		count += len(entry.others)
	}
	return count
}

func (s *IDStore) load() error {
	if s.db == nil {
		return nil
	}
	stmt, err := s.db.prepare(`SELECT virtual_id, original_id, server_id, kind, last_seen FROM id_mappings`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return err
		}
		if !hasRow {
			break
		}
		virtualID := stmt.columnText(0)
		originalID := stmt.columnText(1)
		serverID := stmt.columnText(2)
		// Everything read back from id_mappings is durable by definition.
		seen := stmt.columnInt64(4)
		entry := s.newEntryLocked(originalID, serverID, stmt.columnText(3), seen)
		entry.markPersisted(seen)
		s.virtualToOriginal[virtualID] = entry
		s.originalToVirtual[compositeKey(originalID, serverID)] = virtualID
	}

	addStmt, err := s.db.prepare(`SELECT virtual_id, original_id, server_id FROM id_additional_instances`)
	if err != nil {
		return err
	}
	defer addStmt.finalize()
	for {
		hasRow, err := addStmt.step()
		if err != nil {
			return err
		}
		if !hasRow {
			break
		}
		virtualID := addStmt.columnText(0)
		originalID := addStmt.columnText(1)
		serverID := addStmt.columnText(2)
		if entry, ok := s.virtualToOriginal[virtualID]; ok {
			i, _ := s.ensureAdditionalLocked(entry, AdditionalInstance{OriginalID: originalID, ServerID: serverID})
			entry.markAdditionalDurable(i)
			s.originalToVirtual[compositeKey(originalID, serverID)] = virtualID
		}
	}
	s.rebuildIndexesLocked()
	return nil
}

func (s *IDStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return closeSQLite(s.db)
}

func compositeKey(originalID, serverID string) string {
	return originalID + ":" + serverID
}

// id_mappings and id_additional_instances rows are written one per mapping. One
// client-visible operation (a response rewrite, a merged item list) can mint
// hundreds of them, so the rows of one operation are collected in an idWriteBatch
// and committed once instead of once per row: every commit is an fsync in WAL
// mode. The commit still runs under the store lock, because the rows it writes are
// serialized from the live entries at that moment.
const (
	sqliteInsertIDMapping          = `INSERT OR IGNORE INTO id_mappings (virtual_id, original_id, server_id, kind, last_seen) VALUES (?, ?, ?, ?, ?)`
	sqliteInsertAdditionalInstance = `INSERT OR IGNORE INTO id_additional_instances (virtual_id, original_id, server_id) VALUES (?, ?, ?)`
)

// idBatchRow names one mapping a deferred batch is responsible for. The pair is
// what was minted or associated at call time; commit re-reads the live entry, so
// a re-home that happened while the batch was open wins over these values.
type idBatchRow struct {
	additional bool
	// Only valid on rows rebuilt from the live slice inside commitBatch.
	// The store lock keeps indices stable through the transaction.
	additionalIndex int32
	virtualID       string
	originalID      string
	serverID        string
	// kind and lastSeen are serialized from the live entry at commit time, so a
	// promotion that happened while the batch was open is written correctly.
	// Additional-instance rows have no life cycle and leave them zero.
	kind     string
	lastSeen int64
}

// idWriteBatch defers the durable half of GetOrCreateVirtualID and
// AssociateAdditionalInstance for the duration of one operation.
//
// Memory indexes are updated immediately. Ordinary batches queue touched IDs
// and commit their live rows before returning. Candidate merges also defer edges
// and image hints for off-page items. Their response writer calls persistEmitted
// after pagination. Finish populating a batch before committing it.
type idWriteBatch struct {
	store      *IDStore
	deferred   bool
	pageScoped bool // defer ownership and images as well as mappings
	epoch      uint64

	mu      sync.Mutex
	pending []idBatchRow
	// relations are the ownership edges of the same operation. They are written by
	// the same commit: a page registers one edge per episode, and each of them used
	// to cost its own fsync.
	relations []resourceParentRow
	// images holds image-owner hints recorded by this operation. They share the
	// mapping transaction: one page can record a hint per tag, and each one used
	// to cost its own autocommit.
	images map[string]imageSourceRow
	closed bool
}

// beginWriteBatch starts collecting the mapping rows of one operation. The
// caller must commit the batch on every path (begin + defer commit, or an
// explicit commit before the response is written).
func (s *IDStore) beginWriteBatch() *idWriteBatch {
	s.rebuildMu.Lock()
	if s.rebuildCond == nil {
		s.rebuildCond = sync.NewCond(&s.rebuildMu)
	}
	for s.rebuilding && s.rebuildActive == 0 {
		s.rebuildCond.Wait()
	}
	s.rebuildActive++
	epoch := s.rebuildEpoch.Load()
	s.rebuildMu.Unlock()
	return &idWriteBatch{store: s, epoch: epoch}
}

// beginRebuildOperation holds the rebuild barrier across a state-store operation.
// Callers that also need the IDStore lock must acquire this lease first.
func (s *IDStore) beginRebuildOperation() func() {
	if s == nil {
		return func() {}
	}
	s.rebuildMu.Lock()
	if s.rebuildCond == nil {
		s.rebuildCond = sync.NewCond(&s.rebuildMu)
	}
	for s.rebuilding && s.rebuildActive == 0 {
		s.rebuildCond.Wait()
	}
	s.rebuildActive++
	s.rebuildMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(s.finishWriteBatch)
	}
}

func (s *IDStore) waitForRebuild() {
	s.rebuildMu.Lock()
	if s.rebuildCond == nil {
		s.rebuildCond = sync.NewCond(&s.rebuildMu)
	}
	for s.rebuilding && s.rebuildActive == 0 {
		s.rebuildCond.Wait()
	}
	s.rebuildMu.Unlock()
}

func (s *IDStore) enterRebuild() {
	s.rebuildMu.Lock()
	if s.rebuildCond == nil {
		s.rebuildCond = sync.NewCond(&s.rebuildMu)
	}
	s.rebuilding = true
	for s.rebuildActive > 0 {
		s.rebuildCond.Wait()
	}
	s.rebuildMu.Unlock()
}

func (s *IDStore) leaveRebuild() {
	s.rebuildMu.Lock()
	s.rebuilding = false
	if s.rebuildCond != nil {
		s.rebuildCond.Broadcast()
	}
	s.rebuildMu.Unlock()
}

func (s *IDStore) finishWriteBatch() {
	s.rebuildMu.Lock()
	if s.rebuildActive > 0 {
		s.rebuildActive--
	}
	if s.rebuildActive == 0 && s.rebuildCond != nil {
		s.rebuildCond.Broadcast()
	}
	s.rebuildMu.Unlock()
}

func (s *IDStore) batchEpochCurrent(batch *idWriteBatch) bool {
	return batch == nil || s.rebuildEpoch.Load() == batch.epoch
}

// GetOrCreateVirtualID is the batched form of IDStore.GetOrCreateVirtualID.
func (b *idWriteBatch) GetOrCreateVirtualID(originalID, serverID string) string {
	return b.store.getOrCreateVirtualID(originalID, serverID, idKindResource, b)
}

// AssociateAdditionalInstance is the batched form of the store method.
func (b *idWriteBatch) AssociateAdditionalInstance(virtualID, originalID, serverID string) {
	if b == nil || b.store == nil || !b.store.batchEpochCurrent(b) {
		return
	}
	b.store.associateAdditionalInstance(virtualID, originalID, serverID, b)
}

// enqueue records a row for the batch commit. It reports false once the batch has
// been committed, so a late caller writes the row itself instead of losing it.
func (b *idWriteBatch) enqueue(row idBatchRow) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.pending = append(b.pending, row)
	return true
}

// enqueueRelation records one ownership edge for the batch commit. It reports false
// once the batch has been committed, so a late caller writes the edge itself instead
// of losing it.
func (b *idWriteBatch) enqueueRelation(row resourceParentRow) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	if !b.pageScoped {
		b.relations = append(b.relations, row)
	}
	return true
}

// commit writes the mappings this batch is responsible for. A batch holding a
// single row uses plain autocommit statements: wrapping one INSERT in
// BEGIN/COMMIT costs more than it saves, and a response that minted one ID then
// behaves exactly like the unbatched path.
func (b *idWriteBatch) commit() error {
	if b == nil || b.store == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	pending := b.pending
	relations := b.relations
	b.pending = nil
	b.relations = nil
	images := b.images
	b.images = nil
	b.closed = true
	b.mu.Unlock()
	defer b.store.finishWriteBatch()
	if len(pending) == 0 && len(relations) == 0 && len(images) == 0 {
		return nil
	}
	return b.store.commitBatchAtEpoch(pending, relations, images, b.epoch)
}

// commitBatch persists the identities one batch touched from their live in-memory
// state instead of replaying the rows recorded when they were minted.
//
// That is the only way to stay correct across a re-home: a response can mint
// film-a@server-a, link film-b@server-b, and lose server-a before the batch
// commits. At mint time the primary row does not exist yet, so the promotion
// UPDATE in RemoveByServerID matched nothing; replaying the mint-time row would
// write the removed primary and keep only the survivor as an additional instance,
// i.e. the virtual identity would vanish on the next restart. Reading the live
// entry gives the promoted primary and the surviving instances instead. An
// identity that was removed entirely while the batch was open is skipped, so a
// commit never resurrects a mapping this process has already forgotten.
//
// Serializing and writing under the store lock is what keeps two committers and a
// concurrent RemoveByServerID from interleaving: whoever writes last sees the live
// entry, and INSERT OR IGNORE keeps the overlapping writes idempotent.
func (s *IDStore) commitBatch(pending []idBatchRow, relations []resourceParentRow, images map[string]imageSourceRow) error {
	return s.commitBatchAtEpoch(pending, relations, images, s.rebuildEpoch.Load())
}

func (s *IDStore) commitBatchAtEpoch(pending []idBatchRow, relations []resourceParentRow, images map[string]imageSourceRow, epoch uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rebuildEpoch.Load() != epoch {
		// The rebuild has already replaced both memory and SQLite. A late batch
		// is stale by definition; dropping it is safer than replaying its rows.
		return nil
	}

	touched := make([]string, 0, len(pending))
	seen := make(map[string]bool, len(pending))
	for _, row := range pending {
		if seen[row.virtualID] {
			continue
		}
		seen[row.virtualID] = true
		touched = append(touched, row.virtualID)
	}
	sort.Strings(touched)

	var primaryRows, additionalRows []idBatchRow
	for _, virtualID := range touched {
		entry, ok := s.virtualToOriginal[virtualID]
		if !ok {
			continue
		}
		if !entry.persisted {
			row := s.primaryRowLocked(virtualID, entry)
			primaryRows = append(primaryRows, row)
		}
		if !s.hasPendingInstancesLocked(entry) {
			continue
		}
		for i, instance := range entry.others {
			if instance.durable {
				continue
			}
			additionalRows = append(additionalRows, s.additionalRowLocked(virtualID, entry, i))
		}
	}
	// Ownership edges are serialized from the live state for the same reason the
	// mappings are: the batch was opened when they were registered, and a
	// RemoveByServerID in between has already forgotten them. Writing the recorded
	// rows would resurrect an edge for a server that is gone.
	liveRelations := make([]resourceParentRow, 0, len(relations))
	for _, relation := range relations {
		key := resourceRelationKey{relation.kind, relation.serverID, relation.resourceID}
		present, durable := s.relationLocked(key, relation.parentID)
		if !present {
			continue
		}
		if durable {
			continue // another caller persisted it while this batch was open
		}
		liveRelations = append(liveRelations, relation)
	}
	for key, row := range images {
		entry := s.imageSources[key]
		if entry.persisted || entry.ServerID != row.serverID || entry.OriginalID != row.originalID ||
			entry.UpdatedAt.UnixMilli() != row.updatedAt {
			delete(images, key) // a newer hint, a prune, or an earlier commit won
		}
	}
	if len(primaryRows)+len(additionalRows)+len(liveRelations)+len(images) == 0 {
		return nil
	}
	if s.db == nil {
		// Memory-only store: there is nothing to write, so stop asking the next
		// resolve to retry. Ownership edges are memory-only in this mode anyway.
		for _, row := range primaryRows {
			s.virtualToOriginal[row.virtualID].persisted = true
		}
		return nil
	}
	if err := s.writeBatchRows(primaryRows, additionalRows, liveRelations, images); err != nil {
		// Same contract as the unbatched path: the mapping keeps resolving in this
		// process and the durability loss is reported, never swallowed. The entries
		// stay unpersisted, so the next caller that hands out the ID retries.
		if s.logger != nil {
			// Original IDs can contain upstream URLs or session credentials.
			s.logger.Warnf("idstore: persist mapping batch failed (primary=%d, copies=%d, edges=%d, images=%d)", len(primaryRows), len(additionalRows), len(liveRelations), len(images))
		}
		return err
	}
	for _, row := range primaryRows {
		entry := s.virtualToOriginal[row.virtualID]
		entry.markPersisted(row.lastSeen)
	}
	for _, row := range additionalRows {
		s.virtualToOriginal[row.virtualID].markAdditionalDurable(int(row.additionalIndex))
	}
	for _, relation := range liveRelations {
		s.putRelationLocked(resourceRelationKey{relation.kind, relation.serverID, relation.resourceID}, relation.parentID, true)
	}
	for key := range images {
		entry := s.imageSources[key]
		entry.persisted = true
		s.imageSources[key] = entry
	}
	return nil
}

// writeBatchRows persists the serialized rows of one batch: one transaction for
// the whole batch, or one autocommit write for a single row.
func (s *IDStore) writeBatchRows(primary, additional []idBatchRow, relations []resourceParentRow, images map[string]imageSourceRow) error {
	write := func() error {
		if len(primary) > 0 {
			stmt, err := s.db.prepare(sqliteUpsertIDMapping)
			if err != nil {
				return err
			}
			defer stmt.finalize()
			for _, row := range primary {
				if err := stmt.exec(row.virtualID, row.originalID, row.serverID, row.effectiveKind(), row.lastSeen); err != nil {
					return err
				}
			}
		}
		if len(additional) > 0 {
			stmt, err := s.db.prepare(sqliteInsertAdditionalInstance)
			if err != nil {
				return err
			}
			defer stmt.finalize()
			for _, row := range additional {
				if err := stmt.exec(row.virtualID, row.originalID, row.serverID); err != nil {
					return err
				}
			}
		}
		if len(relations) > 0 {
			stmt, err := s.db.prepare(sqliteInsertResourceParent)
			if err != nil {
				return err
			}
			defer stmt.finalize()
			for _, relation := range relations {
				if err := stmt.exec(relation.kind, relation.serverID, relation.resourceID, relation.parentID); err != nil {
					return err
				}
			}
		}
		return s.writeBatchImageSources(images)
	}
	if len(primary)+len(additional)+len(relations)+len(images) == 1 {
		return s.db.writeStatements(write)
	}
	return s.db.withWriteTx(write)
}

// A re-home or session promotion can leave an obsolete primary row. Update it
// in place to retain dependent rows, and preserve any fresher last_seen value.
const sqliteUpsertIDMapping = sqliteInsertIDMapping + `
	ON CONFLICT(virtual_id) DO UPDATE SET
		original_id = excluded.original_id, server_id = excluded.server_id,
		kind = excluded.kind, last_seen = MAX(id_mappings.last_seen, excluded.last_seen)
	WHERE id_mappings.original_id != excluded.original_id OR id_mappings.server_id != excluded.server_id
	   OR (id_mappings.kind = 'session') != (excluded.kind = 'session')
	   OR id_mappings.last_seen < excluded.last_seen`

// persistPrimaryRow is used for a repair under the connection write lock.
func (s *IDStore) persistPrimaryRow(row idBatchRow) error {
	return s.db.execParams(sqliteUpsertIDMapping, row.virtualID, row.originalID, row.serverID, row.effectiveKind(), row.lastSeen)
}

// logPersistFailure reports a mapping that could not be written, keeping the
// degraded-but-usable behaviour of the unbatched path: the mapping is already
// registered so the item keeps resolving until the process ends, and only its
// durability is lost.
func (s *IDStore) logPersistFailure(row idBatchRow, err error) {
	if s.logger == nil {
		return
	}
	if row.additional {
		s.logger.Warnf("idstore: persist additional instance %s -> %s@%s: %v", row.virtualID, row.originalID, row.serverID, err)
		return
	}
	s.logger.Warnf("idstore: persist mapping %s -> %s@%s: %v", row.virtualID, row.originalID, row.serverID, err)
}

// GetOrCreateVirtualID mints or looks up a resource mapping: the identity classes
// that a client may keep across restarts (items, containers, users).
func (s *IDStore) GetOrCreateVirtualID(originalID, serverID string) string {
	return s.getOrCreateVirtualID(originalID, serverID, idKindResource, nil)
}

// getOrCreateVirtualID writes synchronously without a batch. A regular batch
// commits at the end of the operation. Deferred merges persist at page emission.
func (s *IDStore) getOrCreateVirtualID(originalID, serverID, kind string, batch *idWriteBatch) string {
	if originalID == "" {
		return originalID
	}
	if batch == nil {
		s.waitForRebuild()
	}
	if !s.batchEpochCurrent(batch) {
		return originalID
	}
	pair := AdditionalInstance{OriginalID: originalID, ServerID: serverID}
	key := compositeKey(originalID, serverID)
	s.mu.RLock()
	existing := s.originalToVirtual[key]
	if entry := s.virtualToOriginal[existing]; entry != nil && entry.kind != sessionMapping &&
		s.canReusePairLocked(entry, pair, batch) && (batch.defersMappings() || !s.hasPendingInstancesLocked(entry)) {
		s.mu.RUnlock()
		return existing
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.batchEpochCurrent(batch) {
		return originalID
	}
	if existing, ok := s.originalToVirtual[key]; ok {
		// A resource reference promotes a session mapping: the same upstream string
		// is now an item ID a client may present after any restart, so the row must
		// stop being collectable. The reverse never happens.
		entry := s.virtualToOriginal[existing]
		if entry != nil {
			s.observeEntryKindLocked(entry, kind)
		}
		// The mapping may have been minted by another request's batch that has not
		// committed yet, and the memory index already answers for it. Returning it
		// untouched would let this caller's response carry an ID that exists only in
		// this process, so the caller persists it too.
		s.persistEntryLocked(existing, batch)
		if entry != nil {
			s.persistPendingInstancesLocked(existing, entry, batch)
		}
		return existing
	}
	virtualID := randomHex(16)
	var seen int64
	if kind == idKindSession {
		seen = time.Now().Unix()
	}
	entry := s.newEntryLocked(originalID, serverID, kind, seen)
	s.persistNewEntryLocked(virtualID, entry, batch)
	// The index answered "no mapping" for this pair, so normally no entry holds
	// it and the new entry starts its own family. Should an entry hold it anyway
	// (an index out of step), the new entry joins that family: mark the change.
	joinsFamily := s.pairHeldLocked(originalID, serverID)
	s.virtualToOriginal[virtualID] = entry
	s.originalToVirtual[key] = virtualID
	s.originalIDToVirtual[originalID] = append(s.originalIDToVirtual[originalID], virtualID)
	if joinsFamily {
		s.bumpAliasFamiliesLocked(s.pairHoldersLocked([]string{virtualID}, originalID))
	}
	return virtualID
}

// persistEntryLocked makes sure the durable primary row of an entry that already
// exists in memory is written before the caller returns. A caller with a batch
// adds the row to its own commit, which runs before its response; a caller without
// one has to write it synchronously, because the ID it is about to hand out must
// survive a restart on its own.
func (s *IDStore) persistEntryLocked(virtualID string, batch *idWriteBatch) {
	entry, ok := s.virtualToOriginal[virtualID]
	if !ok || entry.persisted || batch.defersMappings() {
		return
	}
	if s.db == nil {
		entry.persisted = true
		return
	}
	row := s.primaryRowLocked(virtualID, entry)
	if batch != nil && batch.enqueue(row) {
		return
	}
	if err := s.db.writeStatements(func() error { return s.persistPrimaryRow(row) }); err != nil {
		s.logPersistFailure(row, err)
		return
	}
	entry.markPersisted(row.lastSeen)
}

// ContainsVirtualID reports whether value is a virtual resource ID issued by this
// store. It answers the membership question inside the store's own lock instead of
// making every caller copy the whole mapping.
func (s *IDStore) ContainsVirtualID(value string) bool {
	if value == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.virtualToOriginal[value]
	return ok
}

// ContainsOriginalID reports whether value is an upstream ID this store has mapped.
func (s *IDStore) ContainsOriginalID(value string) bool {
	if value == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.originalIDToVirtual[value]) > 0
}

func (s *IDStore) ResolveVirtualID(virtualID string) *ResolvedID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.virtualToOriginal[virtualID]
	if !ok {
		return nil
	}
	// A session mapping is only collectable when it stops being used, and this is
	// the only place that observes use: an active play attempt keeps resolving its
	// SessionId/PlaySessionId while the row would otherwise age out. The write is
	// atomic, so the read lock is enough.
	if entry.kind == sessionMapping {
		entry.times.lastSeen.Store(time.Now().Unix())
	}
	return &ResolvedID{
		OriginalID:     entry.OriginalID,
		ServerID:       s.serverIDLocked(entry.server),
		OtherInstances: s.appendAdditionalLocked(nil, entry),
	}
}

// ResolveByOriginalID finds a ResolvedID by original upstream ID.
// This handles clients that send raw upstream IDs instead of virtual IDs.
// ResolveByOriginalID finds a ResolvedID by original upstream ID. This handles clients
// that send raw upstream IDs instead of virtual IDs. The same upstream ID can be known to
// more than one server; the oldest mapping for it wins, which is the one the store issued
// first.
func (s *IDStore) ResolveByOriginalID(originalID string) *ResolvedID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, virtualID := range s.originalIDToVirtual[originalID] {
		entry, ok := s.virtualToOriginal[virtualID]
		if !ok {
			continue
		}
		return &ResolvedID{
			OriginalID:     entry.OriginalID,
			ServerID:       s.serverIDLocked(entry.server),
			OtherInstances: s.appendAdditionalLocked(nil, entry),
		}
	}
	return nil
}

// AliasVirtualIDs finds previously published IDs connected by a verified
// (original ID, server ID) pair. Bare original-ID collisions are not aliases.
// Existing primary and additional-instance rows make this restart-compatible.
func (s *IDStore) AliasVirtualIDs(virtualID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.aliasVirtualIDsLocked(virtualID)
}

func (s *IDStore) aliasVirtualIDsLocked(virtualID string) []string {
	seen := map[string]bool{virtualID: true}
	queue := []string{virtualID}
	visit := func(originalID string, server serverNumber) {
		for _, candidate := range s.originalIDToVirtual[originalID] {
			if seen[candidate] {
				continue
			}
			other := s.virtualToOriginal[candidate]
			if other == nil {
				continue
			}
			if ownsStoredPairLocked(other, originalID, server) {
				seen[candidate] = true
				queue = append(queue, candidate)
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		entry := s.virtualToOriginal[queue[i]]
		if entry == nil {
			continue
		}
		visit(entry.OriginalID, entry.server)
		for j := range entry.others {
			visit(entry.others[j].OriginalID, entry.others[j].server)
		}
	}
	sort.Strings(queue[1:])
	return queue
}

func containsString(values []string, candidate string) bool {
	for _, value := range values {
		if value == candidate {
			return true
		}
	}
	return false
}

func (s *IDStore) Stats() IDStoreStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return IDStoreStats{MappingCount: len(s.virtualToOriginal), Persistent: s.persistent}
}

// evictExpiredStreamState drops active-stream records that outlived their TTL.
func (s *IDStore) evictExpiredStreamState() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, entry := range s.activeStreamServer {
		if now.Sub(entry.CreatedAt) > activeStreamTTL {
			delete(s.activeStreamServer, k)
		}
	}
}

// rebuildIndexesLocked recomputes both derived indexes from virtualToOriginal.
// Sorting makes duplicate historical alias pairs resolve deterministically.
func (s *IDStore) rebuildIndexesLocked() {
	virtualIDs := make([]string, 0, len(s.virtualToOriginal))
	for virtualID := range s.virtualToOriginal {
		virtualIDs = append(virtualIDs, virtualID)
	}
	sort.Strings(virtualIDs)
	rebuilt := make(map[string]string, len(s.originalToVirtual))
	byOriginal := make(map[string][]string, len(s.originalIDToVirtual))
	for _, virtualID := range virtualIDs {
		entry := s.virtualToOriginal[virtualID]
		primaryKey := compositeKey(entry.OriginalID, s.serverIDLocked(entry.server))
		if _, exists := rebuilt[primaryKey]; !exists {
			rebuilt[primaryKey] = virtualID
		}
		byOriginal[entry.OriginalID] = append(byOriginal[entry.OriginalID], virtualID)
		for _, other := range entry.others {
			key := compositeKey(other.OriginalID, s.serverIDLocked(other.server))
			if _, exists := rebuilt[key]; !exists {
				rebuilt[key] = virtualID
			}
			if !containsString(byOriginal[other.OriginalID], virtualID) {
				byOriginal[other.OriginalID] = append(byOriginal[other.OriginalID], virtualID)
			}
		}
	}
	s.originalToVirtual = rebuilt
	s.originalIDToVirtual = byOriginal
	// Callers rebuild after replacing entries wholesale (load, server removal).
	s.bumpAliasGenerationLocked()
}

func randomHex(byteLen int) string {
	bytes := make([]byte, byteLen)
	if _, err := rand.Read(bytes); err != nil {
		// Every virtual ID, proxy user ID and session token is derived from this. A
		// zero-filled fallback would hand out predictable identifiers, and no caller can
		// do anything meaningful with the failure.
		panic("crypto/rand unavailable: " + err.Error())
	}
	return fmt.Sprintf("%x", bytes)
}

func (s *IDStore) SetActiveStream(virtualItemID string, serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeStreamServer[virtualItemID] = activeStreamEntry{ServerID: serverID, CreatedAt: time.Now()}
}

func (s *IDStore) GetActiveStream(virtualItemID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.activeStreamServer[virtualItemID]
	if !ok {
		return "", false
	}
	if time.Since(entry.CreatedAt) > activeStreamTTL {
		return "", false
	}
	return entry.ServerID, true
}
