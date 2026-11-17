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
}

// WatchStore manages per-user watch history in SQLite.
type WatchStore struct {
	db *sqliteDB
	// mu serializes access to the connection; readers take RLock so page requests
	// for different users do not queue behind each other.
	mu     sync.RWMutex
	logger *Logger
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
			PRIMARY KEY (proxy_user_id, virtual_item_id)
		);
		CREATE INDEX IF NOT EXISTS idx_watch_user ON user_watch_progress(proxy_user_id);
		CREATE INDEX IF NOT EXISTS idx_watch_user_series ON user_watch_progress(proxy_user_id, series_name);
	`); err != nil {
		return nil, fmt.Errorf("watch store schema: %w", err)
	}

	// Migrate dirty data: mark items as played if they were watched >= 90%
	if err := db.exec(`
		UPDATE user_watch_progress
		SET played = 1
		WHERE position_ticks > 0
		  AND runtime_ticks > 0
		  AND played = 0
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
func (ws *WatchStore) RecordProgress(p *WatchProgress) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	now := time.Now().UnixMilli()
	return ws.db.writeParams(`
		INSERT INTO user_watch_progress (
			proxy_user_id, virtual_item_id, server_id, original_item_id,
			item_type, series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
			provider_tmdb = CASE WHEN excluded.provider_tmdb != '' THEN excluded.provider_tmdb ELSE provider_tmdb END
	`,
		p.ProxyUserID, p.VirtualItemID, p.ServerID, p.OriginalItemID,
		p.ItemType, p.SeriesVirtualID, p.SeriesOriginalID, p.SeriesName,
		p.ParentIndexNumber, p.IndexNumber, p.Name, p.ProductionYear, p.ProviderTmdb,
		p.PositionTicks, p.RuntimeTicks, boolToInt(p.Played), boolToInt(p.IsFavorite), now,
	)
}

// UpdatePosition updates only the position (and optionally runtime) for an existing record.
func (ws *WatchStore) UpdatePosition(proxyUserID, virtualItemID string, positionTicks, runtimeTicks int64) error {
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

// MarkPlayed sets the played status for a user+item.
func (ws *WatchStore) MarkPlayed(proxyUserID, virtualItemID string, played bool) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.db.writeParams(`
		INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, played, last_played)
		VALUES (?, ?, '', ?, ?)
		ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET played = excluded.played
	`, proxyUserID, virtualItemID, boolToInt(played), time.Now().UnixMilli())
}

// SetFavorite sets the favorite status for a user+item.
func (ws *WatchStore) SetFavorite(proxyUserID, virtualItemID string, favorite bool) error {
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
	rows, err := ws.queryProgress(proxyUserID, `
 		SELECT virtual_item_id, server_id, original_item_id, item_type,
 			series_virtual_id, series_original_id, series_name,
 			parent_index_number, index_number, name, production_year, provider_tmdb,
 			position_ticks, runtime_ticks, played, is_favorite, last_played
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

// DeleteUser removes all watch data for a proxy user.
func (ws *WatchStore) DeleteUser(proxyUserID string) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.db.writeParams(`DELETE FROM user_watch_progress WHERE proxy_user_id = ?`, proxyUserID)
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
		rows, err = ws.scanRows(proxyUserID, stmt)
		return err
	})
	return rows, err
}

func (ws *WatchStore) scanRows(proxyUserID string, stmt *sqliteStmt) ([]WatchProgress, error) {
	var results []WatchProgress
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			break
		}
		results = append(results, WatchProgress{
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
		})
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
		rows, err := ws.queryProgress(proxyUserID, `
			SELECT virtual_item_id, server_id, original_item_id, item_type,
				series_virtual_id, series_original_id, series_name,
				parent_index_number, index_number, name, production_year, provider_tmdb,
				position_ticks, runtime_ticks, played, is_favorite, last_played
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
