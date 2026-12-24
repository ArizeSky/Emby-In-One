package backend

// Read unfurled resume candidates: the App owns verified alias grouping and
// played-state reconciliation before applying the final pagination window.
//
// HideFromResume is deliberately not a WHERE clause here. The decision is a
// per-viewer item preference stored across the alias family, and the raw resume
// history must keep its rows (a hidden item that is played later still updates
// its original position). handleLocalResume filters the returned page through
// localResumePageState before the seenItem/seenSeries fold.
func (ws *WatchStore) GetResumeCandidatePage(userID string, limit, offset int) ([]WatchProgress, error) {
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	return ws.queryProgress(userID, `SELECT virtual_item_id, server_id, original_item_id, item_type,
		series_virtual_id, series_original_id, series_name, parent_index_number, index_number,
		name, production_year, provider_tmdb, position_ticks, runtime_ticks, played, is_favorite, last_played
		FROM user_watch_progress WHERE proxy_user_id = ? AND position_ticks > 0 AND played = 0
		ORDER BY last_played DESC, virtual_item_id LIMIT ? OFFSET ?`, userID, limit, offset)
}
