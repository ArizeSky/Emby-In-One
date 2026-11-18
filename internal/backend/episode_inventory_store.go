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
	episodeInventoryFreshWindow  = 10 * time.Minute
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
	db     *sqliteDB
	logger *Logger
	// publishMu serializes publish/evict so two refreshes cannot each pass the
	// capacity check and then both insert.
	publishMu sync.Mutex
	// stateMu guards the in-memory accounting and the eviction order. It is never
	// held while the connection lock is taken, so a writer waiting for the
	// connection cannot deadlock a reader that is finishing its bookkeeping.
	stateMu     sync.Mutex
	totalBytes  int64
	seriesCount int
	// maxBytes/maxSeries are the configured caps. Tests lower them instead of
	// staging megabytes; production keeps the design's 64 MiB / 2000 series.
	maxBytes  int64
	maxSeries int
	access    map[episodeInventoryKey]time.Time
	active    map[episodeInventoryKey]int
	now       func() time.Time
}

// newEpisodeInventoryStore creates the two tables idempotently, audits the stored
// byte total and returns the store. It never drops a column or a row.
func newEpisodeInventoryStore(db *sqliteDB, logger *Logger) (*episodeInventoryStore, error) {
	if db == nil {
		return nil, errEpisodeInventoryUnavailable
	}
	store := &episodeInventoryStore{
		db:        db,
		logger:    logger,
		access:    map[episodeInventoryKey]time.Time{},
		active:    map[episodeInventoryKey]int{},
		now:       time.Now,
		maxBytes:  episodeInventoryMaxBytes,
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
	type sizedSource struct {
		key   episodeInventoryKey
		bytes int64
	}
	var sources []sizedSource
	err := s.db.withReadLock(func() error {
		stmt, err := s.db.prepare(`
			SELECT server_id, series_original_id, source_view_hash,
			       COALESCE(SUM(LENGTH(metadata_json) + LENGTH(episode_original_id)
			           + LENGTH(season_original_id) + LENGTH(virtual_item_id)), 0),
			       COUNT(*)
			FROM episode_inventory_entries
			GROUP BY server_id, series_original_id, source_view_hash, generation
		`)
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
				return nil
			}
			sources = append(sources, sizedSource{
				key: episodeInventoryKey{
					ServerID:         stmt.columnText(0),
					SeriesOriginalID: stmt.columnText(1),
					ViewHash:         stmt.columnText(2),
				},
				bytes: stmt.columnInt64(3) + stmt.columnInt64(4)*episodeInventoryRowOverhead,
			})
		}
	})
	if err != nil {
		return fmt.Errorf("episode inventory audit: %w", err)
	}
	sizes := map[episodeInventoryKey]int64{}
	for _, source := range sources {
		sizes[source.key] += source.bytes
	}
	var heads []episodeInventoryHead
	err = s.db.withReadLock(func() error {
		loaded, err := s.loadHeads()
		heads = loaded
		return err
	})
	if err != nil {
		return fmt.Errorf("episode inventory audit: %w", err)
	}
	var total int64
	series := map[string]struct{}{}
	access := map[episodeInventoryKey]time.Time{}
	for _, head := range heads {
		total += sizes[head.Key]
		if head.ActiveGeneration > 0 {
			series[head.Key.ServerID+"\x00"+head.Key.SeriesOriginalID] = struct{}{}
		}
		access[head.Key] = time.UnixMilli(head.LastAccessAt)
	}
	s.stateMu.Lock()
	s.totalBytes = total
	s.seriesCount = len(series)
	for key, at := range access {
		s.access[key] = at
	}
	s.stateMu.Unlock()
	for _, head := range heads {
		if sizes[head.Key] == head.StoredBytes {
			continue
		}
		query := "UPDATE episode_inventory_heads SET stored_bytes = ?" +
			" WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?"
		if err := s.db.writeParams(query, sizes[head.Key], head.Key.ServerID, head.Key.SeriesOriginalID, head.Key.ViewHash); err != nil {
			return fmt.Errorf("episode inventory audit: repair stored_bytes: %w", err)
		}
	}
	if s.logger != nil && len(heads) > 0 {
		s.logger.Infof("episode inventory: %d source(s), %d series, %d stored bytes", len(heads), len(series), total)
	}
	return nil
}

// loadHeads reads every head row. The caller holds the connection read lock.
func (s *episodeInventoryStore) loadHeads() ([]episodeInventoryHead, error) {
	stmt, err := s.db.prepare(`
		SELECT server_id, series_original_id, source_view_hash, active_generation,
		       complete, completed_at, expires_at, last_attempt_at, retry_after,
		       last_failure, refresh_epoch, stored_bytes, last_access_at,
		       library_ids, library_verified
		FROM episode_inventory_heads
		ORDER BY server_id, series_original_id, source_view_hash
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	var heads []episodeInventoryHead
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			return heads, nil
		}
		heads = append(heads, scanInventoryHead(stmt))
	}
}

func scanInventoryHead(stmt *sqliteStmt) episodeInventoryHead {
	libraryIDs, libraryVerified := decodeInventoryLibraryAttribution(stmt.columnText(13), stmt.columnInt(14) != 0)
	return episodeInventoryHead{
		Key: episodeInventoryKey{
			ServerID:         stmt.columnText(0),
			SeriesOriginalID: stmt.columnText(1),
			ViewHash:         stmt.columnText(2),
		},
		ActiveGeneration: stmt.columnInt64(3),
		Complete:         stmt.columnInt(4) != 0,
		CompletedAt:      stmt.columnInt64(5),
		ExpiresAt:        stmt.columnInt64(6),
		LastAttemptAt:    stmt.columnInt64(7),
		RetryAfter:       stmt.columnInt64(8),
		LastFailure:      stmt.columnText(9),
		RefreshEpoch:     stmt.columnInt64(10),
		StoredBytes:      stmt.columnInt64(11),
		LastAccessAt:     stmt.columnInt64(12),
		LibraryIDs:       libraryIDs,
		LibraryVerified:  libraryVerified,
	}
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

// loadHead reads one head row. The caller holds the connection read lock.
func (s *episodeInventoryStore) loadHead(key episodeInventoryKey) (episodeInventoryHead, bool, error) {
	stmt, err := s.db.prepare(`
		SELECT server_id, series_original_id, source_view_hash, active_generation,
		       complete, completed_at, expires_at, last_attempt_at, retry_after,
		       last_failure, refresh_epoch, stored_bytes, last_access_at,
		       library_ids, library_verified
		FROM episode_inventory_heads
		WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?
	`)
	if err != nil {
		return episodeInventoryHead{}, false, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(key.ServerID, key.SeriesOriginalID, key.ViewHash); err != nil {
		return episodeInventoryHead{}, false, err
	}
	hasRow, err := stmt.step()
	if err != nil || !hasRow {
		return episodeInventoryHead{}, false, err
	}
	return scanInventoryHead(stmt), true, nil
}

// head reports the stored state of one source without reading its entries.
func (s *episodeInventoryStore) head(key episodeInventoryKey) (episodeInventoryHead, bool, error) {
	if s == nil || s.db == nil {
		return episodeInventoryHead{}, false, errEpisodeInventoryUnavailable
	}
	var head episodeInventoryHead
	var found bool
	err := s.db.withReadLock(func() error {
		var err error
		head, found, err = s.loadHead(key)
		return err
	})
	return head, found, err
}

// snapshot reads one source's head and the entries of its active generation in a
// single locked read window: the head can never be paired with another
// generation's entries, because a publish needs the connection write lock this
// read holds. The source is protected from eviction for the duration.
func (s *episodeInventoryStore) snapshot(key episodeInventoryKey) (episodeInventorySnapshot, bool, error) {
	if s == nil || s.db == nil {
		return episodeInventorySnapshot{}, false, errEpisodeInventoryUnavailable
	}
	if !key.valid() {
		return episodeInventorySnapshot{}, false, errEpisodeInventoryInvalid
	}
	s.beginUse(key)
	defer s.endUse(key)
	var snapshot episodeInventorySnapshot
	var found bool
	err := s.db.withReadLock(func() error {
		head, ok, err := s.loadHead(key)
		if err != nil || !ok {
			return err
		}
		found = true
		snapshot.Head = head
		if head.ActiveGeneration <= 0 {
			return nil
		}
		entries, err := s.loadEntries(key, head.ActiveGeneration)
		if err != nil {
			return err
		}
		snapshot.Entries = entries
		return nil
	})
	if err != nil {
		return episodeInventorySnapshot{}, false, err
	}
	return snapshot, found, nil
}

// loadEntries reads the entries of one generation. The caller holds the connection
// read lock.
func (s *episodeInventoryStore) loadEntries(key episodeInventoryKey, generation int64) ([]episodeInventoryEntry, error) {
	stmt, err := s.db.prepare(`
		SELECT episode_original_id, season_original_id, season_number,
		       episode_number, virtual_item_id, metadata_json
		FROM episode_inventory_entries
		WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?
		  AND generation = ?
		ORDER BY season_number, episode_number, episode_original_id
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(key.ServerID, key.SeriesOriginalID, key.ViewHash, generation); err != nil {
		return nil, err
	}
	var entries []episodeInventoryEntry
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			return entries, nil
		}
		entry := episodeInventoryEntry{
			EpisodeOriginalID: stmt.columnText(0),
			SeasonOriginalID:  stmt.columnText(1),
			SeasonNumber:      stmt.columnInt(2),
			EpisodeNumber:     stmt.columnInt(3),
			VirtualItemID:     stmt.columnText(4),
		}
		if raw := stmt.columnText(5); raw != "" {
			var metadata map[string]any
			if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
				return nil, fmt.Errorf("episode inventory: decode metadata: %w", err)
			}
			entry.Metadata = metadata
		}
		entries = append(entries, entry)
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
	s.touchLocked(key)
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
func encodeInventoryEntries(key episodeInventoryKey, entries []episodeInventoryEntry) ([]string, int64, error) {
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
	encoded, bytes, err := encodeInventoryEntries(pub.Key, pub.Entries)
	if err != nil {
		return episodeInventoryHead{}, err
	}
	if bytes > episodeInventoryStageBytes {
		return episodeInventoryHead{}, fmt.Errorf("%w: %d staged bytes", errEpisodeInventoryCapExceeded, bytes)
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
		for i, entry := range pub.Entries {
			if err := s.db.execParams(`
				INSERT OR REPLACE INTO episode_inventory_entries (
					server_id, series_original_id, source_view_hash, generation,
					episode_original_id, season_original_id, season_number,
					episode_number, virtual_item_id, metadata_json
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`,
				pub.Key.ServerID, pub.Key.SeriesOriginalID, pub.Key.ViewHash, generation,
				entry.EpisodeOriginalID, entry.SeasonOriginalID, entry.SeasonNumber,
				entry.EpisodeNumber, entry.VirtualItemID, encoded[i]); err != nil {
				return err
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
	for {
		projected := total - existing + need
		newSeries := series
		if countsAsNewSeries {
			newSeries++
		}
		if projected <= s.maxBytes && newSeries <= s.maxSeries {
			return nil
		}
		candidate, ok := s.evictionCandidate(key)
		if !ok {
			return fmt.Errorf("%w: cannot release room for %d bytes", errEpisodeInventoryCapExceeded, projected)
		}
		if err := s.evict(candidate); err != nil {
			return err
		}
		total, series = s.refreshTotals()
	}
}

// evictionCandidate returns the oldest accessed source that is neither protected by
// an active read nor the source being published. Ties fall back to the key so the
// order is deterministic.
func (s *episodeInventoryStore) evictionCandidate(exclude episodeInventoryKey) (episodeInventoryKey, bool) {
	var heads []episodeInventoryHead
	err := s.db.withReadLock(func() error {
		loaded, err := s.loadHeads()
		heads = loaded
		return err
	})
	if err != nil {
		return episodeInventoryKey{}, false
	}
	type candidate struct {
		key  episodeInventoryKey
		when time.Time
	}
	var candidates []candidate
	s.stateMu.Lock()
	for _, head := range heads {
		if head.Key == exclude || s.active[head.Key] > 0 {
			continue
		}
		if head.ActiveGeneration <= 0 && head.StoredBytes <= 0 {
			continue
		}
		when, ok := s.access[head.Key]
		if !ok {
			when = time.UnixMilli(head.LastAccessAt)
		}
		candidates = append(candidates, candidate{key: head.Key, when: when})
	}
	s.stateMu.Unlock()
	if len(candidates) == 0 {
		return episodeInventoryKey{}, false
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].when.Equal(candidates[j].when) {
			return candidates[i].when.Before(candidates[j].when)
		}
		return candidates[i].key.String() < candidates[j].key.String()
	})
	return candidates[0].key, true
}

// evict removes one source's generation and its head. Personal watch rows live in
// another table and are never touched.
func (s *episodeInventoryStore) evict(key episodeInventoryKey) error {
	err := s.db.withWriteTx(func() error {
		entries := "DELETE FROM episode_inventory_entries" +
			" WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?"
		if err := s.db.execParams(entries, key.ServerID, key.SeriesOriginalID, key.ViewHash); err != nil {
			return err
		}
		head := "DELETE FROM episode_inventory_heads" +
			" WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?"
		return s.db.execParams(head, key.ServerID, key.SeriesOriginalID, key.ViewHash)
	})
	if err != nil {
		return err
	}
	s.stateMu.Lock()
	delete(s.access, key)
	s.stateMu.Unlock()
	return nil
}

// refreshTotals recomputes the stored byte total and the physical-series count
// from the database and caches them in memory.
func (s *episodeInventoryStore) refreshTotals() (int64, int) {
	var total int64
	var series int
	err := s.db.withReadLock(func() error {
		stmt, err := s.db.prepare("SELECT COALESCE(SUM(stored_bytes), 0) FROM episode_inventory_heads")
		if err != nil {
			return err
		}
		hasRow, stepErr := stmt.step()
		if stepErr == nil && hasRow {
			total = stmt.columnInt64(0)
		}
		stmt.finalize()
		if stepErr != nil {
			return stepErr
		}
		countQuery := `SELECT COUNT(*) FROM (` +
			"SELECT DISTINCT server_id, series_original_id" +
			" FROM episode_inventory_heads WHERE active_generation > 0)"
		countStmt, err := s.db.prepare(countQuery)
		if err != nil {
			return err
		}
		defer countStmt.finalize()
		hasRow, stepErr = countStmt.step()
		if stepErr == nil && hasRow {
			series = countStmt.columnInt(0)
		}
		return stepErr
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
