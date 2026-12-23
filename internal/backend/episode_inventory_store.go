// episode_inventory_store.go owns the shared, physical episode inventory: one
// row per (server, physical series, content-view hash) head — including the home
// library attribution its own scan proved — plus the episode entries of its
// active generation. The inventory describes what an upstream returned — never a
// viewer — so it is stored once per physical series and every local user's
// unplayed count is computed against their own watch rows (design 6.1).
package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Inventory freshness, capacity and staging limits. The freshness window is
// absolute: a hit does not extend it, so a render can never keep a stale
// inventory alive forever.
const (
	episodeInventoryFreshWindow  = 60 * time.Minute
	episodeInventoryRetention    = 30 * 24 * time.Hour
	episodeInventoryMaxBytes     = 64 << 20
	episodeInventoryMaxSeries    = 2000
	episodeInventoryRowOverhead  = 48
	episodeInventoryHeadOverhead = 96
	episodeInventoryMaxEpisodes  = 50000
	episodeInventoryStageBytes   = 8 << 20
	// A head stores the bounded library attribution its own scan proved: at most
	// this many library-root IDs of at most this length, so a pathological
	// ancestor chain cannot grow the attribution row.
	episodeInventoryMaxLibraries    = 16
	episodeInventoryMaxLibraryIDLen = 128
)

var (
	errEpisodeInventoryUnavailable   = errors.New("episode inventory: store unavailable")
	errEpisodeInventoryCapExceeded   = errors.New("episode inventory: storage cap reached")
	errEpisodeInventoryEpochChanged  = errors.New("episode inventory: refresh epoch changed")
	errEpisodeInventoryInvalid       = errors.New("episode inventory: invalid entries")
	errEpisodeInventorySourceOffline = errors.New("episode inventory: source offline")
)

// episodeInventoryKey names one physical series inventory. The content-view hash
// keeps inventories collected under different upstream authentication subjects
// apart: a completeness proof from one view never stands for another (design 6.1).
type episodeInventoryKey struct {
	ServerID         string
	SeriesOriginalID string
	ViewHash         string
}

func (k episodeInventoryKey) valid() bool {
	return k.ServerID != "" && k.SeriesOriginalID != "" && k.ViewHash != ""
}

func (k episodeInventoryKey) String() string {
	return k.ServerID + "|" + k.SeriesOriginalID + "|" + k.ViewHash
}

// episodeInventoryEntry is one physical episode of the active generation. Metadata
// holds identity/visibility fields only (Type, ProviderIds, SeriesId, SeasonId,
// season/episode coordinates, OfficialRating); it never holds UserData, tokens,
// media URLs or viewer preferences.
type episodeInventoryEntry struct {
	EpisodeOriginalID string
	SeasonOriginalID  string
	SeasonNumber      int
	EpisodeNumber     int
	VirtualItemID     string
	Metadata          map[string]any
}

// episodeInventoryHead is the per-source state row: which generation is active,
// whether it is a complete inventory, when it was completed and when a failed
// refresh may be retried.
type episodeInventoryHead struct {
	Key              episodeInventoryKey
	ActiveGeneration int64
	Complete         bool
	CompletedAt      int64
	ExpiresAt        int64
	LastAttemptAt    int64
	RetryAfter       int64
	LastFailure      string
	RefreshEpoch     int64
	StoredBytes      int64
	LastAccessAt     int64
	// LibraryIDs are the home-library roots the generation's own scan proved the
	// physical series belongs to. LibraryVerified separates an empty attribution
	// from an unproven one: only a verified generation may conclude that the
	// series belongs to no hidden library (design 6.1).
	LibraryIDs      []string
	LibraryVerified bool
}

// freshAt reports whether the generation may be used as a currently exact
// inventory: complete, present, and completed inside the absolute fresh window.
func (h episodeInventoryHead) freshAt(now time.Time) bool {
	if !h.Complete || h.ActiveGeneration <= 0 || h.CompletedAt <= 0 {
		return false
	}
	completed := time.UnixMilli(h.CompletedAt)
	if now.Before(completed) {
		return false
	}
	return now.Sub(completed) <= episodeInventoryFreshWindow
}

// snapshot is one consistent read of a head and its active generation.
type episodeInventorySnapshot struct {
	Head    episodeInventoryHead
	Entries []episodeInventoryEntry
}

// episodeInventoryStore is the process-wide owner of the two shared tables. It
// never opens or closes the database: it uses the IDStore-owned handle.
type episodeInventoryStore struct {
	timing *retryTiming
	db     *sqliteDB
	logger *Logger
	// publishMu serializes publish/evict so two refreshes cannot each pass the
	// capacity check and then both insert.
	publishMu sync.Mutex
	// stateMu guards the in-memory accounting and eviction order. When both
	// locks are needed, take the connection lock before stateMu.
	stateMu     sync.Mutex
	totalBytes  int64
	seriesCount int
	// maxBytes/maxSeries are the configured caps. Tests lower them instead of
	// staging megabytes; production keeps the design's 64 MiB / 2000 series.
	stageBytes int64
	maxBytes   int64
	maxSeries  int
	access     map[episodeInventoryKey]time.Time
	active     map[episodeInventoryKey]int
	now        func() time.Time
}

// newEpisodeInventoryStore creates the two tables idempotently, audits the stored
// byte total and returns the store. It never drops a column or a row.
func newEpisodeInventoryStore(db *sqliteDB, logger *Logger) (*episodeInventoryStore, error) {
	if db == nil {
		return nil, errEpisodeInventoryUnavailable
	}
	store := &episodeInventoryStore{
		db:         db,
		logger:     logger,
		access:     map[episodeInventoryKey]time.Time{},
		active:     map[episodeInventoryKey]int{},
		now:        time.Now,
		stageBytes: episodeInventoryStageBytes, maxBytes: episodeInventoryMaxBytes,
		maxSeries: episodeInventoryMaxSeries,
	}
	if err := store.ensureSchema(); err != nil {
		return nil, err
	}
	if err := store.audit(); err != nil {
		return nil, err
	}
	return store, nil
}

// ensureSchema creates both tables, adds the additive columns an older database
// lacks, and verifies every column. A table that exists with any other missing
// column is an error, never silently repaired by dropping the data it holds.
func (s *episodeInventoryStore) ensureSchema() error {
	if err := s.db.exec(`
		CREATE TABLE IF NOT EXISTS episode_inventory_heads (
			server_id TEXT NOT NULL,
			series_original_id TEXT NOT NULL,
			source_view_hash TEXT NOT NULL,
			active_generation INTEGER NOT NULL DEFAULT 0,
			complete INTEGER NOT NULL DEFAULT 0,
			completed_at INTEGER NOT NULL DEFAULT 0,
			expires_at INTEGER NOT NULL DEFAULT 0,
			last_attempt_at INTEGER NOT NULL DEFAULT 0,
			retry_after INTEGER NOT NULL DEFAULT 0,
			last_failure TEXT NOT NULL DEFAULT '',
			refresh_epoch INTEGER NOT NULL DEFAULT 0,
			stored_bytes INTEGER NOT NULL DEFAULT 0,
			last_access_at INTEGER NOT NULL DEFAULT 0,
			library_ids TEXT NOT NULL DEFAULT '',
			library_verified INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (server_id, series_original_id, source_view_hash)
		);
		CREATE TABLE IF NOT EXISTS episode_inventory_entries (
			server_id TEXT NOT NULL,
			series_original_id TEXT NOT NULL,
			source_view_hash TEXT NOT NULL,
			generation INTEGER NOT NULL,
			episode_original_id TEXT NOT NULL,
			season_original_id TEXT NOT NULL DEFAULT '',
			season_number INTEGER,
			episode_number INTEGER,
			virtual_item_id TEXT NOT NULL,
			metadata_json TEXT NOT NULL,
			PRIMARY KEY (
				server_id, series_original_id, source_view_hash,
				generation, episode_original_id
			)
		);
	`); err != nil {
		return fmt.Errorf("episode inventory schema: %w", err)
	}
	// A database created before library attribution existed has to gain the two
	// columns in place: CREATE TABLE IF NOT EXISTS leaves an existing table alone.
	// The defaults are the honest values for a pre-existing row — its attribution
	// was never proven, so it is unverified rather than "not hidden".
	for _, column := range []struct{ name, ddl string }{
		{"library_ids", "ALTER TABLE episode_inventory_heads ADD COLUMN library_ids TEXT NOT NULL DEFAULT ''"},
		{"library_verified", "ALTER TABLE episode_inventory_heads ADD COLUMN library_verified INTEGER NOT NULL DEFAULT 0"},
	} {
		has, err := tableHasColumn(s.db, "episode_inventory_heads", column.name)
		if err != nil {
			return fmt.Errorf("episode inventory schema: probe episode_inventory_heads.%s: %w", column.name, err)
		}
		if has {
			continue
		}
		if err := s.db.exec(column.ddl); err != nil {
			return fmt.Errorf("episode inventory schema: add episode_inventory_heads.%s: %w", column.name, err)
		}
	}
	required := []struct {
		table   string
		columns []string
	}{
		{"episode_inventory_heads", []string{
			"server_id", "series_original_id", "source_view_hash",
			"active_generation", "complete", "completed_at", "expires_at",
			"last_attempt_at", "retry_after", "last_failure", "refresh_epoch",
			"stored_bytes", "last_access_at", "library_ids", "library_verified",
		}},
		{"episode_inventory_entries", []string{
			"server_id", "series_original_id", "source_view_hash", "generation",
			"episode_original_id", "season_original_id", "season_number",
			"episode_number", "virtual_item_id", "metadata_json",
		}},
	}
	for _, table := range required {
		for _, column := range table.columns {
			has, err := tableHasColumn(s.db, table.table, column)
			if err != nil {
				return fmt.Errorf("episode inventory schema: probe %s.%s: %w", table.table, column, err)
			}
			if !has {
				return fmt.Errorf("episode inventory schema: %s has no column %s", table.table, column)
			}
		}
	}
	return nil
}

// audit recomputes the stored byte total and each head's stored_bytes from the
// entries actually present, and seeds the eviction order from last_access_at. It
// runs at startup so a crash or a hand-edited database cannot leave the process
// believing it has more (or less) room than it does.
func (s *episodeInventoryStore) audit() error {
	var total int64
	series := map[[2]string]struct{}{}
	access := map[episodeInventoryKey]time.Time{}
	err := s.db.withWriteTx(func() error {
		stmt, err := s.db.prepare(`
			SELECT server_id, series_original_id, source_view_hash,
			       SUM(LENGTH(CAST(metadata_json AS BLOB)) + LENGTH(CAST(episode_original_id AS BLOB))
			           + LENGTH(CAST(season_original_id AS BLOB)) + LENGTH(CAST(virtual_item_id AS BLOB))),
			       COUNT(*)
			FROM episode_inventory_entries
			GROUP BY server_id, series_original_id, source_view_hash
		`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		sizes := map[episodeInventoryKey]int64{}
		for {
			hasRow, err := stmt.step()
			if err != nil {
				return err
			}
			if !hasRow {
				break
			}
			key := episodeInventoryKey{stmt.columnText(0), stmt.columnText(1), stmt.columnText(2)}
			sizes[key] = stmt.columnInt64(3) + stmt.columnInt64(4)*episodeInventoryRowOverhead
		}

		heads, err := s.loadCapacityHeads()
		if err != nil {
			return err
		}
		repair, err := s.db.prepare(`UPDATE episode_inventory_heads SET stored_bytes = ?
			WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?`)
		if err != nil {
			return err
		}
		defer repair.finalize()
		for _, head := range heads {
			key := head.key
			bytes := sizes[key]
			total += bytes
			if head.hasGeneration {
				series[physicalInventorySeries(key)] = struct{}{}
			}
			access[key] = time.UnixMilli(head.lastAccessAt)
			if bytes != head.storedBytes {
				if err := repair.exec(bytes, key.ServerID, key.SeriesOriginalID, key.ViewHash); err != nil {
					return fmt.Errorf("repair stored_bytes: %w", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("episode inventory audit: %w", err)
	}
	s.stateMu.Lock()
	s.totalBytes = total
	s.seriesCount = len(series)
	for key, at := range access {
		s.access[key] = at
	}
	s.stateMu.Unlock()
	if s.logger != nil && len(access) > 0 {
		s.logger.Infof("episode inventory: %d source(s), %d series, %d stored bytes", len(access), len(series), total)
	}
	return nil
}

type inventoryCapacityHead struct {
	key           episodeInventoryKey
	hasGeneration bool
	storedBytes   int64
	lastAccessAt  int64
}

func physicalInventorySeries(key episodeInventoryKey) [2]string {
	return [2]string{key.ServerID, key.SeriesOriginalID}
}

// loadCapacityHeads reads the accounting fields under the caller's connection lock.
func (s *episodeInventoryStore) loadCapacityHeads() ([]inventoryCapacityHead, error) {
	stmt, err := s.db.prepare(`
		SELECT server_id, series_original_id, source_view_hash,
		       active_generation, stored_bytes, last_access_at
		FROM episode_inventory_heads
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	var heads []inventoryCapacityHead
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			return heads, nil
		}
		heads = append(heads, inventoryCapacityHead{
			key:           episodeInventoryKey{stmt.columnText(0), stmt.columnText(1), stmt.columnText(2)},
			hasGeneration: stmt.columnInt64(3) > 0,
			storedBytes:   stmt.columnInt64(4),
			lastAccessAt:  stmt.columnInt64(5),
		})
	}
}

type episodeInventoryHeadRow struct {
	episodeInventoryHead
	libraryIDsJSON string
}

func (r episodeInventoryHeadRow) decodedHead() episodeInventoryHead {
	head := r.episodeInventoryHead
	head.LibraryIDs, head.LibraryVerified = decodeInventoryLibraryAttribution(r.libraryIDsJSON, head.LibraryVerified)
	return head
}

// normalizeInventoryLibraryIDs keeps one generation's bounded, deduplicated
// library attribution. It never invents an ID and never grows the head row beyond
// the caps; an unverified attribution is dropped by the caller instead.
func normalizeInventoryLibraryIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	kept := make([]string, 0, len(ids))
	seen := map[string]struct{}{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || len(id) > episodeInventoryMaxLibraryIDLen {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		kept = append(kept, id)
		if len(kept) >= episodeInventoryMaxLibraries {
			break
		}
	}
	if len(kept) == 0 {
		return nil
	}
	sort.Strings(kept)
	return kept
}

// encodeInventoryLibraryIDs stores the attribution of one generation as JSON. The
// column is empty when nothing was proven, which is distinct from a verified empty
// list (there is no such thing: verified requires at least one library root).
func encodeInventoryLibraryIDs(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return ""
	}
	return string(raw)
}

// decodeInventoryLibraryAttribution reads one head row's attribution. A corrupt
// or empty ID list is unverified: the count side must answer unknown, never
// "not in a hidden library" (design 6.1).
func decodeInventoryLibraryAttribution(raw string, verified bool) ([]string, bool) {
	if !verified {
		return nil, false
	}
	ids := decodeInventoryLibraryIDs(raw)
	if len(ids) == 0 {
		return nil, false
	}
	return ids, true
}

// decodeInventoryLibraryIDs parses the stored JSON list. A value this writer never
// produced is treated as absent, not as a reason to fail the head read.
func decodeInventoryLibraryIDs(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil
	}
	return normalizeInventoryLibraryIDs(ids)
}

// loadHead reads one head row. The caller holds the connection lock.
func (s *episodeInventoryStore) loadHead(key episodeInventoryKey) (episodeInventoryHeadRow, bool, error) {
	stmt, err := s.db.prepare(`
		SELECT active_generation, complete, completed_at, expires_at, last_attempt_at, retry_after,
		       last_failure, refresh_epoch, stored_bytes, last_access_at,
		       library_ids, library_verified
		FROM episode_inventory_heads
		WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?
	`)
	if err != nil {
		return episodeInventoryHeadRow{}, false, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(key.ServerID, key.SeriesOriginalID, key.ViewHash); err != nil {
		return episodeInventoryHeadRow{}, false, err
	}
	hasRow, err := stmt.step()
	if err != nil || !hasRow {
		return episodeInventoryHeadRow{}, false, err
	}
	return episodeInventoryHeadRow{
		episodeInventoryHead: episodeInventoryHead{
			Key:              key,
			ActiveGeneration: stmt.columnInt64(0),
			Complete:         stmt.columnInt(1) != 0,
			CompletedAt:      stmt.columnInt64(2),
			ExpiresAt:        stmt.columnInt64(3),
			LastAttemptAt:    stmt.columnInt64(4),
			RetryAfter:       stmt.columnInt64(5),
			LastFailure:      stmt.columnText(6),
			RefreshEpoch:     stmt.columnInt64(7),
			StoredBytes:      stmt.columnInt64(8),
			LastAccessAt:     stmt.columnInt64(9),
			LibraryVerified:  stmt.columnInt(11) != 0,
		},
		libraryIDsJSON: stmt.columnText(10),
	}, true, nil
}

// head reports the stored state of one source without reading its entries.
func (s *episodeInventoryStore) head(key episodeInventoryKey) (episodeInventoryHead, bool, error) {
	if s == nil || s.db == nil {
		return episodeInventoryHead{}, false, errEpisodeInventoryUnavailable
	}
	var head episodeInventoryHeadRow
	var found bool
	err := s.db.withReadLock(func() error {
		var err error
		head, found, err = s.loadHead(key)
		return err
	})
	return head.decodedHead(), found, err
}

// snapshot copies the head and its active generation under the same read lock.
// The owned strings can be decoded after releasing the shared connection.
func (s *episodeInventoryStore) snapshot(key episodeInventoryKey) (episodeInventorySnapshot, bool, error) {
	if s == nil || s.db == nil {
		return episodeInventorySnapshot{}, false, errEpisodeInventoryUnavailable
	}
	if !key.valid() {
		return episodeInventorySnapshot{}, false, errEpisodeInventoryInvalid
	}
	s.beginUse(key)
	defer s.endUse(key)
	var head episodeInventoryHeadRow
	var found bool
	var entries []episodeInventoryEntry
	var metadata []string
	err := s.db.withReadLock(func() error {
		var err error
		head, found, err = s.loadHead(key)
		if err != nil || !found || head.ActiveGeneration <= 0 {
			return err
		}
		entries, metadata, err = s.loadEntries(key, head.ActiveGeneration)
		return err
	})
	if err != nil || !found {
		return episodeInventorySnapshot{}, false, err
	}
	for i, raw := range metadata {
		if raw == "" {
			continue
		}
		if err := json.Unmarshal([]byte(raw), &entries[i].Metadata); err != nil {
			return episodeInventorySnapshot{}, false, fmt.Errorf("episode inventory: decode metadata: %w", err)
		}
	}
	return episodeInventorySnapshot{Head: head.decodedHead(), Entries: entries}, true, nil
}

// loadEntries reads one generation without decoding metadata under the read lock.
func (s *episodeInventoryStore) loadEntries(key episodeInventoryKey, generation int64) ([]episodeInventoryEntry, []string, error) {
	stmt, err := s.db.prepare(`
		SELECT episode_original_id, season_original_id, season_number,
		       episode_number, virtual_item_id, metadata_json
		FROM episode_inventory_entries
		WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?
		  AND generation = ?
		ORDER BY season_number, episode_number, episode_original_id
	`)
	if err != nil {
		return nil, nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(key.ServerID, key.SeriesOriginalID, key.ViewHash, generation); err != nil {
		return nil, nil, err
	}
	var entries []episodeInventoryEntry
	var metadata []string
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, nil, err
		}
		if !hasRow {
			return entries, metadata, nil
		}
		entries = append(entries, episodeInventoryEntry{
			EpisodeOriginalID: stmt.columnText(0),
			SeasonOriginalID:  stmt.columnText(1),
			SeasonNumber:      stmt.columnInt(2),
			EpisodeNumber:     stmt.columnInt(3),
			VirtualItemID:     stmt.columnText(4),
		})
		metadata = append(metadata, stmt.columnText(5))
	}
}

// beginUse protects a key from eviction while one read or publish uses it.
func (s *episodeInventoryStore) beginUse(key episodeInventoryKey) {
	s.stateMu.Lock()
	s.active[key]++
	s.stateMu.Unlock()
}

func (s *episodeInventoryStore) endUse(key episodeInventoryKey) {
	s.stateMu.Lock()
	if s.active[key] > 0 {
		s.active[key]--
	}
	if s.active[key] == 0 {
		delete(s.active, key)
	}
	if _, found := s.access[key]; found {
		s.touchLocked(key)
	}
	s.stateMu.Unlock()
}

// touchLocked records that a source was just accessed. Eviction order is the
// in-memory access time; last_access_at is persisted only when a row is written
// anyway, so a list render never pays a write for a cache hit.
func (s *episodeInventoryStore) touchLocked(key episodeInventoryKey) {
	if s.access == nil {
		s.access = map[episodeInventoryKey]time.Time{}
	}
	s.access[key] = s.clock()
}

func (s *episodeInventoryStore) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

// episodeInventoryPublish is one complete generation to publish. RefreshEpoch is
// the epoch the caller observed when it started: if an explicit invalidation moved
// it in the meantime, the (now stale) generation is refused.
type episodeInventoryPublish struct {
	Key          episodeInventoryKey
	RefreshEpoch int64
	Entries      []episodeInventoryEntry
	// LibraryIDs/LibraryVerified are the library attribution this scan proved.
	// They are stored with the generation head, so a reader can tell "not in a
	// hidden library" from "not proven" without another upstream read.
	LibraryIDs      []string
	LibraryVerified bool
	Now             time.Time
}

// encodeInventoryEntries validates and encodes the entries of one generation. Only
// an Episode whose parent is this physical series is acceptable: an upstream that
// returned another series, a conflicting duplicate or a non-episode DTO cannot be
// published as a complete inventory (design 6.4).
func encodeInventoryEntries(key episodeInventoryKey, entries []episodeInventoryEntry, stageBytes int64) ([]string, int64, error) {
	encoded := make([]string, len(entries))
	seen := map[string]struct{}{}
	var bytes int64
	for i, entry := range entries {
		if entry.EpisodeOriginalID == "" {
			return nil, 0, fmt.Errorf("%w: entry without an episode id", errEpisodeInventoryInvalid)
		}
		if _, duplicate := seen[entry.EpisodeOriginalID]; duplicate {
			return nil, 0, fmt.Errorf("%w: duplicate episode %s", errEpisodeInventoryInvalid, entry.EpisodeOriginalID)
		}
		seen[entry.EpisodeOriginalID] = struct{}{}
		if text, _ := entry.Metadata["Type"].(string); text != "Episode" {
			return nil, 0, fmt.Errorf("%w: %s is not an episode", errEpisodeInventoryInvalid, entry.EpisodeOriginalID)
		}
		if series, _ := entry.Metadata["SeriesId"].(string); series != key.SeriesOriginalID {
			return nil, 0, fmt.Errorf("%w: %s belongs to another series", errEpisodeInventoryInvalid, entry.EpisodeOriginalID)
		}
		raw, err := json.Marshal(entry.Metadata)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: encode metadata: %v", errEpisodeInventoryInvalid, err)
		}
		encoded[i] = string(raw)
		bytes += int64(len(raw)+len(entry.EpisodeOriginalID)+len(entry.SeasonOriginalID)+len(entry.VirtualItemID)) +
			episodeInventoryRowOverhead
		if bytes > stageBytes {
			return nil, 0, fmt.Errorf("%w: %d staged bytes", errEpisodeInventoryCapExceeded, bytes)
		}
	}
	return encoded, bytes, nil
}

// publish installs one complete generation. The insert, the conditional head
// switch and the deletion of the superseded generation are one transaction: a
// failure leaves the previous generation active and readable.
func (s *episodeInventoryStore) publish(pub episodeInventoryPublish) (episodeInventoryHead, error) {
	if s == nil || s.db == nil {
		return episodeInventoryHead{}, errEpisodeInventoryUnavailable
	}
	if !pub.Key.valid() {
		return episodeInventoryHead{}, errEpisodeInventoryInvalid
	}
	if len(pub.Entries) > episodeInventoryMaxEpisodes {
		return episodeInventoryHead{}, fmt.Errorf("%w: %d episodes", errEpisodeInventoryCapExceeded, len(pub.Entries))
	}
	stageBytes := s.stageBytes
	if stageBytes <= 0 {
		stageBytes = episodeInventoryStageBytes
	}
	encoded, bytes, err := encodeInventoryEntries(pub.Key, pub.Entries, stageBytes)
	if err != nil {
		return episodeInventoryHead{}, err
	}
	// Attribution belongs to the generation its own scan proved. An unverified
	// scan records no IDs at all, so a reader can never mistake "unknown" for
	// "belongs to no hidden library" (design 6.1).
	libraryIDs := normalizeInventoryLibraryIDs(pub.LibraryIDs)
	libraryVerified := pub.LibraryVerified && len(libraryIDs) > 0
	completedAt := pub.Now
	if completedAt.IsZero() {
		completedAt = s.clock()
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	if err := s.reserve(pub.Key, bytes); err != nil {
		return episodeInventoryHead{}, err
	}
	head := episodeInventoryHead{
		Key:             pub.Key,
		Complete:        true,
		CompletedAt:     completedAt.UnixMilli(),
		ExpiresAt:       completedAt.Add(episodeInventoryFreshWindow).UnixMilli(),
		LastAttemptAt:   completedAt.UnixMilli(),
		LastAccessAt:    completedAt.UnixMilli(),
		StoredBytes:     bytes,
		LibraryIDs:      libraryIDs,
		LibraryVerified: libraryVerified,
	}
	err = s.db.withWriteTx(func() error {
		current, found, err := s.loadHead(pub.Key)
		if err != nil {
			return err
		}
		observed := int64(0)
		generation := int64(1)
		if found {
			observed = current.RefreshEpoch
			generation = current.ActiveGeneration + 1
		}
		if observed != pub.RefreshEpoch {
			return errEpisodeInventoryEpochChanged
		}
		if len(pub.Entries) > 0 {
			stmt, err := s.db.prepare(`
				INSERT OR REPLACE INTO episode_inventory_entries (
					server_id, series_original_id, source_view_hash, generation,
					episode_original_id, season_original_id, season_number,
					episode_number, virtual_item_id, metadata_json
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return err
			}
			defer stmt.finalize()
			for i, entry := range pub.Entries {
				if err := stmt.exec(pub.Key.ServerID, pub.Key.SeriesOriginalID, pub.Key.ViewHash, generation,
					entry.EpisodeOriginalID, entry.SeasonOriginalID, entry.SeasonNumber,
					entry.EpisodeNumber, entry.VirtualItemID, encoded[i]); err != nil {
					return err
				}
			}
		}
		if err := s.writeHeadComplete(pub.Key, generation, observed, bytes, completedAt, libraryIDs, libraryVerified); err != nil {
			return err
		}
		head.ActiveGeneration = generation
		head.RefreshEpoch = observed
		return s.db.execParams(`
			DELETE FROM episode_inventory_entries
			WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?
			  AND generation != ?
		`, pub.Key.ServerID, pub.Key.SeriesOriginalID, pub.Key.ViewHash, generation)
	})
	if err != nil {
		return episodeInventoryHead{}, err
	}
	s.stateMu.Lock()
	s.touchLocked(pub.Key)
	s.stateMu.Unlock()
	s.refreshTotals()
	return head, nil
}

// writeHeadComplete switches the head to a freshly published generation inside the
// caller's transaction.
func (s *episodeInventoryStore) writeHeadComplete(key episodeInventoryKey, generation, epoch, bytes int64, completedAt time.Time, libraryIDs []string, libraryVerified bool) error {
	completedMs := completedAt.UnixMilli()
	expiresMs := completedAt.Add(episodeInventoryFreshWindow).UnixMilli()
	verified := 0
	if libraryVerified {
		verified = 1
	}
	return s.db.execParams(`
		INSERT INTO episode_inventory_heads (
			server_id, series_original_id, source_view_hash, active_generation,
			complete, completed_at, expires_at, last_attempt_at, retry_after,
			last_failure, refresh_epoch, stored_bytes, last_access_at,
			library_ids, library_verified
		) VALUES (?, ?, ?, ?, 1, ?, ?, ?, 0, '', ?, ?, ?, ?, ?)
		ON CONFLICT(server_id, series_original_id, source_view_hash) DO UPDATE SET
			active_generation = excluded.active_generation,
			complete = 1,
			completed_at = excluded.completed_at,
			expires_at = excluded.expires_at,
			last_attempt_at = excluded.last_attempt_at,
			retry_after = 0,
			last_failure = '',
			refresh_epoch = excluded.refresh_epoch,
			stored_bytes = excluded.stored_bytes,
			last_access_at = excluded.last_access_at,
			library_ids = excluded.library_ids,
			library_verified = excluded.library_verified
	`,
		key.ServerID, key.SeriesOriginalID, key.ViewHash, generation,
		completedMs, expiresMs, completedMs, epoch, bytes, completedMs,
		encodeInventoryLibraryIDs(libraryIDs), verified)
}

// reserve makes room for one generation of need bytes, evicting the
// least-recently-accessed sources that no active read holds. When nothing can be
// released the new inventory is refused: the cap is never exceeded and the caller
// keeps answering unknown (design 6.3).
func (s *episodeInventoryStore) reserve(key episodeInventoryKey, need int64) error {
	if s.maxBytes <= 0 {
		s.maxBytes = episodeInventoryMaxBytes
	}
	if s.maxSeries <= 0 {
		s.maxSeries = episodeInventoryMaxSeries
	}
	existing := int64(0)
	countsAsNewSeries := true
	if head, found, err := s.head(key); err != nil {
		return err
	} else if found {
		existing = head.StoredBytes
		countsAsNewSeries = head.ActiveGeneration <= 0
	}
	total, series := s.refreshTotals()
	if countsAsNewSeries {
		series++
	}
	if total-existing+need <= s.maxBytes && series <= s.maxSeries {
		return nil
	}

	var victims []episodeInventoryKey
	err := s.db.withWriteTx(func() error {
		heads, err := s.loadCapacityHeads()
		if err != nil {
			return err
		}
		victims, err = s.selectEvictions(heads, key, need)
		if err != nil || len(victims) == 0 {
			return err
		}
		return s.evict(victims)
	})
	if err != nil {
		return err
	}
	if len(victims) > 0 {
		s.stateMu.Lock()
		for _, key := range victims {
			delete(s.access, key)
		}
		s.stateMu.Unlock()
		s.refreshTotals()
	}
	return nil
}

// selectEvictions computes both caps against the same set of heads. Different
// content views share one physical-series slot, including the incoming view.
func (s *episodeInventoryStore) selectEvictions(heads []inventoryCapacityHead, incoming episodeInventoryKey, need int64) ([]episodeInventoryKey, error) {
	type candidate struct {
		inventoryCapacityHead
		when time.Time
	}
	var candidates []candidate
	projected := need
	views := map[[2]string]int{physicalInventorySeries(incoming): 1}
	s.stateMu.Lock()
	for _, head := range heads {
		if head.key == incoming {
			continue
		}
		projected += head.storedBytes
		if head.hasGeneration {
			views[physicalInventorySeries(head.key)]++
		} else if head.storedBytes <= 0 {
			continue
		}
		when, ok := s.access[head.key]
		if !ok {
			when = time.UnixMilli(head.lastAccessAt)
		}
		candidates = append(candidates, candidate{head, when})
	}
	s.stateMu.Unlock()
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].when.Equal(candidates[j].when) {
			return candidates[i].when.Before(candidates[j].when)
		}
		return candidates[i].key.String() < candidates[j].key.String()
	})

	// Check active readers after sorting. The caller holds the connection
	// write lock, so a snapshot that starts after selection reads after commit.
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	var victims []episodeInventoryKey
	for _, head := range candidates {
		if projected <= s.maxBytes && len(views) <= s.maxSeries {
			break
		}
		if s.active[head.key] > 0 {
			continue
		}
		victims = append(victims, head.key)
		projected -= head.storedBytes
		if head.hasGeneration {
			series := physicalInventorySeries(head.key)
			views[series]--
			if views[series] == 0 {
				delete(views, series)
			}
		}
	}
	if projected > s.maxBytes || len(views) > s.maxSeries {
		return nil, fmt.Errorf("%w: cannot release room for %d bytes", errEpisodeInventoryCapExceeded, projected)
	}
	return victims, nil
}

// evict removes source generations and heads inside the caller's transaction.
func (s *episodeInventoryStore) evict(keys []episodeInventoryKey) error {
	entries, err := s.db.prepare(`DELETE FROM episode_inventory_entries
		WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?`)
	if err != nil {
		return err
	}
	defer entries.finalize()
	head, err := s.db.prepare(`DELETE FROM episode_inventory_heads
		WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?`)
	if err != nil {
		return err
	}
	defer head.finalize()
	for _, key := range keys {
		if err := entries.exec(key.ServerID, key.SeriesOriginalID, key.ViewHash); err != nil {
			return err
		}
		if err := head.exec(key.ServerID, key.SeriesOriginalID, key.ViewHash); err != nil {
			return err
		}
	}
	return nil
}

// refreshTotals recomputes the stored byte total and the physical-series count
// from the database and caches them in memory.
func (s *episodeInventoryStore) refreshTotals() (int64, int) {
	var total int64
	var series int
	err := s.db.withReadLock(func() error {
		var err error
		total, series, err = s.readTotals()
		return err
	})
	if err != nil {
		s.stateMu.Lock()
		total, series = s.totalBytes, s.seriesCount
		s.stateMu.Unlock()
		return total, series
	}
	s.stateMu.Lock()
	s.totalBytes, s.seriesCount = total, series
	s.stateMu.Unlock()
	return total, series
}

// readTotals runs under the connection lock, including inside server deletion.
func (s *episodeInventoryStore) readTotals() (int64, int, error) {
	stmt, err := s.db.prepare(`SELECT COALESCE(SUM(bytes), 0), COALESCE(SUM(active), 0) FROM (
		SELECT SUM(stored_bytes) AS bytes, MAX(active_generation > 0) AS active
		FROM episode_inventory_heads GROUP BY server_id, series_original_id)`)
	if err != nil {
		return 0, 0, err
	}
	defer stmt.finalize()
	if _, err := stmt.step(); err != nil {
		return 0, 0, err
	}
	return stmt.columnInt64(0), stmt.columnInt(1), nil
}

// Caller holds publishMu and the matching deletion transaction has committed.
func (s *episodeInventoryStore) forgetServer(serverID string, bytes int64, series int) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	for key := range s.access {
		if key.ServerID == serverID {
			delete(s.access, key)
		}
	}
	for key := range s.active {
		if key.ServerID == serverID {
			delete(s.active, key)
		}
	}
	s.totalBytes, s.seriesCount = bytes, series
}

// hasSeriesSource reports whether any view of this physical series is stored. It
// lets the overlay classify a standalone identity without guessing from an ID.
func (s *episodeInventoryStore) hasSeriesSource(serverID, seriesOriginalID string) bool {
	if s == nil || s.db == nil || serverID == "" || seriesOriginalID == "" {
		return false
	}
	found := false
	query := "SELECT 1 FROM episode_inventory_heads WHERE server_id = ? AND series_original_id = ? LIMIT 1"
	_ = s.db.withReadLock(func() error {
		stmt, err := s.db.prepare(query)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(serverID, seriesOriginalID); err != nil {
			return err
		}
		hasRow, err := stmt.step()
		if err != nil {
			return err
		}
		found = hasRow
		return nil
	})
	return found
}

// stats reports the cached accounting. Tests use it to check the caps; the request
// path never needs it.
func (s *episodeInventoryStore) stats() (int64, int) {
	if s == nil {
		return 0, 0
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.totalBytes, s.seriesCount
}
