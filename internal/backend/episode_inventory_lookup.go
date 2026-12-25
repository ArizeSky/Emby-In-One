package backend

import "encoding/json"

// freshEpisodes is a positive lookup for detail discovery. Read the head and
// its generation together, as snapshot does, but avoid loading and decoding a
// whole series' metadata to find one coordinate. Missing, stale and unreadable
// inventories all leave the caller's provider search enabled.
func (s *episodeInventoryStore) freshEpisodes(key episodeInventoryKey, season, episode int) []episodeInventoryEntry {
	if s == nil || s.db == nil || !key.valid() || season < 0 || episode < 0 {
		return nil
	}
	s.beginUse(key)
	defer s.endUse(key)
	var entries []episodeInventoryEntry
	var metadata []string
	err := s.db.withReadLock(func() error {
		head, found, err := s.loadHead(key)
		if err != nil || !found || !head.freshAt(s.clock()) {
			return err
		}
		stmt, err := s.db.prepare(`
			SELECT episode_original_id, metadata_json FROM episode_inventory_entries
			WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?
			  AND generation = ? AND season_number = ? AND episode_number = ?
			ORDER BY episode_original_id
		`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(key.ServerID, key.SeriesOriginalID, key.ViewHash, head.ActiveGeneration, season, episode); err != nil {
			return err
		}
		for {
			row, err := stmt.step()
			if err != nil || !row {
				return err
			}
			entries = append(entries, episodeInventoryEntry{EpisodeOriginalID: stmt.columnText(0)})
			metadata = append(metadata, stmt.columnText(1))
		}
	})
	if err != nil {
		return nil
	}
	for i, raw := range metadata {
		if json.Unmarshal([]byte(raw), &entries[i].Metadata) != nil {
			return nil
		}
	}
	return entries
}
