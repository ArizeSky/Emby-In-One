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

type idEntry struct {
	OriginalID     string
	ServerID       string
	OtherInstances []AdditionalInstance
	// persisted reports whether id_mappings is known to hold this entry's current
	// primary mapping. A mapping minted through a write batch starts unpersisted:
	// its row only lands at commit, and until then a caller that hands this ID to a
	// client has to write it itself (or carry it in its own batch). Guarded by
	// IDStore.mu like every other field of the entry.
	persisted bool
	// Kind separates the two identity classes. Resource mappings (items,
	// containers, users) are IDs a client keeps and may present after any restart,
	// so they are never reclaimed. Session mappings are the SessionId/PlaySessionId
	// values a play attempt mints: clients mint a new one per attempt and forget
	// them, so without a life cycle they are the rows that grow without bound.
	// Guarded by IDStore.mu. A resource reference always wins over a session one,
	// because the same upstream string must never lose durability once an item ID
	// points at it.
	Kind string
	// lastSeen is the Unix second this entry last resolved, kept for session
	// entries only. ResolveVirtualID takes just the read lock and runs on every
	// request, so this value is atomic instead of lock-guarded.
	lastSeen atomic.Int64
	// lastSeenPersisted is the last_seen value id_mappings currently holds. The
	// collector refreshes a stale row at most once per stale window instead of
	// rewriting it on every resolve. Guarded by IDStore.mu.
	lastSeenPersisted int64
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
}

// activeStreamTTL bounds how long a recorded playback server stays valid.
const activeStreamTTL = 4 * time.Hour

type IDStore struct {
	mu         sync.RWMutex
	db         *sqliteDB
	persistent bool
	logger     *Logger

	virtualToOriginal   map[string]*idEntry
	originalToVirtual   map[string]string
	originalIDToVirtual map[string][]string          // originalID → virtual IDs known for it
	activeStreamServer  map[string]activeStreamEntry // virtualItemID → last-chosen server
	imageSources        map[string]imageSourceEntry  // virtualID|type|tag → real image source
	displaySources      map[string]imageSourceEntry  // virtualID → display winner's real instance
	resourceParents     map[resourceRelationKey]map[string]bool
	// resourceParentsDurable records which of those edges id_resource_parents actually
	// holds. A binding registered through a batch is visible in memory before its
	// commit, so "the map has it" does not mean "a restart keeps it": a caller that
	// answers a client with such a binding has to persist it itself. Guarded by
	// IDStore.mu.
	resourceParentsDurable map[resourceRelationKey]map[string]bool
	// aliasGen changes whenever an existing alias family may have changed: an
	// entry gained or lost a physical copy, a mapping was dropped, or the indexes
	// were rebuilt. Minting a mapping for a pair no entry holds yet cannot join an
	// existing family and leaves it alone. It is bumped under the write lock and
	// read without it; see AliasGeneration.
	aliasGen atomic.Uint64
}

func NewIDStore(dataDir string, logger *Logger, upstreamIDs ...string) (*IDStore, error) {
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
		logger:              logger,
		virtualToOriginal:   map[string]*idEntry{},
		originalToVirtual:   map[string]string{},
		originalIDToVirtual: map[string][]string{},
		activeStreamServer:  map[string]activeStreamEntry{},
		imageSources:        map[string]imageSourceEntry{},
		displaySources:      map[string]imageSourceEntry{},
	}

	dbPath := filepath.Join(dataDir, "mappings.db")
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
	if err := migrateDatabaseToServerID(db, dbPath, upstreamIDs, logger); err != nil {
		if logger != nil {
			logger.Errorf("SQLite database migration failed: %v", err)
		}
		_ = closeSQLite(db)
		return nil, fmt.Errorf("migrate database to server_id: %w", err)
	}
	if err := db.exec(`
        PRAGMA journal_mode = WAL;
        CREATE TABLE IF NOT EXISTS id_mappings (
            virtual_id TEXT PRIMARY KEY,
            original_id TEXT NOT NULL,
            server_id TEXT NOT NULL,
            kind TEXT NOT NULL DEFAULT 'resource',
            last_seen INTEGER NOT NULL DEFAULT 0
        );
        CREATE INDEX IF NOT EXISTS idx_original ON id_mappings(original_id, server_id);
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
	}
	// CREATE TABLE IF NOT EXISTS leaves an existing table alone, so a database
	// written before the mapping life cycle existed still needs the two columns.
	if err := ensureIDMappingLifecycleSchema(db); err != nil {
		_ = closeSQLite(db)
		return nil, err
	}
	store.db = db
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
		count += len(entry.OtherInstances)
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
		entry := &idEntry{
			OriginalID:        originalID,
			ServerID:          serverID,
			OtherInstances:    []AdditionalInstance{},
			Kind:              normaliseIDKind(stmt.columnText(3)),
			lastSeenPersisted: stmt.columnInt64(4),
			persisted:         true,
		}
		entry.lastSeen.Store(entry.lastSeenPersisted)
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
			entry.OtherInstances = appendIfMissing(entry.OtherInstances, AdditionalInstance{OriginalID: originalID, ServerID: serverID})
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
	return fmt.Sprintf("%s:%s", originalID, serverID)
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
	virtualID  string
	originalID string
	serverID   string
	// kind and lastSeen are serialized from the live entry at commit time, so a
	// promotion that happened while the batch was open is written correctly.
	// Additional-instance rows have no life cycle and leave them zero.
	kind     string
	lastSeen int64
}

// idWriteBatch defers the durable half of GetOrCreateVirtualID and
// AssociateAdditionalInstance for the duration of one operation.
//
// Only the row insert moves to commit: the in-memory maps are still updated when
// the ID is minted, so resolution (including the "this triple already has an ID"
// check) behaves exactly as before. Callers own one batch for one operation and
// commit it before the response is sent, so durability stays synchronous — once
// per operation instead of once per row. A batch is owned by the goroutine
// running that operation.
//
// The queued rows are not replayed verbatim: they record which virtual IDs this
// operation touched, and commit serializes each of those identities from the live
// in-memory entry (see commitBatch). That way a row cannot outlive the mapping it
// describes, and a caller that resolves an ID another open batch has not committed
// yet contributes that ID to its own commit. While an entry is unpersisted every
// caller that returns its ID does exactly that, so no response carries an ID whose
// durability depends on another request.
type idWriteBatch struct {
	store *IDStore

	mu      sync.Mutex
	pending []idBatchRow
	// relations are the ownership edges of the same operation. They are written by
	// the same commit: a page registers one edge per episode, and each of them used
	// to cost its own fsync.
	relations []resourceParentRow
	// images holds image-owner hints recorded by this operation. They share the
	// mapping transaction: one page can record a hint per tag, and each one used
	// to cost its own autocommit.
	images []imageSourceRow
	closed bool
}

// beginWriteBatch starts collecting the mapping rows of one operation. The
// caller must commit the batch on every path (begin + defer commit, or an
// explicit commit before the response is written).
func (s *IDStore) beginWriteBatch() *idWriteBatch {
	return &idWriteBatch{store: s}
}

// GetOrCreateVirtualID is the batched form of IDStore.GetOrCreateVirtualID.
func (b *idWriteBatch) GetOrCreateVirtualID(originalID, serverID string) string {
	return b.store.getOrCreateVirtualID(originalID, serverID, idKindResource, b)
}

// AssociateAdditionalInstance is the batched form of the store method.
func (b *idWriteBatch) AssociateAdditionalInstance(virtualID, originalID, serverID string) {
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

// SetImageSource is the batched form: the memory hint is visible immediately and
// the durable row commits with the batch. A closed batch falls back to the
// direct write so a late caller never loses its hint.
func (b *idWriteBatch) SetImageSource(virtualID, imageType, tag, serverID, originalID string) {
	if virtualID == "" || tag == "" || serverID == "" || originalID == "" {
		return
	}
	store := b.store
	store.mu.Lock()
	if store.imageSources == nil {
		store.imageSources = map[string]imageSourceEntry{}
	}
	now := time.Now()
	store.imageSources[imageSourceKey(virtualID, imageType, tag)] = imageSourceEntry{ServerID: serverID, OriginalID: originalID, UpdatedAt: now}
	store.mu.Unlock()
	row := imageSourceRowNow(virtualID, imageType, tag, serverID, originalID, now)
	b.mu.Lock()
	if !b.closed {
		b.images = append(b.images, row)
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	if err := store.persistImageSource(row); err != nil && store.logger != nil {
		store.logger.Warnf("image source hint not persisted: %v", err)
	}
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
	b.relations = append(b.relations, row)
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
	pending := b.pending
	relations := b.relations
	b.pending = nil
	b.relations = nil
	images := b.images
	b.images = nil
	b.closed = true
	b.mu.Unlock()
	if len(pending) == 0 && len(relations) == 0 && len(images) == 0 {
		return nil
	}
	return b.store.commitBatch(pending, relations, images)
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
func (s *IDStore) commitBatch(pending []idBatchRow, relations []resourceParentRow, images []imageSourceRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()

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

	var rows, primaryRows []idBatchRow
	for _, virtualID := range touched {
		entry, ok := s.virtualToOriginal[virtualID]
		if !ok {
			continue
		}
		if !entry.persisted {
			row := idBatchRow{virtualID: virtualID, originalID: entry.OriginalID, serverID: entry.ServerID, kind: entry.Kind, lastSeen: entry.lastSeen.Load()}
			rows = append(rows, row)
			primaryRows = append(primaryRows, row)
		}
		for _, instance := range entry.OtherInstances {
			rows = append(rows, idBatchRow{additional: true, virtualID: virtualID, originalID: instance.OriginalID, serverID: instance.ServerID})
		}
	}
	// Ownership edges are serialized from the live state for the same reason the
	// mappings are: the batch was opened when they were registered, and a
	// RemoveByServerID in between has already forgotten them. Writing the recorded
	// rows would resurrect an edge for a server that is gone.
	liveRelations := make([]resourceParentRow, 0, len(relations))
	for _, relation := range relations {
		key := resourceRelationKey{relation.kind, relation.serverID, relation.resourceID}
		if !s.resourceParents[key][relation.parentID] {
			continue
		}
		if s.relationDurableLocked(key, relation.parentID) {
			continue // another caller persisted it while this batch was open
		}
		liveRelations = append(liveRelations, relation)
	}
	if len(rows) == 0 && len(liveRelations) == 0 && len(images) == 0 {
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
	if err := s.writeBatchRows(rows, liveRelations, images); err != nil {
		// Same contract as the unbatched path: the mapping keeps resolving in this
		// process and the durability loss is reported, never swallowed. The entries
		// stay unpersisted, so the next caller that hands out the ID retries.
		for _, row := range rows {
			s.logPersistFailure(row, err)
		}
		// The edges stay visible but unpersisted. Deleting them here would erase an
		// edge another open batch is still responsible for, and that batch would then
		// skip it as already known — the row would never be written. Keeping them
		// unpersisted means the next caller (or the other batch) writes them, which is
		// the contract the mapping rows already follow.
		if len(liveRelations) > 0 && s.logger != nil {
			s.logger.Warnf("idstore: %d resource ownership edge(s) could not be persisted: %v", len(liveRelations), err)
		}
		return err
	}
	for _, row := range primaryRows {
		entry := s.virtualToOriginal[row.virtualID]
		entry.persisted = true
		entry.lastSeenPersisted = row.lastSeen
	}
	for _, relation := range liveRelations {
		s.markRelationDurableLocked(resourceRelationKey{relation.kind, relation.serverID, relation.resourceID}, relation.parentID)
	}
	return nil
}

// writeBatchRows persists the serialized rows of one batch: one transaction for
// the whole batch, or plain autocommit statements for a single row.
func (s *IDStore) writeBatchRows(rows []idBatchRow, relations []resourceParentRow, images []imageSourceRow) error {
	write := func() error {
		for _, row := range rows {
			if row.additional {
				if err := s.db.execParams(sqliteInsertAdditionalInstance, row.virtualID, row.originalID, row.serverID); err != nil {
					return err
				}
				continue
			}
			if err := s.persistPrimaryRow(row); err != nil {
				return err
			}
		}
		// Ownership edges share the transaction. They are independent of the mappings
		// (one can be new while the other already exists), so they are written
		// unconditionally and INSERT OR IGNORE keeps the overlap idempotent.
		for _, relation := range relations {
			if err := s.db.execParams(sqliteInsertResourceParent,
				relation.kind, relation.serverID, relation.resourceID, relation.parentID); err != nil {
				return err
			}
		}
		for _, image := range images {
			if err := s.db.execParams(sqliteInsertImageSource,
				image.virtualID, image.imageType, image.tag, image.serverID, image.originalID, image.updatedAt); err != nil {
				return err
			}
		}
		return nil
	}
	if len(rows)+len(relations)+len(images) == 1 {
		return s.db.writeStatements(write)
	}
	return s.db.withWriteTx(write)
}

// persistPrimaryRow makes id_mappings describe the row's (virtual, original,
// server) triple. An open batch can outlive a re-home, so the durable row may be
// missing entirely (the removed primary was never inserted) or may still name the
// removed instance; INSERT OR IGNORE alone silently keeps such a stale row. The
// row is updated in place instead of using INSERT OR REPLACE: id_additional_instances
// and user_watch_progress reference virtual_id, and REPLACE deletes the old row,
// which would drop those references. The caller must hold the connection write
// lock.
func (s *IDStore) persistPrimaryRow(row idBatchRow) error {
	kind := row.effectiveKind()
	if err := s.db.execParams(sqliteInsertIDMapping, row.virtualID, row.originalID, row.serverID, kind, row.lastSeen); err != nil {
		return err
	}
	if s.db.changes() > 0 {
		return nil
	}
	originalID, serverID, storedKind, storedLastSeen, found, err := s.primaryMappingValues(row.virtualID)
	if err != nil {
		return err
	}
	switch {
	case !found:
		// The row vanished between the INSERT and this read (a second connection on
		// the same file); writing it again is safe and idempotent.
		return s.db.execParams(sqliteInsertIDMapping, row.virtualID, row.originalID, row.serverID, kind, row.lastSeen)
	case originalID == row.originalID && serverID == row.serverID && storedKind == kind && storedLastSeen >= row.lastSeen:
		return nil
	default:
		// kind is part of the update: a session mapping that was promoted to a
		// resource one has to stop being collectable in the durable row, not only in
		// memory. A fresher last_seen already on disk is never moved backwards.
		lastSeen := row.lastSeen
		if storedLastSeen > lastSeen {
			lastSeen = storedLastSeen
		}
		return s.db.execParams(`UPDATE id_mappings SET original_id = ?, server_id = ?, kind = ?, last_seen = ? WHERE virtual_id = ?`,
			row.originalID, row.serverID, kind, lastSeen, row.virtualID)
	}
}

// primaryMappingValues reads the durable primary row of one virtual ID. The
// caller must hold the connection write lock, so the read sees exactly the row
// this writer just left behind.
func (s *IDStore) primaryMappingValues(virtualID string) (originalID, serverID, kind string, lastSeen int64, found bool, err error) {
	stmt, err := s.db.prepare(`SELECT original_id, server_id, kind, last_seen FROM id_mappings WHERE virtual_id = ?`)
	if err != nil {
		return "", "", "", 0, false, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(virtualID); err != nil {
		return "", "", "", 0, false, err
	}
	hasRow, err := stmt.step()
	if err != nil || !hasRow {
		return "", "", "", 0, false, err
	}
	return stmt.columnText(0), stmt.columnText(1), normaliseIDKind(stmt.columnText(2)), stmt.columnInt64(3), true, nil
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

// getOrCreateVirtualID mints and registers a mapping. A nil batch writes the row
// immediately; otherwise the row is queued for the batch commit and the ID is
// returned right away, so the caller never waits for the fsync of a single row.
//
// Either way the ID is durable before the response that carries it is sent: a
// batch commits before its caller responds, and an entry that is still waiting for
// another request's commit is pushed through this caller's batch (or written
// synchronously when this caller has none).
func (s *IDStore) getOrCreateVirtualID(originalID, serverID, kind string, batch *idWriteBatch) string {
	if originalID == "" {
		return originalID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := compositeKey(originalID, serverID)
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
		return existing
	}
	virtualID := randomHex(16)
	entry := &idEntry{OriginalID: originalID, ServerID: serverID, OtherInstances: []AdditionalInstance{}, Kind: kind}
	if kind == idKindSession {
		entry.lastSeen.Store(time.Now().Unix())
	}
	row := idBatchRow{virtualID: virtualID, originalID: originalID, serverID: serverID, kind: entry.Kind, lastSeen: entry.lastSeen.Load()}
	// Persist first: a mapping that only ever lives in memory turns every client-held
	// virtual ID for this item into a 404 after a restart. Without a batch the row is
	// written before the in-memory maps are touched, so the durable store is updated
	// first and a failure is handled deliberately instead of leaving memory
	// permanently ahead of the database. With a batch the durable write happens at
	// commit — still before the response that carries this ID is sent.
	if s.db == nil {
		entry.persisted = true
	} else if batch != nil && batch.enqueue(row) {
		// commitBatch writes the row from the live entry and marks it persisted.
	} else if err := s.db.writeParams(sqliteInsertIDMapping, virtualID, originalID, serverID, row.kind, row.lastSeen); err != nil {
		s.logPersistFailure(row, err)
	} else {
		entry.persisted = true
		entry.lastSeenPersisted = row.lastSeen
	}
	// The index answered "no mapping" for this pair, so normally no entry holds
	// it and the new entry starts its own family. Should an entry hold it anyway
	// (an index out of step), the new entry joins that family: mark the change.
	joinsFamily := s.pairHeldLocked(originalID, serverID)
	s.virtualToOriginal[virtualID] = entry
	s.originalToVirtual[key] = virtualID
	s.originalIDToVirtual[originalID] = append(s.originalIDToVirtual[originalID], virtualID)
	if joinsFamily {
		s.bumpAliasGenerationLocked()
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
	if !ok || entry.persisted {
		return
	}
	if s.db == nil {
		entry.persisted = true
		return
	}
	row := idBatchRow{virtualID: virtualID, originalID: entry.OriginalID, serverID: entry.ServerID, kind: entry.Kind, lastSeen: entry.lastSeen.Load()}
	if batch != nil && batch.enqueue(row) {
		return
	}
	if err := s.db.writeStatements(func() error { return s.persistPrimaryRow(row) }); err != nil {
		s.logPersistFailure(row, err)
		return
	}
	entry.persisted = true
	entry.lastSeenPersisted = row.lastSeen
}

func (s *IDStore) AssociateAdditionalInstance(virtualID, originalID, serverID string) {
	s.associateAdditionalInstance(virtualID, originalID, serverID, nil)
}

func (s *IDStore) associateAdditionalInstance(virtualID, originalID, serverID string, batch *idWriteBatch) {
	if virtualID == "" || originalID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.virtualToOriginal[virtualID]
	if !ok {
		return
	}
	// An additional row only means something while the primary row exists: load
	// drops additional instances whose virtual ID has no primary mapping. So the
	// entry's own primary row goes out with the same batch (or before this returns).
	s.persistEntryLocked(virtualID, batch)
	if entry.OriginalID == originalID && entry.ServerID == serverID {
		return
	}
	// Persist first, for the same reason as GetOrCreateVirtualID: the durable store is
	// updated before any in-memory map, so a failure cannot leave memory ahead of it.
	// A batch defers the row to its commit.
	if s.db != nil {
		row := idBatchRow{additional: true, virtualID: virtualID, originalID: originalID, serverID: serverID}
		if batch == nil || !batch.enqueue(row) {
			if err := s.db.writeParams(sqliteInsertAdditionalInstance, virtualID, originalID, serverID); err != nil {
				s.logPersistFailure(row, err)
			}
		}
	}
	before := len(entry.OtherInstances)
	entry.OtherInstances = appendIfMissing(entry.OtherInstances, AdditionalInstance{OriginalID: originalID, ServerID: serverID})
	changed := len(entry.OtherInstances) != before
	s.originalToVirtual[compositeKey(originalID, serverID)] = virtualID
	if !containsString(s.originalIDToVirtual[originalID], virtualID) {
		s.originalIDToVirtual[originalID] = append(s.originalIDToVirtual[originalID], virtualID)
		changed = true
	}
	if changed {
		s.bumpAliasGenerationLocked()
	}
}

func appendIfMissing(instances []AdditionalInstance, candidate AdditionalInstance) []AdditionalInstance {
	for _, instance := range instances {
		if instance.OriginalID == candidate.OriginalID && instance.ServerID == candidate.ServerID {
			return instances
		}
	}
	return append(instances, candidate)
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
	if entry.Kind == idKindSession {
		entry.lastSeen.Store(time.Now().Unix())
	}
	return &ResolvedID{
		OriginalID:     entry.OriginalID,
		ServerID:       entry.ServerID,
		OtherInstances: append([]AdditionalInstance(nil), entry.OtherInstances...),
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
			ServerID:       entry.ServerID,
			OtherInstances: append([]AdditionalInstance(nil), entry.OtherInstances...),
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
	for i := 0; i < len(queue); i++ {
		entry := s.virtualToOriginal[queue[i]]
		if entry == nil {
			continue
		}
		pairs := append([]AdditionalInstance{{OriginalID: entry.OriginalID, ServerID: entry.ServerID}}, entry.OtherInstances...)
		for _, pair := range pairs {
			for _, candidate := range s.originalIDToVirtual[pair.OriginalID] {
				if seen[candidate] {
					continue
				}
				other := s.virtualToOriginal[candidate]
				if other == nil {
					continue
				}
				shared := other.OriginalID == pair.OriginalID && other.ServerID == pair.ServerID
				for _, instance := range other.OtherInstances {
					shared = shared || instance == pair
				}
				if shared {
					seen[candidate] = true
					queue = append(queue, candidate)
				}
			}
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

type serverIDRemovalGroup struct {
	virtualID     string
	primaryTarget bool
	remove        bool
	route         AdditionalInstance
}

// RemoveByServerID removes an upstream's instances while retaining each virtual
// identity that still has a surviving copy. Durable mappings and watch-state
// rehoming commit together; in-memory indexes and routing hints change only after
// that transaction succeeds.
//
// Proxy-local media list members are references to these virtual identities, not
// to a server, so this method does not prune them: the caller
// (handleAdminUpstreamDelete) runs App.reconcileLocalMediaListReferences after the
// transaction, which removes only members whose virtual ID lost every copy. A
// temporarily offline server keeps its mappings and therefore keeps its members.
func (s *IDStore) RemoveByServerID(serverID string) error {
	if serverID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	virtualIDs := make([]string, 0, len(s.virtualToOriginal))
	for virtualID := range s.virtualToOriginal {
		virtualIDs = append(virtualIDs, virtualID)
	}
	sort.Strings(virtualIDs)
	nextEntries := make(map[string]*idEntry, len(s.virtualToOriginal))
	removedVirtualIDs := map[string]bool{}
	groups := make([]serverIDRemovalGroup, 0)
	for _, virtualID := range virtualIDs {
		entry := s.virtualToOriginal[virtualID]
		next := &idEntry{
			OriginalID:        entry.OriginalID,
			ServerID:          entry.ServerID,
			OtherInstances:    append([]AdditionalInstance(nil), entry.OtherInstances...),
			Kind:              entry.Kind,
			lastSeenPersisted: entry.lastSeenPersisted,
			persisted:         entry.persisted,
		}
		next.lastSeen.Store(entry.lastSeen.Load())
		if entry.ServerID == serverID {
			survivors := make([]AdditionalInstance, 0, len(entry.OtherInstances))
			for _, other := range entry.OtherInstances {
				if other.ServerID != serverID {
					survivors = append(survivors, other)
				}
			}
			if len(survivors) == 0 {
				removedVirtualIDs[virtualID] = true
				groups = append(groups, serverIDRemovalGroup{virtualID: virtualID, primaryTarget: true, remove: true})
				continue
			}
			sort.Slice(survivors, func(i, j int) bool {
				if survivors[i].ServerID != survivors[j].ServerID {
					return survivors[i].ServerID < survivors[j].ServerID
				}
				return survivors[i].OriginalID < survivors[j].OriginalID
			})
			promoted := survivors[0]
			next.OriginalID, next.ServerID = promoted.OriginalID, promoted.ServerID
			next.OtherInstances = append([]AdditionalInstance(nil), survivors[1:]...)
			// The transaction below writes this row whether or not the batch that
			// minted it ever inserted one, so the promoted identity is durable even
			// when the primary it replaces only lived in memory.
			next.persisted = true
			groups = append(groups, serverIDRemovalGroup{virtualID: virtualID, primaryTarget: true, route: promoted})
		} else {
			kept := make([]AdditionalInstance, 0, len(entry.OtherInstances))
			removedTargetInstance := false
			for _, other := range entry.OtherInstances {
				if other.ServerID == serverID {
					removedTargetInstance = true
					continue
				}
				kept = append(kept, other)
			}
			if removedTargetInstance {
				next.OtherInstances = kept
				groups = append(groups, serverIDRemovalGroup{
					virtualID: virtualID,
					route:     AdditionalInstance{OriginalID: entry.OriginalID, ServerID: entry.ServerID},
				})
			}
		}
		nextEntries[virtualID] = next
	}

	if s.db != nil {
		if err := s.db.withWriteTx(func() error {
			hasWatchTable, err := tableExists(s.db, "user_watch_progress")
			if err != nil {
				return err
			}
			if hasWatchTable {
				for _, group := range groups {
					if group.remove {
						if err := s.db.execParams(`DELETE FROM user_watch_progress WHERE virtual_item_id = ?`, group.virtualID); err != nil {
							return err
						}
						continue
					}
					if err := s.db.execParams(`
						UPDATE user_watch_progress
						SET server_id = ?, original_item_id = ?
						WHERE virtual_item_id = ? AND server_id = ?`,
						group.route.ServerID, group.route.OriginalID, group.virtualID, serverID,
					); err != nil {
						return err
					}
				}
				for _, group := range groups {
					if !group.remove {
						if err := s.db.execParams(`
							UPDATE user_watch_progress SET series_original_id = ?
							WHERE series_virtual_id = ?`, group.route.OriginalID, group.virtualID); err != nil {
							return err
						}
					}
				}
				// Remove any stale/orphan watch rows that did not correspond to a
				// surviving identity group. Local-only rows for surviving virtual IDs
				// remain attached to those IDs.
				if err := s.db.execParams(`DELETE FROM user_watch_progress WHERE server_id = ?`, serverID); err != nil {
					return err
				}
			}
			// Per-item preference rows (HideFromResume) are keyed by virtual ID and
			// carry no server column. A virtual identity that survives the removal
			// keeps its record — that is what makes the decision derivable through
			// the surviving aliases. Only an identity with no surviving copy is
			// gone, and its now-unreachable rows follow the same cleanup.
			hasPreferenceTable, err := tableExists(s.db, "user_item_preferences")
			if err != nil {
				return err
			}
			if hasPreferenceTable {
				for _, group := range groups {
					if !group.remove {
						continue
					}
					if err := s.db.execParams(`DELETE FROM user_item_preferences WHERE virtual_item_id = ?`, group.virtualID); err != nil {
						return err
					}
				}
			}

			for _, group := range groups {
				if !group.primaryTarget {
					continue
				}
				if group.remove {
					if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE virtual_id = ?`, group.virtualID); err != nil {
						return err
					}
					if err := s.db.execParams(`DELETE FROM id_mappings WHERE virtual_id = ?`, group.virtualID); err != nil {
						return err
					}
					continue
				}
				kind, lastSeen := idKindResource, int64(0)
				if next := nextEntries[group.virtualID]; next != nil {
					kind, lastSeen = next.Kind, next.lastSeen.Load()
				}
				if err := s.persistPrimaryRow(idBatchRow{
					virtualID: group.virtualID, originalID: group.route.OriginalID, serverID: group.route.ServerID,
					kind: kind, lastSeen: lastSeen,
				}); err != nil {
					return err
				}
				if err := s.db.execParams(`
					DELETE FROM id_additional_instances
					WHERE virtual_id = ? AND original_id = ? AND server_id = ?`,
					group.virtualID, group.route.OriginalID, group.route.ServerID,
				); err != nil {
					return err
				}
			}
			if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE server_id = ?`, serverID); err != nil {
				return err
			}
			if err := s.db.execParams(`DELETE FROM id_resource_parents WHERE server_id = ?`, serverID); err != nil {
				return err
			}
			if err := s.deleteImageSourcesForServer(serverID); err != nil {
				return err
			}
			return s.db.execParams(`DELETE FROM id_mappings WHERE server_id = ?`, serverID)
		}); err != nil {
			return err
		}
	}

	s.virtualToOriginal = nextEntries
	for key := range s.resourceParents {
		if key.serverID == serverID {
			delete(s.resourceParents, key)
			delete(s.resourceParentsDurable, key)
		}
	}
	s.rebuildIndexesLocked()
	for virtualID, stream := range s.activeStreamServer {
		if stream.ServerID == serverID || removedVirtualIDs[virtualID] {
			delete(s.activeStreamServer, virtualID)
		}
	}
	for key, source := range s.imageSources {
		virtualID, _, _ := strings.Cut(key, "|")
		if source.ServerID == serverID || removedVirtualIDs[virtualID] {
			delete(s.imageSources, key)
		}
	}
	for virtualID, source := range s.displaySources {
		if source.ServerID == serverID || removedVirtualIDs[virtualID] {
			delete(s.displaySources, virtualID)
		}
	}
	return nil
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
		primaryKey := compositeKey(entry.OriginalID, entry.ServerID)
		if _, exists := rebuilt[primaryKey]; !exists {
			rebuilt[primaryKey] = virtualID
		}
		byOriginal[entry.OriginalID] = append(byOriginal[entry.OriginalID], virtualID)
		for _, other := range entry.OtherInstances {
			key := compositeKey(other.OriginalID, other.ServerID)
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

// imageSourceKey identifies one (item, image type, tag) image-source record.
func imageSourceKey(virtualID, imageType, tag string) string {
	return virtualID + "|" + imageType + "|" + tag
}

// SetImageSource records which upstream instance actually owns the image bytes a
// virtual item advertises. The merged DTO can borrow a sibling's poster tag while
// keeping its own virtual id (plan §6.4.1), so the image handler needs this to
// fetch from the server that really has the image instead of the primary that 404s.
func (s *IDStore) SetImageSource(virtualID, imageType, tag, serverID, originalID string) {
	if virtualID == "" || tag == "" || serverID == "" || originalID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.imageSources == nil {
		s.imageSources = map[string]imageSourceEntry{}
	}
	now := time.Now()
	s.imageSources[imageSourceKey(virtualID, imageType, tag)] = imageSourceEntry{ServerID: serverID, OriginalID: originalID, UpdatedAt: now}
	if err := s.persistImageSource(imageSourceRowNow(virtualID, imageType, tag, serverID, originalID, now)); err != nil && s.logger != nil {
		s.logger.Warnf("image source hint not persisted: %v", err)
	}
}

// ResolveImageSource returns the recorded real source for a virtual item's image.
func (s *IDStore) ResolveImageSource(virtualID, imageType, tag string) (AdditionalInstance, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.imageSources[imageSourceKey(virtualID, imageType, tag)]
	if !ok {
		return AdditionalInstance{}, false
	}
	return AdditionalInstance{OriginalID: entry.OriginalID, ServerID: entry.ServerID}, true
}

// SetDisplaySource records which real upstream instance supplied the display
// metadata (and therefore the non-Primary image tags) for a virtual item. The
// merged DTO can be served from a server other than the IDStore primary instance,
// so the image handler must route Backdrop/Logo/Thumb to this winner instead of
// the primary, which does not own those tags (plan §6.4.2). The source is only a
// server-side fetch hint; it is never a permission grant.
func (s *IDStore) SetDisplaySource(virtualID, serverID, originalID string) {
	if virtualID == "" || serverID == "" || originalID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.displaySources == nil {
		s.displaySources = map[string]imageSourceEntry{}
	}
	s.displaySources[virtualID] = imageSourceEntry{ServerID: serverID, OriginalID: originalID}
}

// ResolveDisplaySource returns the recorded display-winning instance for a
// virtual item, if one has been recorded by a merge.
func (s *IDStore) ResolveDisplaySource(virtualID string) (AdditionalInstance, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.displaySources[virtualID]
	if !ok {
		return AdditionalInstance{}, false
	}
	return AdditionalInstance{OriginalID: entry.OriginalID, ServerID: entry.ServerID}, true
}
