package backend

// freshEpisodeIDs is a positive lookup for detail discovery. Read the head and
// its generation together, as snapshot does, but avoid loading and decoding a
// whole series' metadata to find one coordinate. Missing, stale and unreadable
// inventories all leave the caller's provider search enabled.
func (s *episodeInventoryStore) freshEpisodeIDs(key episodeInventoryKey, season, episode int) []string {
	if s == nil || s.db == nil || !key.valid() || season < 0 || episode < 0 {
		return nil
	}
	s.beginUse(key)
	defer s.endUse(key)
	var ids []string
	err := s.db.withReadLock(func() error {
		head, found, err := s.loadHead(key)
		if err != nil || !found || !head.freshAt(s.clock()) {
			return err
		}
		stmt, err := s.db.prepare(`
			SELECT episode_original_id FROM episode_inventory_entries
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
			ids = append(ids, stmt.columnText(0))
		}
	})
	if err != nil {
		return nil
	}
	return ids
}
