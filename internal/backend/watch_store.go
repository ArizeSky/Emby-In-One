package backend

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// WatchProgress stores per-proxy-user watch state for a single item.
type WatchProgress struct {
	ProxyUserID       string
	VirtualItemID     string
	ServerID          string
	OriginalItemID    string
	ItemType          string // "Movie", "Episode", etc.
	SeriesVirtualID   string // virtual ID of parent series (episodes only)
	SeriesOriginalID  string // upstream original ID of parent series
	SeriesName        string
	ParentIndexNumber int // season number
	IndexNumber       int // episode number
	Name              string
	ProductionYear    int
	ProviderTmdb      string
	PositionTicks     int64
	RuntimeTicks      int64
	Played            bool
	IsFavorite        bool
	LastPlayed        int64 // Unix milliseconds
	// PlayedRevision orders explicit played/unplayed operations across the alias
	// family of one media item (design 6.5). Zero means "written before the
	// revision column existed" (or by a path that does not express played state),
	// and those rows keep the historical OR merge.
	PlayedRevision int64
	// HideFromResume and HideRevision are the merged per-item preference decision
	// (design E.2), filled by localUserState from the user_item_preferences table.
	// HideRevision zero means no explicit decision was recorded, so the overlay
	// must not claim either value. A progress row and a preference row are
	// independent: hiding an item with no progress still needs the decision.
	HideFromResume bool
	HideRevision   int64
}

// WatchStore manages per-user watch history in SQLite.
type WatchStore struct {
	db *sqliteDB
	// mu serializes access to the connection; readers take RLock so page requests
	// for different users do not queue behind each other.
	mu     sync.RWMutex
	logger *Logger
	// aliasResolver answers the currently verified public IDs of one media item.
	// An explicit played/unplayed decision is one user action on one media item,
	// so it must land on every alias the client may later ask about (design 6.5);
	// without a resolver the store falls back to the ID it was given.
	aliasResolver func(virtualItemID string) []string
}

// NewWatchStore initializes the watch_progress table on the shared DB.
func NewWatchStore(db *sqliteDB, logger *Logger) (*WatchStore, error) {
	if db == nil {
		return nil, fmt.Errorf("database is nil")
	}
	if err := db.exec(`
		CREATE TABLE IF NOT EXISTS user_watch_progress (
			proxy_user_id TEXT NOT NULL,
			virtual_item_id TEXT NOT NULL,
			server_id TEXT NOT NULL,
			original_item_id TEXT NOT NULL DEFAULT '',
			item_type TEXT NOT NULL DEFAULT '',
			series_virtual_id TEXT NOT NULL DEFAULT '',
			series_original_id TEXT NOT NULL DEFAULT '',
			series_name TEXT NOT NULL DEFAULT '',
			parent_index_number INTEGER NOT NULL DEFAULT 0,
			index_number INTEGER NOT NULL DEFAULT 0,
			name TEXT NOT NULL DEFAULT '',
			production_year INTEGER NOT NULL DEFAULT 0,
			provider_tmdb TEXT NOT NULL DEFAULT '',
			position_ticks INTEGER NOT NULL DEFAULT 0,
			runtime_ticks INTEGER NOT NULL DEFAULT 0,
			played INTEGER NOT NULL DEFAULT 0,
			is_favorite INTEGER NOT NULL DEFAULT 0,
			last_played INTEGER NOT NULL DEFAULT 0,
			played_revision INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (proxy_user_id, virtual_item_id)
		);
		CREATE INDEX IF NOT EXISTS idx_watch_user ON user_watch_progress(proxy_user_id);
		CREATE INDEX IF NOT EXISTS idx_watch_user_series ON user_watch_progress(proxy_user_id, series_name);
		CREATE INDEX IF NOT EXISTS idx_watch_resume_candidates
			ON user_watch_progress(proxy_user_id, last_played DESC, virtual_item_id)
			WHERE position_ticks > 0 AND played = 0;
		CREATE INDEX IF NOT EXISTS idx_watch_favorites
			ON user_watch_progress(proxy_user_id, last_played DESC)
			WHERE is_favorite = 1;
		CREATE INDEX IF NOT EXISTS idx_watch_next_up_series
			ON user_watch_progress(proxy_user_id, series_virtual_id, parent_index_number DESC, index_number DESC)
			WHERE item_type = 'Episode';
	`); err != nil {
		return nil, fmt.Errorf("watch store schema: %w", err)
	}
	// An existing database was created without played_revision. The column must
	// exist before any statement below references it; CREATE TABLE IF NOT EXISTS
	// leaves the old shape untouched and no watch row may be dropped.
	if err := ensureWatchStateSchema(db); err != nil {
		return nil, fmt.Errorf("watch store schema: %w", err)
	}
	// Per-item decisions (HideFromResume) live in their own table but share the
	// same database and the same revision clock (design E.2).
	if err := ensureItemPreferenceSchema(db); err != nil {
		return nil, fmt.Errorf("item preference schema: %w", err)
	}

	// Migrate dirty data: mark items as played if they were watched >= 90%. Only
	// rows that never recorded an explicit decision (played_revision = 0) may be
	// repaired: resurrecting a row the user explicitly marked unplayed would undo
	// that decision at every restart (design 6.5).
	if err := db.exec(`
		UPDATE user_watch_progress
		SET played = 1
		WHERE position_ticks > 0
		  AND runtime_ticks > 0
		  AND played = 0
		  AND played_revision = 0
		  AND CAST(position_ticks AS REAL) / runtime_ticks >= 0.9
	`); err != nil {
		if logger != nil {
			logger.Warnf("watch store migration warning: %v", err)
		}
	}

	return &WatchStore{db: db, logger: logger}, nil
}

// RecordProgress upserts watch progress for a user+item. Metadata fields are
// only updated when non-empty (allows progressive enrichment).
//
// A report that completes the item (Played = true while the local record was not
// played) is an effective watched operation: it allocates a clock revision and
// writes it, with the same played value, to the whole alias family, so it wins
// over any earlier explicit unplayed decision (design 6.5). Position-only and
// metadata-only reports never touch played_revision.
func (ws *WatchStore) RecordProgress(p *WatchProgress) error {
	return ws.recordProgressWithAliases(p, nil)
}

func (ws *WatchStore) recordProgressWithAliases(p *WatchProgress, aliases []string) error {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if p.Played {
		// Resolve the alias family before taking the store lock: aliasFamily takes
		// the read lock itself, and recordProgressCompleting runs with the write
		// lock held and an open transaction (taking it again would deadlock).
		if aliases == nil {
			aliases = ws.aliasFamily(p.VirtualItemID)
		}
		ws.mu.Lock()
		defer ws.mu.Unlock()
		return ws.recordProgressCompleting(p, time.Now().UnixMilli(), aliases)
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	now := time.Now().UnixMilli()
	return ws.db.writeStatements(func() error {
		return execProgressRow(ws.db, p, now, 0, false)
	})
}

// UpdatePosition updates only the position (and optionally runtime) for an existing record.
func (ws *WatchStore) UpdatePosition(proxyUserID, virtualItemID string, positionTicks, runtimeTicks int64) error {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	ws.mu.Lock()
	defer ws.mu.Unlock()
	now := time.Now().UnixMilli()
	return ws.db.writeParams(`
		UPDATE user_watch_progress SET
			position_ticks = ?,
			runtime_ticks = CASE WHEN ? > 0 THEN ? ELSE runtime_ticks END,
			last_played = ?
		WHERE proxy_user_id = ? AND virtual_item_id = ?
	`, positionTicks, runtimeTicks, runtimeTicks, now, proxyUserID, virtualItemID)
}

// SetAliasResolver installs the verified-alias lookup explicit played writes use.
// It is called once during App construction, before any request is served.
func (ws *WatchStore) SetAliasResolver(resolve func(virtualItemID string) []string) {
	if ws == nil {
		return
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.aliasResolver = resolve
}

// aliasFamily expands one item ID to every alias an explicit played write must
// cover. The requested ID always comes first and the result is never empty.
func (ws *WatchStore) aliasFamily(virtualItemID string) []string {
	ws.mu.RLock()
	resolve := ws.aliasResolver
	ws.mu.RUnlock()
	aliases := []string{virtualItemID}
	if resolve == nil || virtualItemID == "" {
		return aliases
	}
	for _, alias := range resolve(virtualItemID) {
		if alias == "" || containsString(aliases, alias) {
			continue
		}
		aliases = append(aliases, alias)
	}
	return aliases
}

// MarkPlayed sets the played status for a user+item across its whole alias family.
// It is the one-item form of MarkPlayedAliases; both allocate a new clock revision
// so a later explicit unplayed decision is never overruled by a stale alias true.
func (ws *WatchStore) MarkPlayed(proxyUserID, virtualItemID string, played bool) error {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	return ws.MarkPlayedAliases(proxyUserID, ws.aliasFamily(virtualItemID), played)
}

// MarkPlayedAt is MarkPlayed with an explicit user-data date: the playback date a
// client reported (Emby's optional DatePlayed). The date only populates the
// last_played user data; the played_revision ordering clock is still allocated by
// the store write, so a late-dated operation never reorders an event.
func (ws *WatchStore) MarkPlayedAt(proxyUserID, virtualItemID string, played bool, at time.Time) error {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	return ws.MarkPlayedAliasesAt(proxyUserID, ws.aliasFamily(virtualItemID), played, at)
}

// SetFavorite sets the favorite status for a user+item.
func (ws *WatchStore) SetFavorite(proxyUserID, virtualItemID string, favorite bool) error {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.db.writeParams(`
		INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, is_favorite, last_played)
		VALUES (?, ?, '', ?, ?)
		ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET is_favorite = excluded.is_favorite
	`, proxyUserID, virtualItemID, boolToInt(favorite), time.Now().UnixMilli())
}

// SetFavoriteAliases updates all verified public IDs in one transaction. In
// particular, removing a favorite must clear the old alias that contributed it.
func (ws *WatchStore) SetFavoriteAliases(userID string, aliases []string, favorite bool) error {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.db.withWriteTx(func() error {
		for _, id := range aliases {
			if err := ws.db.execParams(`
    INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, is_favorite, last_played)
    VALUES (?, ?, '', ?, ?)
    ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET is_favorite = excluded.is_favorite
   `, userID, id, boolToInt(favorite), time.Now().UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetResumeItems returns items with position > 0 and not fully played, ordered by
// last_played desc. It is the offset-0 view of GetResumeItemsPage.
func (ws *WatchStore) GetResumeItems(proxyUserID string, limit int) ([]WatchProgress, error) {
	return ws.GetResumeItemsPage(proxyUserID, limit, 0)
}

// GetResumeItemsPage is GetResumeItems with an offset so callers can scan past
// candidates that are filtered out after the read (for example entries whose
// only servers are paused). The one-episode-per-series fold is unchanged; only
// the final window uses LIMIT/OFFSET.
func (ws *WatchStore) GetResumeItemsPage(proxyUserID string, limit, offset int) ([]WatchProgress, error) {
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	return ws.queryProgress(proxyUserID, `
 		SELECT virtual_item_id, server_id, original_item_id, item_type,
 			series_virtual_id, series_original_id, series_name,
 			parent_index_number, index_number, name, production_year, provider_tmdb,
 			position_ticks, runtime_ticks, played, is_favorite, last_played
 		FROM (
 			SELECT *, ROW_NUMBER() OVER (
 				PARTITION BY CASE
 					WHEN item_type = 'Episode' AND series_name != '' THEN series_name
 					ELSE virtual_item_id
 				END
 				ORDER BY last_played DESC
 			) AS rn
 			FROM user_watch_progress
 			WHERE proxy_user_id = ? AND position_ticks > 0 AND played = 0
 		)
 		WHERE rn = 1
 		ORDER BY last_played DESC
		LIMIT ? OFFSET ?
	`, proxyUserID, limit, offset)
}

// GetFavoriteItems returns all favorited items for a user.
func (ws *WatchStore) GetFavoriteItems(proxyUserID string) ([]WatchProgress, error) {
	return ws.queryProgress(proxyUserID, `
 		SELECT virtual_item_id, server_id, original_item_id, item_type,
 			series_virtual_id, series_original_id, series_name,
 			parent_index_number, index_number, name, production_year, provider_tmdb,
 			position_ticks, runtime_ticks, played, is_favorite, last_played
 		FROM user_watch_progress
 		WHERE proxy_user_id = ? AND is_favorite = 1
 		ORDER BY last_played DESC
 	`, proxyUserID)
}

// GetPlayedItems returns every item the user has marked as played.
func (ws *WatchStore) GetPlayedItems(proxyUserID string) ([]WatchProgress, error) {
	return ws.queryProgress(proxyUserID, `
 		SELECT virtual_item_id, server_id, original_item_id, item_type,
 			series_virtual_id, series_original_id, series_name,
 			parent_index_number, index_number, name, production_year, provider_tmdb,
 			position_ticks, runtime_ticks, played, is_favorite, last_played
 		FROM user_watch_progress
 		WHERE proxy_user_id = ? AND played = 1
 		ORDER BY last_played DESC
 	`, proxyUserID)
}

// GetResumableItems returns the items the user is part-way through. It is the same
// predicate as GetResumeItems without the one-episode-per-series fold, because a
// list filter has to see every matching item to page and count them.
func (ws *WatchStore) GetResumableItems(proxyUserID string) ([]WatchProgress, error) {
	return ws.queryProgress(proxyUserID, `
 		SELECT virtual_item_id, server_id, original_item_id, item_type,
 			series_virtual_id, series_original_id, series_name,
 			parent_index_number, index_number, name, production_year, provider_tmdb,
 			position_ticks, runtime_ticks, played, is_favorite, last_played
 		FROM user_watch_progress
 		WHERE proxy_user_id = ? AND position_ticks > 0 AND played = 0
 		ORDER BY last_played DESC
 	`, proxyUserID)
}

// GetProgress returns the watch progress for a specific user+item, or (nil, nil)
// when there is no record. A database failure is reported as an error so callers
// can tell "no local record" apart from "the read failed" — the overlay layer
// clears upstream userdata on the former, and must not do so on the latter.
func (ws *WatchStore) GetProgress(proxyUserID, virtualItemID string) (*WatchProgress, error) {
	rows, err := ws.queryProgressWithRevision(proxyUserID, true, `
 		SELECT virtual_item_id, server_id, original_item_id, item_type,
 			series_virtual_id, series_original_id, series_name,
 			parent_index_number, index_number, name, production_year, provider_tmdb,
 			position_ticks, runtime_ticks, played, is_favorite, last_played, played_revision
 		FROM user_watch_progress
 		WHERE proxy_user_id = ? AND virtual_item_id = ?
 	`, proxyUserID, virtualItemID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// GetNextUpSeries returns one row per series the user has played episodes of,
// with the highest-numbered watched episode per series.
func (ws *WatchStore) GetNextUpSeries(proxyUserID string) ([]WatchProgress, error) {
	all, err := ws.queryProgress(proxyUserID, `
 		SELECT virtual_item_id, server_id, original_item_id, item_type,
 			series_virtual_id, series_original_id, series_name,
 			parent_index_number, index_number, name, production_year, provider_tmdb,
 			position_ticks, runtime_ticks, played, is_favorite, last_played
 		FROM user_watch_progress
 		WHERE proxy_user_id = ? AND item_type = 'Episode' AND series_name != ''
 			AND (played = 1 OR position_ticks > 0)
 		ORDER BY series_name, parent_index_number DESC, index_number DESC
 	`, proxyUserID)
	if err != nil {
		return nil, err
	}
	// Deduplicate: keep only the highest-numbered episode per series. The series identity
	// is the virtual ID, not the display name — two different series can share a name, and
	// folding them together would hide one of them from Continue Watching.
	indices := map[string]int{}
	result := make([]WatchProgress, 0)
	for _, row := range all {
		key := "series:" + row.SeriesVirtualID
		if row.SeriesVirtualID == "" {
			key = "item:" + row.VirtualItemID
		}
		if index, exists := indices[key]; exists {
			if laterEpisode(row, result[index]) {
				result[index] = row
			}
			continue
		}
		indices[key] = len(result)
		result = append(result, row)
	}
	return result, nil
}

// GetNextUpForSeries returns the highest-numbered episode the user has watched
// (played or in-progress) for a specific series, identified by virtual series ID.
// Like GetProgress it reports read failures as an error instead of a bare nil.
func (ws *WatchStore) GetNextUpForSeries(proxyUserID, seriesVirtualID string) (*WatchProgress, error) {
	rows, err := ws.queryProgress(proxyUserID, `
 		SELECT virtual_item_id, server_id, original_item_id, item_type,
 			series_virtual_id, series_original_id, series_name,
 			parent_index_number, index_number, name, production_year, provider_tmdb,
 			position_ticks, runtime_ticks, played, is_favorite, last_played
 		FROM user_watch_progress
 		WHERE proxy_user_id = ? AND series_virtual_id = ? AND item_type = 'Episode'
 			AND (played = 1 OR position_ticks > 0)
 		ORDER BY parent_index_number DESC, index_number DESC
 		LIMIT 1
 	`, proxyUserID, seriesVirtualID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// DeleteUser removes all local user state for a proxy user: watch progress and
// the per-item preference decisions. Both delete in one transaction so a failed
// deletion never leaves one half of the user's record behind.
func (ws *WatchStore) DeleteUser(proxyUserID string) error {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.db.withWriteTx(func() error {
		if err := deleteUserItemPreferences(ws.db, proxyUserID); err != nil {
			return err
		}
		return ws.db.execParams(`DELETE FROM user_watch_progress WHERE proxy_user_id = ?`, proxyUserID)
	})
}

// DeleteServerData removes all watch data for a deleted server. Rows keyed by the
// server's real server_id go first; skeleton rows (server_id = ”, inserted by
// MarkPlayed/SetFavorite for an item with no prior record) are then cascaded by
// their virtual item id through id_mappings, which is why this must run before
// IDStore.RemoveByServerID drops those mappings.
func (ws *WatchStore) DeleteServerData(serverID string) error {
	if serverID == "" {
		return nil
	}
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.db.withWriteTx(func() error {
		if err := ws.db.execParams(`DELETE FROM user_watch_progress WHERE server_id = ?`, serverID); err != nil {
			return err
		}
		return ws.db.execParams(`DELETE FROM user_watch_progress WHERE server_id = '' AND virtual_item_id IN (SELECT virtual_id FROM id_mappings WHERE server_id = ?)`, serverID)
	})
}

// queryProgress runs a read-only progress query under the store lock and the
// connection read lock, so a read in progress can never interleave with
// another store's open transaction on the shared SQLite connection.
func (ws *WatchStore) queryProgress(proxyUserID, query string, args ...any) (rows []WatchProgress, err error) {
	return ws.queryProgressWithRevision(proxyUserID, false, query, args...)
}

// queryProgressWithRevision is queryProgress for a column list that also selects
// played_revision. Both share one implementation so the lock and the read window
// stay identical.
func (ws *WatchStore) queryProgressWithRevision(proxyUserID string, withRevision bool, query string, args ...any) (rows []WatchProgress, err error) {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	err = ws.db.withReadLock(func() error {
		stmt, err := ws.db.prepare(query)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(args...); err != nil {
			return err
		}
		if withRevision {
			rows, err = ws.scanRowsWithRevision(proxyUserID, stmt)
		} else {
			rows, err = ws.scanRows(proxyUserID, stmt)
		}
		return err
	})
	return rows, err
}

func (ws *WatchStore) scanRows(proxyUserID string, stmt *sqliteStmt) ([]WatchProgress, error) {
	return scanProgressRows(proxyUserID, stmt, false)
}

// scanRowsWithRevision is scanRows for the queries that also select
// played_revision. The legacy 17-column selects (watch_candidates.go) keep
// using scanRows, so the extra column never has to exist for them.
func (ws *WatchStore) scanRowsWithRevision(proxyUserID string, stmt *sqliteStmt) ([]WatchProgress, error) {
	return scanProgressRows(proxyUserID, stmt, true)
}

func scanProgressRows(proxyUserID string, stmt *sqliteStmt, withRevision bool) ([]WatchProgress, error) {
	var results []WatchProgress
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			break
		}
		row := WatchProgress{
			ProxyUserID:       proxyUserID,
			VirtualItemID:     stmt.columnText(0),
			ServerID:          stmt.columnText(1),
			OriginalItemID:    stmt.columnText(2),
			ItemType:          stmt.columnText(3),
			SeriesVirtualID:   stmt.columnText(4),
			SeriesOriginalID:  stmt.columnText(5),
			SeriesName:        stmt.columnText(6),
			ParentIndexNumber: stmt.columnInt(7),
			IndexNumber:       stmt.columnInt(8),
			Name:              stmt.columnText(9),
			ProductionYear:    stmt.columnInt(10),
			ProviderTmdb:      stmt.columnText(11),
			PositionTicks:     stmt.columnInt64(12),
			RuntimeTicks:      stmt.columnInt64(13),
			Played:            stmt.columnInt(14) != 0,
			IsFavorite:        stmt.columnInt(15) != 0,
			LastPlayed:        stmt.columnInt64(16),
		}
		if withRevision {
			row.PlayedRevision = stmt.columnInt64(17)
		}
		results = append(results, row)
	}
	return results, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// progressBatchIDs caps one IN list. IDs are short, but a filtered page can resolve
// to hundreds of aliases and every one of them is a bound parameter.
const progressBatchIDs = 200

// GetProgressBatch returns the watch rows for a set of virtual item IDs, keyed by
// ID. It is the list form of GetProgress: the local user-state filter needs the
// alias family of every candidate on the page, and reading them one at a time
// turned a single request into one statement per candidate.
func (ws *WatchStore) GetProgressBatch(proxyUserID string, virtualItemIDs []string) (map[string]WatchProgress, error) {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	out := make(map[string]WatchProgress, len(virtualItemIDs))
	for start := 0; start < len(virtualItemIDs); start += progressBatchIDs {
		end := min(start+progressBatchIDs, len(virtualItemIDs))
		chunk := virtualItemIDs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk)+1)
		args = append(args, proxyUserID)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := ws.queryProgressWithRevision(proxyUserID, true, `
			SELECT virtual_item_id, server_id, original_item_id, item_type,
				series_virtual_id, series_original_id, series_name,
				parent_index_number, index_number, name, production_year, provider_tmdb,
				position_ticks, runtime_ticks, played, is_favorite, last_played, played_revision
			FROM user_watch_progress
			WHERE proxy_user_id = ? AND virtual_item_id IN (`+placeholders+`)
		`, args...)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.VirtualItemID] = row
		}
	}
	return out, nil
}

// ————— played-state clock and revisions (design 6.5) ————————————————

// ensureWatchStateSchema adds the single-row watch_state_clock table and the
// played_revision column idempotently. It never rewrites existing watch rows: a
// pre-migration row keeps played_revision = 0 and therefore keeps the legacy OR
// merge until the user next marks it.
func ensureWatchStateSchema(db *sqliteDB) error {
	if db == nil {
		return nil
	}
	hasRevision, err := tableHasColumn(db, "user_watch_progress", "played_revision")
	if err != nil {
		return err
	}
	if !hasRevision {
		if err := db.exec("ALTER TABLE user_watch_progress ADD COLUMN played_revision INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	if err := db.exec(`
		CREATE TABLE IF NOT EXISTS watch_state_clock (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			revision INTEGER NOT NULL
		);
		INSERT OR IGNORE INTO watch_state_clock (id, revision) VALUES (1, 0);
	`); err != nil {
		return err
	}
	// The clock must never be behind a revision that is already published, or a
	// retry could hand out a revision that is no longer unique.
	return db.exec(`
		UPDATE watch_state_clock
		SET revision = (SELECT COALESCE(MAX(played_revision), 0) FROM user_watch_progress)
		WHERE revision < (SELECT COALESCE(MAX(played_revision), 0) FROM user_watch_progress);
	`)
}

// watchStateClockRevision reports the last revision handed out. Tests and the
// startup repair use it; a normal request path never needs the raw value.
func (ws *WatchStore) watchStateClockRevision() (int64, error) {
	var revision int64
	err := ws.db.withReadLock(func() error {
		stmt, err := ws.db.prepare("SELECT revision FROM watch_state_clock WHERE id = 1")
		if err != nil {
			return err
		}
		defer stmt.finalize()
		hasRow, err := stmt.step()
		if err != nil {
			return err
		}
		if hasRow {
			revision = stmt.columnInt64(0)
		}
		return nil
	})
	return revision, err
}

// nextClockRevision bumps the clock inside the caller's transaction and returns the
// new value. The caller must already hold the connection write lock (withWriteTx),
// so no other writer can interleave and hand out the same revision twice.
func nextClockRevision(db *sqliteDB) (int64, error) {
	var current int64
	stmt, err := db.prepare("SELECT revision FROM watch_state_clock WHERE id = 1")
	if err != nil {
		return 0, err
	}
	hasRow, stepErr := stmt.step()
	if stepErr == nil && hasRow {
		current = stmt.columnInt64(0)
	}
	stmt.finalize()
	if stepErr != nil {
		return 0, stepErr
	}
	next := current + 1
	if hasRow {
		if err := db.execParams("UPDATE watch_state_clock SET revision = ? WHERE id = 1", next); err != nil {
			return 0, err
		}
		return next, nil
	}
	if err := db.execParams("INSERT INTO watch_state_clock (id, revision) VALUES (1, ?)", next); err != nil {
		return 0, err
	}
	return next, nil
}

// MarkPlayedAliases records one explicit played/unplayed decision for every alias
// in the family. The clock bump, the local rows and the caller's whole change are
// one transaction: a failure leaves both the played state and the clock untouched,
// so a retry allocates a fresh revision instead of reusing a published one.
func (ws *WatchStore) MarkPlayedAliases(proxyUserID string, aliases []string, played bool) error {
	return ws.MarkPlayedAliasesAt(proxyUserID, aliases, played, time.Time{})
}

// MarkPlayedAliasesAt is MarkPlayedAliases with an optional explicit user-data
// date (zero keeps the receive time). The date is user data only: it writes
// last_played and nothing else, so favourites, positions and the played_revision
// event order keep their existing meaning.
func (ws *WatchStore) MarkPlayedAliasesAt(proxyUserID string, aliases []string, played bool, at time.Time) error {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if len(aliases) == 0 {
		return nil
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	now := time.Now().UnixMilli()
	if !at.IsZero() {
		now = at.UTC().UnixMilli()
	}
	return ws.db.withWriteTx(func() error {
		revision, err := nextClockRevision(ws.db)
		if err != nil {
			return err
		}
		return writePlayedAliases(ws.db, proxyUserID, aliases, played, revision, now)
	})
}

// writePlayedAliases writes one played value and revision to every alias. It only
// touches played, played_revision and last_played: favourites, positions and the
// rest of the metadata row must survive an unplayed/played toggle.
func writePlayedAliases(db *sqliteDB, proxyUserID string, aliases []string, played bool, revision, now int64) error {
	for _, alias := range aliases {
		if alias == "" {
			continue
		}
		if err := db.execParams(`
			INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, played, played_revision, last_played)
			VALUES (?, ?, '', ?, ?, ?)
			ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET
				played = excluded.played,
				played_revision = excluded.played_revision,
				last_played = excluded.last_played
		`, proxyUserID, alias, boolToInt(played), revision, now); err != nil {
			return err
		}
	}
	return nil
}

// recordProgressCompleting is RecordProgress for a report that claims the item is
// played. Only a real transition allocates a revision; an already-played row keeps
// its metadata update and its existing revision.
func (ws *WatchStore) recordProgressCompleting(p *WatchProgress, now int64, aliases []string) error {
	return ws.db.withWriteTx(func() error {
		localPlayed, known, err := playedRowState(ws.db, p.ProxyUserID, p.VirtualItemID)
		if err != nil {
			return err
		}
		if known && localPlayed {
			return execProgressRow(ws.db, p, now, 0, false)
		}
		revision, err := nextClockRevision(ws.db)
		if err != nil {
			return err
		}
		if err := execProgressRow(ws.db, p, now, revision, true); err != nil {
			return err
		}
		return writePlayedAliases(ws.db, p.ProxyUserID, aliases, true, revision, now)
	})
}

// playedRowState reads the current played flag of one row. known is false when the
// row does not exist yet.
func playedRowState(db *sqliteDB, proxyUserID, virtualItemID string) (played, known bool, err error) {
	stmt, err := db.prepare("SELECT played FROM user_watch_progress WHERE proxy_user_id = ? AND virtual_item_id = ?")
	if err != nil {
		return false, false, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(proxyUserID, virtualItemID); err != nil {
		return false, false, err
	}
	hasRow, err := stmt.step()
	if err != nil {
		return false, false, err
	}
	if !hasRow {
		return false, false, nil
	}
	return stmt.columnInt(0) != 0, true, nil
}

// execProgressRow is the RecordProgress upsert. It must run inside the caller's
// transaction (the connection write lock is already held). allocateRevision writes
// the given revision and forces played = 1; otherwise played_revision is left as it
// was, so a metadata or position enrichment can never rewrite the decision order.
func execProgressRow(db *sqliteDB, p *WatchProgress, now, revision int64, allocateRevision bool) error {
	playedRevision := int64(0)
	if allocateRevision {
		playedRevision = revision
	}
	query := `
		INSERT INTO user_watch_progress (
			proxy_user_id, virtual_item_id, server_id, original_item_id,
			item_type, series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played, played_revision
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET
			position_ticks = excluded.position_ticks,
			runtime_ticks = CASE WHEN excluded.runtime_ticks > 0 THEN excluded.runtime_ticks ELSE runtime_ticks END,
			played = CASE WHEN excluded.played = 1 THEN 1 ELSE played END,
			is_favorite = CASE WHEN excluded.is_favorite = 1 THEN 1 ELSE is_favorite END,
			last_played = excluded.last_played,
			server_id = excluded.server_id,
			original_item_id = CASE WHEN excluded.original_item_id != '' THEN excluded.original_item_id ELSE original_item_id END,
			item_type = CASE WHEN excluded.item_type != '' THEN excluded.item_type ELSE item_type END,
			series_virtual_id = CASE WHEN excluded.series_virtual_id != '' THEN excluded.series_virtual_id ELSE series_virtual_id END,
			series_original_id = CASE WHEN excluded.series_original_id != '' THEN excluded.series_original_id
				WHEN server_id != excluded.server_id OR (excluded.original_item_id != '' AND original_item_id != excluded.original_item_id) THEN ''
				ELSE series_original_id END,
			series_name = CASE WHEN excluded.series_name != '' THEN excluded.series_name ELSE series_name END,
			parent_index_number = CASE WHEN excluded.parent_index_number > 0 THEN excluded.parent_index_number ELSE parent_index_number END,
			index_number = CASE WHEN excluded.index_number > 0 THEN excluded.index_number ELSE index_number END,
			name = CASE WHEN excluded.name != '' THEN excluded.name ELSE name END,
			production_year = CASE WHEN excluded.production_year > 0 THEN excluded.production_year ELSE production_year END,
			provider_tmdb = CASE WHEN excluded.provider_tmdb != '' THEN excluded.provider_tmdb ELSE provider_tmdb END,
			played_revision = CASE WHEN excluded.played_revision > 0 THEN excluded.played_revision ELSE played_revision END
	`
	return db.execParams(query,
		p.ProxyUserID, p.VirtualItemID, p.ServerID, p.OriginalItemID,
		p.ItemType, p.SeriesVirtualID, p.SeriesOriginalID, p.SeriesName,
		p.ParentIndexNumber, p.IndexNumber, p.Name, p.ProductionYear, p.ProviderTmdb,
		p.PositionTicks, p.RuntimeTicks, boolToInt(p.Played || allocateRevision), boolToInt(p.IsFavorite), now, playedRevision,
	)
}
