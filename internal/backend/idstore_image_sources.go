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

const sqliteInsertImageSource = `INSERT OR REPLACE INTO image_sources
	(virtual_id, image_type, tag, server_id, original_id) VALUES (?, ?, ?, ?, ?)`

// imageSourceRow is one persisted ownership hint; the in-memory map is keyed by
// virtualID|imageType|tag.
type imageSourceRow struct {
	virtualID  string
	imageType  string
	tag        string
	serverID   string
	originalID string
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
		PRIMARY KEY (virtual_id, image_type, tag)
	)`); err != nil {
		return err
	}
	if err := s.db.exec(`CREATE INDEX IF NOT EXISTS idx_image_sources_server ON image_sources(server_id)`); err != nil {
		return err
	}
	stmt, err := s.db.prepare(`SELECT virtual_id, image_type, tag, server_id, original_id FROM image_sources`)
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
			serverID: stmt.columnText(3), originalID: stmt.columnText(4),
		}
		s.imageSources[imageSourceKey(row.virtualID, row.imageType, row.tag)] = imageSourceEntry{
			ServerID: row.serverID, OriginalID: row.originalID,
		}
	}
}

// persistImageSource writes one hint. The caller must not hold the store lock
// when it can avoid it, but SetImageSource runs under the store lock so the
// documented store.mu → db.mu order is preserved.
func (s *IDStore) persistImageSource(row imageSourceRow) error {
	if s.db == nil || row.virtualID == "" || row.tag == "" || row.serverID == "" || row.originalID == "" {
		return nil
	}
	return s.db.writeParams(sqliteInsertImageSource, row.virtualID, row.imageType, row.tag, row.serverID, row.originalID)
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
