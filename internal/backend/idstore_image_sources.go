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
	"hash/fnv"
	"sort"
	"time"
)

const sqliteInsertImageSource = `INSERT OR REPLACE INTO image_sources
	(virtual_id, image_type, tag, server_id, original_id, updated_at) VALUES (?, ?, ?, ?, ?, ?)`

// An unchanged hint is re-persisted by a merge only after its refresh window,
// which is spread per key over [imageSourceRefresh-imageSourceRefreshSpread,
// imageSourceRefresh) so hints written by one cold build do not all come due
// on the same later request. The window stays well inside the TTL, so a hint
// that is still observed is never pruned. Virtual IDs can be minted
// indefinitely, so the eviction tick drops rows past the TTL and caps the
// table oldest first.
const (
	imageSourceRefresh       = 7 * 24 * time.Hour
	imageSourceRefreshSpread = 2 * 24 * time.Hour
	imageSourceTTL           = 30 * 24 * time.Hour
	imageSourceMaxEntries    = 200000
	displaySourceMaxEntries  = 100000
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
	query := `SELECT virtual_id, image_type, tag, server_id, original_id, updated_at FROM image_sources`
	if s.imageOrder != nil {
		query += fmt.Sprintf(" ORDER BY updated_at DESC,rowid DESC LIMIT %d", s.imageOrder.limit)
	}
	stmt, err := s.db.prepare(query)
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
		key := imageSourceKey(row.virtualID, row.imageType, row.tag)
		if s.imageOrder != nil {
			s.imageOrder.positions[key] = s.imageOrder.keys.PushFront(key)
		}
		s.imageSources[key] = imageSourceEntry{
			ServerID: row.serverID, OriginalID: row.originalID, UpdatedAt: time.UnixMilli(row.updatedAt),
			persisted: true,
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
	if s.db == nil {
		return nil
	}
	return s.db.writeParams(sqliteInsertImageSource, row.virtualID, row.imageType, row.tag, row.serverID, row.originalID, row.updatedAt)
}

func (s *IDStore) writeBatchImageSources(images map[string]imageSourceRow) error {
	if len(images) == 0 {
		return nil
	}
	stmt, err := s.db.prepare(sqliteInsertImageSource)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	for _, row := range images {
		if err := stmt.exec(row.virtualID, row.imageType, row.tag, row.serverID, row.originalID, row.updatedAt); err != nil {
			return err
		}
	}
	return nil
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
	if s.imageOrder != nil && s.db != nil {
		return s.pruneBoundedImagesLocked(now.Add(-ttl).UnixMilli(), maxEntries)
	}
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
		err := s.db.withWriteTx(func() error {
			stmt, err := s.db.prepare(`DELETE FROM image_sources WHERE virtual_id = ? AND image_type = ? AND tag = ?`)
			if err != nil {
				return err
			}
			defer stmt.finalize()
			for _, key := range stale {
				virtualID, imageType, tag := splitImageSourceKey(key)
				if err := stmt.exec(virtualID, imageType, tag); err != nil {
					return fmt.Errorf("prune image source %s: %w", tag, err)
				}
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	for _, key := range stale {
		s.removeImageLocked(key)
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
	err := s.persistImageSource(imageSourceRowNow(virtualID, imageType, tag, serverID, originalID, now))
	key := imageSourceKey(virtualID, imageType, tag)
	s.touchImageLocked(key)
	s.imageSources[key] = imageSourceEntry{
		ServerID: serverID, OriginalID: originalID, UpdatedAt: now, persisted: err == nil,
	}
	if err != nil && s.logger != nil {
		s.logger.Warnf("image source hint not persisted: %v", err)
	}
}

// SetImageSource updates the in-memory hint immediately and queues a disk write
// only when the current source needs to be persisted or refreshed.
func (b *idWriteBatch) SetImageSource(virtualID, imageType, tag, serverID, originalID string) {
	if virtualID == "" || tag == "" || serverID == "" || originalID == "" {
		return
	}
	s := b.store
	key := imageSourceKey(virtualID, imageType, tag)
	s.mu.RLock()
	entry := s.imageSources[key]
	fresh := entry.persisted && entry.freshFor(key, serverID, originalID, time.Now())
	s.mu.RUnlock()
	if fresh {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	entry = s.imageSources[key]
	if entry.freshFor(key, serverID, originalID, now) {
		if entry.persisted {
			return
		}
		// Another request may also be committing this hint. Reuse its timestamp
		// so either batch can persist it, with retries after a failed commit.
		now = entry.UpdatedAt
	} else {
		entry = imageSourceEntry{ServerID: serverID, OriginalID: originalID, UpdatedAt: now, persisted: s.db == nil}
		if s.imageSources == nil {
			s.imageSources = map[string]imageSourceEntry{}
		}
		s.touchImageLocked(key)
		s.imageSources[key] = entry
	}
	if s.db == nil || b.pageScoped {
		return
	}
	row := imageSourceRowNow(virtualID, imageType, tag, serverID, originalID, now)
	b.mu.Lock()
	if !b.closed {
		if b.images == nil {
			b.images = make(map[string]imageSourceRow)
		}
		b.images[key] = row
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	if err := s.persistImageSource(row); err != nil {
		if s.logger != nil {
			s.logger.Warnf("image source hint not persisted: %v", err)
		}
		return
	}
	entry.persisted = true
	s.imageSources[key] = entry
}

func (entry imageSourceEntry) freshFor(key, serverID, originalID string, now time.Time) bool {
	return entry.ServerID == serverID && entry.OriginalID == originalID && now.Sub(entry.UpdatedAt) < imageSourceRefreshWindow(key)
}

// imageSourceRefreshWindow is the key's stable refresh window.
func imageSourceRefreshWindow(key string) time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return imageSourceRefresh - time.Duration(h.Sum32()%uint32(imageSourceRefreshSpread/time.Minute))*time.Minute
}

// isSolePhysicalCopy reports whether the (serverID, originalID) copy is the
// primary of virtualID and it has no other physical instance: the image handler
// then treats that copy as the owner of every advertised tag without a hint.
func (s *IDStore) isSolePhysicalCopy(virtualID, serverID, originalID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.virtualToOriginal[virtualID]
	return ok && len(entry.others) == 0 && s.serverIDLocked(entry.server) == serverID && entry.OriginalID == originalID
}

// imageHintConflicts reports whether a recorded hint for the tag names an owner
// other than (serverID, originalID), so it must be overwritten.
func (s *IDStore) imageHintConflicts(virtualID, imageType, tag, serverID, originalID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.imageSources[imageSourceKey(virtualID, imageType, tag)]
	return ok && (entry.ServerID != serverID || entry.OriginalID != originalID)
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
	s.setDisplaySourceLocked(virtualID, AdditionalInstance{ServerID: serverID, OriginalID: originalID})
}

func (s *IDStore) setDisplaySources(sources map[string]AdditionalInstance) {
	if len(sources) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, source := range sources {
		s.setDisplaySourceLocked(id, source)
	}
}

// setDisplaySourceLocked records a display-source hint in the current
// generation. Keys are kept disjoint across displaySources and
// displaySourcesPrev, and the current generation rotates once it reaches half
// the limit so the combined count never exceeds the configured cap.
func (s *IDStore) setDisplaySourceLocked(id string, source AdditionalInstance) {
	if s.displaySources == nil {
		s.displaySources = make(map[string]AdditionalInstance)
	}
	if _, ok := s.displaySources[id]; ok {
		s.displaySources[id] = source
		return
	}
	delete(s.displaySourcesPrev, id)
	limit := s.displayLimit
	if limit <= 0 {
		limit = displaySourceMaxEntries
	}
	if limit == 1 {
		if len(s.displaySources) >= 1 {
			s.displaySources = make(map[string]AdditionalInstance)
		}
		s.displaySourcesPrev = nil
	} else if len(s.displaySources) >= limit/2 {
		s.displaySourcesPrev = s.displaySources
		s.displaySources = make(map[string]AdditionalInstance)
	}
	s.displaySources[id] = source
}

func (s *IDStore) deleteDisplaySourceLocked(id string) {
	delete(s.displaySources, id)
	delete(s.displaySourcesPrev, id)
}

func (s *IDStore) deleteDisplaySourcesForServerLocked(serverID string, removedVirtualIDs map[string]bool) {
	for virtualID, source := range s.displaySources {
		if source.ServerID == serverID || removedVirtualIDs[virtualID] {
			delete(s.displaySources, virtualID)
		}
	}
	for virtualID, source := range s.displaySourcesPrev {
		if source.ServerID == serverID || removedVirtualIDs[virtualID] {
			delete(s.displaySourcesPrev, virtualID)
		}
	}
}

func (s *IDStore) displaySourceCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.displaySources) + len(s.displaySourcesPrev)
}

// ResolveDisplaySource returns the recorded display-winning instance for a
// virtual item, if one has been recorded by a merge. Hot hits in the current
// generation take only the read lock; a hit in the older generation promotes
// the entry once so active items survive the next rotation.
func (s *IDStore) ResolveDisplaySource(virtualID string) (AdditionalInstance, bool) {
	s.mu.RLock()
	if entry, ok := s.displaySources[virtualID]; ok {
		s.mu.RUnlock()
		return entry, true
	}
	entry, ok := s.displaySourcesPrev[virtualID]
	s.mu.RUnlock()
	if !ok {
		return AdditionalInstance{}, false
	}
	s.mu.Lock()
	if _, hot := s.displaySources[virtualID]; !hot {
		if current, stillPrev := s.displaySourcesPrev[virtualID]; stillPrev {
			s.setDisplaySourceLocked(virtualID, current)
		}
	}
	s.mu.Unlock()
	return entry, true
}
