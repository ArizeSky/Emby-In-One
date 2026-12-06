// Image-source hint persistence (review 02/T-3).
//
// The merged DTO can borrow a sibling's poster tag while keeping the virtual item
// id, so the image handler needs to know which physical copy owns one tag. That
// hint used to live only in memory: after a restart, or for any entry whose merge
// never ran in this process, the owner was unknown, conditional requests could
// never be forwarded and the handler had to declare a cache policy it could not
// honour. Hints are not security boundaries (authorization is checked separately),
// but they are what makes validators and caching possible, so persist them.
package backend

import (
	"fmt"
	"sort"
	"time"
)

const sqliteInsertImageSource = `INSERT OR REPLACE INTO image_sources
	(virtual_id, image_type, tag, server_id, original_id, updated_at) VALUES (?, ?, ?, ?, ?, ?)`

// Hint rows are refreshed on every successful merge/negotiation. Virtual ids can
// be minted indefinitely, so the table needs a bound: rows older than the TTL are
// dropped by the eviction tick, and the table is capped (oldest first). A dropped
// hint is not a correctness loss, only a lost cache/validator optimisation.
const (
	imageSourceTTL        = 30 * 24 * time.Hour
	imageSourceMaxEntries = 200000
)

// imageSourceRow is one persisted ownership hint; the in-memory map is keyed by
// virtualID|imageType|tag.
type imageSourceRow struct {
	virtualID  string
	imageType  string
	tag        string
	serverID   string
	originalID string
	updatedAt  int64 // unix milliseconds
}

// loadImageSources restores the hints written by a previous process. A failure
// is a startup error: running with a silently empty hint map is exactly the
// degraded cache behaviour this table exists to avoid.
func (s *IDStore) loadImageSources() error {
	s.imageSources = map[string]imageSourceEntry{}
	if s.db == nil {
		return nil
	}
	if err := s.db.exec(`CREATE TABLE IF NOT EXISTS image_sources (
		virtual_id TEXT NOT NULL,
		image_type TEXT NOT NULL,
		tag TEXT NOT NULL,
		server_id TEXT NOT NULL,
		original_id TEXT NOT NULL,
		updated_at INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (virtual_id, image_type, tag)
	)`); err != nil {
		return err
	}
	// A database written before the TTL column existed still has usable hints;
	// add the column (default 0 makes those rows immediately prunable) instead of
	// recreating the table.
	hasUpdatedAt, err := tableHasColumn(s.db, "image_sources", "updated_at")
	if err != nil {
		return err
	}
	if !hasUpdatedAt {
		if err := s.db.exec(`ALTER TABLE image_sources ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if err := s.db.exec(`CREATE INDEX IF NOT EXISTS idx_image_sources_server ON image_sources(server_id)`); err != nil {
		return err
	}
	stmt, err := s.db.prepare(`SELECT virtual_id, image_type, tag, server_id, original_id, updated_at FROM image_sources`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			return nil
		}
		row := imageSourceRow{
			virtualID: stmt.columnText(0), imageType: stmt.columnText(1), tag: stmt.columnText(2),
			serverID: stmt.columnText(3), originalID: stmt.columnText(4), updatedAt: stmt.columnInt64(5),
		}
		s.imageSources[imageSourceKey(row.virtualID, row.imageType, row.tag)] = imageSourceEntry{
			ServerID: row.serverID, OriginalID: row.originalID, UpdatedAt: time.UnixMilli(row.updatedAt),
		}
	}
}

func imageSourceRowNow(virtualID, imageType, tag, serverID, originalID string, now time.Time) imageSourceRow {
	return imageSourceRow{
		virtualID: virtualID, imageType: imageType, tag: tag, serverID: serverID,
		originalID: originalID, updatedAt: now.UnixMilli(),
	}
}

// persistImageSource writes one hint. SetImageSource runs under the store lock so
// the documented store.mu → db.mu order is preserved.
func (s *IDStore) persistImageSource(row imageSourceRow) error {
	if s.db == nil || row.virtualID == "" || row.tag == "" || row.serverID == "" || row.originalID == "" {
		return nil
	}
	return s.db.writeParams(sqliteInsertImageSource, row.virtualID, row.imageType, row.tag, row.serverID, row.originalID, row.updatedAt)
}

// deleteImageSourcesForServer drops every durable hint of a removed upstream.
// The caller already holds the connection write lock inside RemoveByServerID's
// transaction.
func (s *IDStore) deleteImageSourcesForServer(serverID string) error {
	if s.db == nil || serverID == "" {
		return nil
	}
	return s.db.execParams(`DELETE FROM image_sources WHERE server_id = ?`, serverID)
}

// PruneImageSources bounds the durable hint table and its in-memory mirror: rows
// older than ttl are removed first, then the oldest rows above maxEntries. It
// returns how many hints were dropped. Hints are an optimisation, so a pruning
// error is reported to the caller and leaves the memory mirror intact for this
// process.
func (s *IDStore) PruneImageSources(now time.Time, ttl time.Duration, maxEntries int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.imageSources) == 0 {
		return 0, nil
	}
	cutoff := now.Add(-ttl).UnixMilli()
	stale := make([]string, 0)
	remaining := make([]imageSourceRow, 0, len(s.imageSources))
	for key, entry := range s.imageSources {
		virtualID, imageType, tag := splitImageSourceKey(key)
		row := imageSourceRow{virtualID: virtualID, imageType: imageType, tag: tag,
			serverID: entry.ServerID, originalID: entry.OriginalID, updatedAt: entry.UpdatedAt.UnixMilli()}
		if entry.UpdatedAt.IsZero() || entry.UpdatedAt.UnixMilli() < cutoff {
			stale = append(stale, key)
			continue
		}
		remaining = append(remaining, row)
	}
	if maxEntries > 0 && len(remaining) > maxEntries {
		// Drop the oldest hints first; the order is stable enough (millisecond
		// timestamps) and only decides an optimisation trade-off.
		sort.Slice(remaining, func(i, j int) bool { return remaining[i].updatedAt < remaining[j].updatedAt })
		overflow := remaining[:len(remaining)-maxEntries]
		for _, row := range overflow {
			stale = append(stale, imageSourceKey(row.virtualID, row.imageType, row.tag))
		}
	}
	if len(stale) == 0 {
		return 0, nil
	}
	if s.db != nil {
		staleSet := make(map[string]bool, len(stale))
		for _, key := range stale {
			staleSet[key] = true
		}
		rows := make([]imageSourceRow, 0, len(stale))
		for key := range staleSet {
			virtualID, imageType, tag := splitImageSourceKey(key)
			rows = append(rows, imageSourceRow{virtualID: virtualID, imageType: imageType, tag: tag})
		}
		err := s.db.withWriteTx(func() error {
			for _, row := range rows {
				if err := s.db.execParams(`DELETE FROM image_sources WHERE virtual_id = ? AND image_type = ? AND tag = ?`,
					row.virtualID, row.imageType, row.tag); err != nil {
					return fmt.Errorf("prune image source %s: %w", row.tag, err)
				}
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	for _, key := range stale {
		delete(s.imageSources, key)
	}
	return len(stale), nil
}

// splitImageSourceKey reverses imageSourceKey.
func splitImageSourceKey(key string) (virtualID, imageType, tag string) {
	first := -1
	for i := 0; i < len(key); i++ {
		if key[i] == '|' {
			first = i
			break
		}
	}
	if first < 0 {
		return key, "", ""
	}
	rest := key[first+1:]
	second := -1
	for i := 0; i < len(rest); i++ {
		if rest[i] == '|' {
			second = i
			break
		}
	}
	if second < 0 {
		return key[:first], rest, ""
	}
	return key[:first], rest[:second], rest[second+1:]
}
