package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	errIDRebuildStateInvalidPlan = errors.New("ID rebuild state: invalid rekey plan")
	errIDRebuildStateUnmapped    = errors.New("ID rebuild state: stable item is unmapped")
	errIDRebuildStateConflict    = errors.New("ID rebuild state: rekey conflict")
)

// idRebuildStateMapping describes one physical copy before and after an ID
// rebuild. Multiple rows may name the same OldVirtualID: every physical copy
// of one virtual item must point at the same NewVirtualID.
type idRebuildStateMapping struct {
	OldVirtualID string
	ServerID     string
	OriginalID   string
	NewVirtualID string
	Primary      bool // 1:1 virtual ownership row
	PhysicalOnly bool // only contributes a fallback physical target
}

type idRebuildStateRekeyResult struct {
	WatchProgress         int64
	ItemPreferences       int64
	LocalMediaListEntries int64
	EpisodeInventory      int64
	ClientPreferences     int64
}

type idRebuildPhysicalKey struct {
	ServerID   string
	OriginalID string
}

type idRebuildWatchRow struct {
	ProxyUserID     string
	VirtualItemID   string
	ServerID        string
	OriginalItemID  string
	SeriesVirtualID string
	SeriesOriginal  string
}

type idRebuildPreferenceRow struct {
	ProxyUserID   string
	VirtualItemID string
}

type idRebuildListEntryRow struct {
	EntryID       string
	ItemVirtualID string
}

type idRebuildInventoryRow struct {
	ServerID          string
	SeriesOriginalID  string
	SourceViewHash    string
	Generation        int64
	EpisodeOriginalID string
	VirtualItemID     string
}

// rekeyPersistentIDState atomically changes persisted virtual references in
// user_watch_progress (item and series), user_item_preferences,
// local_media_list_entries and episode_inventory_entries. image_sources and
// id_resource_parents are rebuild-owned derived caches and are intentionally
// not rekeyed here because RebuildDatabase clears them. The caller builds
// mappings while the old ID registry is still available, then supplies the
// newly minted IDs. The helper never consults the IDStore or calls a resolver
// while SQLite is locked, so it can also be used by RebuildDatabase while that
// method holds both store locks.
func rekeyPersistentIDState(db *sqliteDB, mappings []idRebuildStateMapping) (*idRebuildStateRekeyResult, error) {
	if db == nil {
		return nil, errors.New("ID rebuild state: database is nil")
	}
	var result *idRebuildStateRekeyResult
	err := db.withWriteTx(func() error {
		var err error
		result, err = rekeyPersistentIDStateInTransaction(db, mappings)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// rekeyPersistentIDStateInTransaction is the integration seam for
// RebuildDatabase. It requires db.mu to be held and an active write transaction;
// the savepoint keeps every earlier table update rollback-safe if a later table
// is malformed or rejects an update.
func rekeyPersistentIDStateInTransaction(db *sqliteDB, mappings []idRebuildStateMapping) (*idRebuildStateRekeyResult, error) {
	return rekeyPersistentIDStateInTransactionWithOptions(db, mappings, false)
}

func rekeyPersistentIDStateInTransactionWithOptions(db *sqliteDB, mappings []idRebuildStateMapping, tolerant bool) (*idRebuildStateRekeyResult, error) {
	if db == nil {
		return nil, errors.New("ID rebuild state: database is nil")
	}
	if err := db.exec("SAVEPOINT id_rebuild_state_rekey"); err != nil {
		return nil, err
	}
	result, err := rekeyPersistentIDStateWithoutSavepoint(db, mappings, tolerant)
	if err != nil {
		rollbackErr := db.exec("ROLLBACK TO SAVEPOINT id_rebuild_state_rekey")
		releaseErr := db.exec("RELEASE SAVEPOINT id_rebuild_state_rekey")
		return nil, errors.Join(err, rollbackErr, releaseErr)
	}
	if err := db.exec("RELEASE SAVEPOINT id_rebuild_state_rekey"); err != nil {
		releaseErr := err
		rollbackErr := db.exec("ROLLBACK TO SAVEPOINT id_rebuild_state_rekey")
		cleanupErr := db.exec("RELEASE SAVEPOINT id_rebuild_state_rekey")
		return nil, errors.Join(releaseErr, rollbackErr, cleanupErr)
	}
	return result, nil
}

func rekeyPersistentIDStateWithoutSavepoint(db *sqliteDB, mappings []idRebuildStateMapping, tolerant bool) (*idRebuildStateRekeyResult, error) {
	physical, virtual, err := indexIDRebuildStateMappings(mappings)
	if err != nil {
		return nil, err
	}
	result := &idRebuildStateRekeyResult{}
	usedTemps := make(map[string]struct{})
	if err := rekeyWatchProgress(db, physical, virtual, usedTemps, tolerant, result); err != nil {
		return nil, err
	}
	if err := rekeyItemPreferences(db, virtual, usedTemps, tolerant, result); err != nil {
		return nil, err
	}
	if err := rekeyLocalMediaListEntries(db, virtual, usedTemps, tolerant, result); err != nil {
		return nil, err
	}
	if err := rekeyEpisodeInventory(db, physical, virtual, usedTemps, tolerant, result); err != nil {
		return nil, err
	}
	if tolerant {
		if err := rekeyClientPreferences(db, virtual, usedTemps, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func indexIDRebuildStateMappings(mappings []idRebuildStateMapping) (map[idRebuildPhysicalKey]string, map[string]string, error) {
	physical := make(map[idRebuildPhysicalKey]string, len(mappings))
	primaryOwners := make(map[idRebuildPhysicalKey]bool)
	virtual := make(map[string]string, len(mappings))
	for _, mapping := range mappings {
		if mapping.OldVirtualID == "" || mapping.OriginalID == "" || mapping.NewVirtualID == "" {
			return nil, nil, fmt.Errorf("%w: all IDs and original keys are required", errIDRebuildStateInvalidPlan)
		}
		key := idRebuildPhysicalKey{ServerID: mapping.ServerID, OriginalID: mapping.OriginalID}
		if mapping.PhysicalOnly {
			if _, ok := physical[key]; !ok {
				physical[key] = mapping.NewVirtualID
			}
			continue
		}
		if previous, ok := virtual[mapping.OldVirtualID]; ok && previous != mapping.NewVirtualID {
			return nil, nil, fmt.Errorf("%w: virtual ID %s maps to both %s and %s", errIDRebuildStateConflict, mapping.OldVirtualID, previous, mapping.NewVirtualID)
		}
		virtual[mapping.OldVirtualID] = mapping.NewVirtualID
		if _, exists := physical[key]; !exists || (mapping.Primary && !primaryOwners[key]) {
			physical[key] = mapping.NewVirtualID
			if mapping.Primary {
				primaryOwners[key] = true
			}
		}
	}
	return physical, virtual, nil
}

func resolveIDRebuildTarget(physical map[idRebuildPhysicalKey]string, virtual map[string]string, serverID, originalID, oldVirtualID string) (string, bool) {
	if oldVirtualID != "" {
		if t, found := virtual[oldVirtualID]; found {
			return t, true
		}
	}
	if originalID != "" {
		if t, found := physical[idRebuildPhysicalKey{ServerID: serverID, OriginalID: originalID}]; found {
			return t, true
		}
	}
	return "", false
}

func stableIDRebuildTarget(physical map[idRebuildPhysicalKey]string, virtual map[string]string, serverID, originalID, oldVirtualID string) (string, error) {
	if target, ok := resolveIDRebuildTarget(physical, virtual, serverID, originalID, oldVirtualID); ok {
		return target, nil
	}
	return "", fmt.Errorf("%w: %s@%s (virtual %s)", errIDRebuildStateUnmapped, originalID, serverID, oldVirtualID)
}

func tableExistsInRebuild(db *sqliteDB, table string) (bool, error) {
	return tableExists(db, table)
}

type ownerPlan struct {
	oldID string
	newID string
	extra []string
}

func rekeyWatchProgress(db *sqliteDB, physical map[idRebuildPhysicalKey]string, virtual map[string]string, usedTemps map[string]struct{}, tolerant bool, result *idRebuildStateRekeyResult) error {
	exists, err := tableExistsInRebuild(db, "user_watch_progress")
	if err != nil || !exists {
		return err
	}
	stmt, err := db.prepare(`SELECT proxy_user_id, virtual_item_id, server_id, original_item_id, series_virtual_id, series_original_id FROM user_watch_progress`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	type rowData struct{ user, vid, server, orig, svid, sorig string }
	byUser := make(map[string][]rowData)
	var users []string
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			break
		}
		r := rowData{stmt.columnText(0), stmt.columnText(1), stmt.columnText(2), stmt.columnText(3), stmt.columnText(4), stmt.columnText(5)}
		if _, seen := byUser[r.user]; !seen {
			users = append(users, r.user)
		}
		byUser[r.user] = append(byUser[r.user], r)
	}
	sort.Strings(users)
	for _, user := range users {
		var plans []ownerPlan
		for _, r := range byUser[user] {
			item, ok := resolveIDRebuildTarget(physical, virtual, r.server, r.orig, r.vid)
			if !ok {
				if tolerant {
					continue
				}
				_, err := stableIDRebuildTarget(physical, virtual, r.server, r.orig, r.vid)
				return err
			}
			series := r.svid
			if series != "" {
				if s, sok := resolveIDRebuildTarget(physical, virtual, r.server, r.sorig, r.svid); sok {
					series = s
				} else if !tolerant {
					_, err := stableIDRebuildTarget(physical, virtual, r.server, r.sorig, r.svid)
					return err
				} else {
					series = ""
				}
			}
			plans = append(plans, ownerPlan{oldID: r.vid, newID: item, extra: []string{series}})
		}
		if err := execOwnerRekey(db, "user_watch_progress", user, plans, true, tolerant, usedTemps, &result.WatchProgress); err != nil {
			return err
		}
	}
	return nil
}

func rekeyItemPreferences(db *sqliteDB, virtual map[string]string, usedTemps map[string]struct{}, tolerant bool, result *idRebuildStateRekeyResult) error {
	exists, err := tableExistsInRebuild(db, "user_item_preferences")
	if err != nil || !exists {
		return err
	}
	stmt, err := db.prepare(`SELECT proxy_user_id, virtual_item_id FROM user_item_preferences`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	byUser := make(map[string][]string)
	var users []string
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			break
		}
		u, v := stmt.columnText(0), stmt.columnText(1)
		if _, seen := byUser[u]; !seen {
			users = append(users, u)
		}
		byUser[u] = append(byUser[u], v)
	}
	sort.Strings(users)
	for _, user := range users {
		var plans []ownerPlan
		for _, vid := range byUser[user] {
			item, ok := resolveIDRebuildTarget(nil, virtual, "", "", vid)
			if !ok {
				if tolerant {
					continue
				}
				_, err := stableIDRebuildTarget(nil, virtual, "", "", vid)
				return err
			}
			plans = append(plans, ownerPlan{oldID: vid, newID: item})
		}
		if err := execOwnerRekey(db, "user_item_preferences", user, plans, false, tolerant, usedTemps, &result.ItemPreferences); err != nil {
			return err
		}
	}
	return nil
}

func execOwnerRekey(db *sqliteDB, table, user string, plans []ownerPlan, isWatch bool, tolerant bool, usedTemps map[string]struct{}, count *int64) error {
	if len(plans) == 0 {
		return nil
	}
	// Resolve equal-revision conflicts deterministically: an existing destination
	// row wins ties, and when several rows move to an empty destination the
	// lexicographically first source virtual ID is inserted first and wins.
	sort.SliceStable(plans, func(i, j int) bool {
		if plans[i].oldID != plans[j].oldID {
			return plans[i].oldID < plans[j].oldID
		}
		return plans[i].newID < plans[j].newID
	})
	existingRows, err := queryOwnerExistingIDs(db, table, user)
	if err != nil {
		return err
	}
	destOwner := make(map[string]string)
	for _, p := range plans {
		if prev, ok := destOwner[p.newID]; ok && prev != p.oldID && !tolerant {
			return fmt.Errorf("%w: %s for user would share virtual ID %s", errIDRebuildStateConflict, table, p.newID)
		}
		destOwner[p.newID] = p.oldID
	}
	if !tolerant {
		movingAway := make(map[string]bool)
		for _, p := range plans {
			if p.newID != p.oldID {
				movingAway[p.oldID] = true
			}
		}
		for _, p := range plans {
			if existingRows[p.newID] && !movingAway[p.newID] {
				return fmt.Errorf("%w: %s for user would share virtual ID %s", errIDRebuildStateConflict, table, p.newID)
			}
		}
	}

	type movedRow struct {
		temp, newID string
		extra       []string
	}
	// Only rows with newID != oldID move via temp. Before moving a row to dest D,
	// we merge into D using SQL UPDATE/UPSERT from a temp snapshot so ALL column
	// values (metadata, series, ticks, revisions) are preserved without deletion loss.
	var moved []movedRow
	seq := 0
	for _, p := range plans {
		if p.newID == p.oldID {
			if isWatch && len(p.extra) > 0 {
				if err := db.execParams(`UPDATE user_watch_progress SET series_virtual_id = ? WHERE proxy_user_id = ? AND virtual_item_id = ?`, p.extra[0], user, p.oldID); err != nil {
					return err
				}
			}
			continue
		}
		seq++
		temp := newIDRebuildTemporaryID(usedTemps, fmt.Sprintf("%s:%d:%s", user, seq, p.oldID))
		if err := db.execParams(`UPDATE `+table+` SET virtual_item_id = ? WHERE proxy_user_id = ? AND virtual_item_id = ?`, temp, user, p.oldID); err != nil {
			return err
		}
		moved = append(moved, movedRow{temp: temp, newID: p.newID, extra: p.extra})
	}

	// Now apply each moved row to its destination D. If D is currently occupied
	// (either an untouched original row at D, or an already-placed row), merge into
	// D from temp T via INSERT ... SELECT ... ON CONFLICT DO UPDATE, then delete T.
	for _, m := range moved {
		if !isWatch {
			// user_item_preferences: merge hide flags with max/OR
			err = db.execParams(`
				INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision)
				SELECT proxy_user_id, ?, hide_from_resume, hide_revision FROM user_item_preferences
				WHERE proxy_user_id = ? AND virtual_item_id = ?
				ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET
					hide_from_resume = CASE
						WHEN excluded.hide_revision > user_item_preferences.hide_revision THEN excluded.hide_from_resume
						WHEN excluded.hide_revision < user_item_preferences.hide_revision THEN user_item_preferences.hide_from_resume
						WHEN excluded.hide_revision = 0 THEN MAX(user_item_preferences.hide_from_resume, excluded.hide_from_resume)
						ELSE user_item_preferences.hide_from_resume END,
					hide_revision = MAX(user_item_preferences.hide_revision, excluded.hide_revision)`,
				m.newID, user, m.temp)
			if err != nil {
				return err
			}
			if err := db.execParams(`DELETE FROM user_item_preferences WHERE proxy_user_id = ? AND virtual_item_id = ?`, user, m.temp); err != nil {
				return err
			}
		} else {
			series := ""
			if len(m.extra) > 0 {
				series = m.extra[0]
			}
			err = db.execParams(`
				INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id, series_name, parent_index_number, index_number, name, production_year, provider_tmdb, position_ticks, runtime_ticks, played, is_favorite, last_played, played_revision)
				SELECT proxy_user_id, ?, server_id, original_item_id, item_type, ?, series_original_id, series_name, parent_index_number, index_number, name, production_year, provider_tmdb, position_ticks, runtime_ticks, played, is_favorite, last_played, played_revision
				FROM user_watch_progress WHERE proxy_user_id = ? AND virtual_item_id = ?
				ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET
					position_ticks = MAX(user_watch_progress.position_ticks, excluded.position_ticks),
					runtime_ticks = MAX(user_watch_progress.runtime_ticks, excluded.runtime_ticks),
					played = CASE
						WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.played
						WHEN excluded.played_revision < user_watch_progress.played_revision THEN user_watch_progress.played
						WHEN excluded.played_revision = 0 THEN MAX(user_watch_progress.played, excluded.played)
						ELSE user_watch_progress.played END,
					is_favorite = MAX(user_watch_progress.is_favorite, excluded.is_favorite),
					last_played = MAX(user_watch_progress.last_played, excluded.last_played),
					played_revision = MAX(user_watch_progress.played_revision, excluded.played_revision),
					server_id = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.server_id ELSE user_watch_progress.server_id END,
					original_item_id = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.original_item_id ELSE user_watch_progress.original_item_id END,
					item_type = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.item_type ELSE user_watch_progress.item_type END,
					series_virtual_id = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.series_virtual_id ELSE user_watch_progress.series_virtual_id END,
					series_original_id = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.series_original_id ELSE user_watch_progress.series_original_id END,
					series_name = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.series_name ELSE user_watch_progress.series_name END,
					parent_index_number = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.parent_index_number ELSE user_watch_progress.parent_index_number END,
					index_number = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.index_number ELSE user_watch_progress.index_number END,
					name = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.name ELSE user_watch_progress.name END,
					production_year = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.production_year ELSE user_watch_progress.production_year END,
					provider_tmdb = CASE WHEN excluded.played_revision > user_watch_progress.played_revision THEN excluded.provider_tmdb ELSE user_watch_progress.provider_tmdb END`,
				m.newID, series, user, m.temp)
			if err != nil {
				return err
			}
			if err := db.execParams(`DELETE FROM user_watch_progress WHERE proxy_user_id = ? AND virtual_item_id = ?`, user, m.temp); err != nil {
				return err
			}
		}
	}
	*count += int64(len(moved))
	return nil
}

func queryOwnerExistingIDs(db *sqliteDB, table, user string) (map[string]bool, error) {
	stmt, err := db.prepare(`SELECT virtual_item_id FROM ` + table + ` WHERE proxy_user_id = ?`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(user); err != nil {
		return nil, err
	}
	out := make(map[string]bool)
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			break
		}
		out[stmt.columnText(0)] = true
	}
	return out, nil
}

func rekeyLocalMediaListEntries(db *sqliteDB, virtual map[string]string, usedTemps map[string]struct{}, tolerant bool, result *idRebuildStateRekeyResult) error {
	exists, err := tableExistsInRebuild(db, "local_media_list_entries")
	if err != nil || !exists {
		return err
	}
	stmt, err := db.prepare(`SELECT DISTINCT item_virtual_id FROM local_media_list_entries`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	var oldIDs []string
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			break
		}
		oldIDs = append(oldIDs, stmt.columnText(0))
	}
	sort.Strings(oldIDs)
	for _, oldID := range oldIDs {
		target, ok := resolveIDRebuildTarget(nil, virtual, "", "", oldID)
		if !ok {
			if tolerant {
				continue
			}
			_, err := stableIDRebuildTarget(nil, virtual, "", "", oldID)
			return err
		}
		if target == oldID {
			continue
		}
		if err := db.execParams(`UPDATE local_media_list_entries SET item_virtual_id = ? WHERE item_virtual_id = ?`, target, oldID); err != nil {
			return err
		}
		result.LocalMediaListEntries++
	}
	return nil
}

func rekeyEpisodeInventory(db *sqliteDB, physical map[idRebuildPhysicalKey]string, virtual map[string]string, usedTemps map[string]struct{}, tolerant bool, result *idRebuildStateRekeyResult) error {
	exists, err := tableExistsInRebuild(db, "episode_inventory_entries")
	if err != nil || !exists {
		return err
	}
	stmt, err := db.prepare(`SELECT server_id, episode_original_id, virtual_item_id FROM episode_inventory_entries`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	byOld := make(map[string]string)
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			break
		}
		server, orig, vid := stmt.columnText(0), stmt.columnText(1), stmt.columnText(2)
		if _, seen := byOld[vid]; seen {
			continue
		}
		target, ok := resolveIDRebuildTarget(physical, virtual, server, orig, vid)
		if !ok {
			if tolerant {
				continue
			}
			_, err := stableIDRebuildTarget(physical, virtual, server, orig, vid)
			return err
		}
		byOld[vid] = target
	}
	keys := make([]string, 0, len(byOld))
	for k := range byOld {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, oldID := range keys {
		target := byOld[oldID]
		if oldID == target {
			continue
		}
		if err := db.execParams(`UPDATE episode_inventory_entries SET virtual_item_id = ? WHERE virtual_item_id = ?`, target, oldID); err != nil {
			return err
		}
		result.EpisodeInventory++
	}
	return nil
}

func rekeyClientPreferences(db *sqliteDB, virtual map[string]string, usedTemps map[string]struct{}, result *idRebuildStateRekeyResult) error {
	exists, err := tableExistsInRebuild(db, "client_preferences")
	if err != nil || !exists {
		return err
	}
	stmt, err := db.prepare(`SELECT user_id, namespace, target_id, client, json, revision, updated_at FROM client_preferences`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	var all []prefRowT
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			break
		}
		all = append(all, prefRowT{stmt.columnText(0), stmt.columnText(1), stmt.columnText(2), stmt.columnText(3), stmt.columnText(4), stmt.columnInt64(5), stmt.columnInt64(6)})
	}
	// Build destination-keyed map: keep rows not being rewritten intact unless
	// their PK is claimed by a rewritten row.
	out := make(map[[4]string]prefRowT)
	var oldKeys [][4]string
	for _, r := range all {
		newTarget := r.target
		if t, ok := virtual[r.target]; ok && t != r.target {
			newTarget = t
		}
		newJSON := rewriteJSONVirtualIDs(r.json, virtual)
		if newTarget == r.target && newJSON == r.json {
			continue
		}
		nr := r
		nr.target = newTarget
		nr.json = newJSON
		k := [4]string{nr.user, nr.ns, nr.target, nr.client}
		out[k] = nr
		oldKeys = append(oldKeys, [4]string{r.user, r.ns, r.target, r.client})
	}
	for _, k := range oldKeys {
		if err := db.execParams(`DELETE FROM client_preferences WHERE user_id = ? AND namespace = ? AND target_id = ? AND client = ?`, k[0], k[1], k[2], k[3]); err != nil {
			return err
		}
	}
	for _, k := range sortedPrefRowKeys(out) {
		nr := out[k]
		if err := db.execParams(`
			INSERT INTO client_preferences (user_id, namespace, target_id, client, json, revision, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(user_id, namespace, target_id, client) DO UPDATE SET json = excluded.json, revision = MAX(revision, excluded.revision)`,
			nr.user, nr.ns, nr.target, nr.client, nr.json, nr.rev, time.Now().Unix()); err != nil {
			return err
		}
	}
	result.ClientPreferences += int64(len(oldKeys))
	return nil
}

type prefRowT struct {
	user, ns, target, client, json string
	rev, upd                       int64
}

func sortedPrefRowKeys(m map[[4]string]prefRowT) [][4]string {
	out := make([][4]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		for d := 0; d < 4; d++ {
			if out[i][d] != out[j][d] {
				return out[i][d] < out[j][d]
			}
		}
		return false
	})
	return out
}

func rewriteJSONVirtualIDs(raw string, virtual map[string]string) string {
	if raw == "" || len(virtual) == 0 {
		return raw
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return raw
	}
	if !walkReplaceVirtualIDs(&value, virtual) {
		return raw
	}
	out, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return string(out)
}

func walkReplaceVirtualIDs(node *any, virtual map[string]string) bool {
	switch v := (*node).(type) {
	case string:
		if nv, ok := virtual[v]; ok && nv != v {
			*node = nv
			return true
		}
		lower := strings.ToLower(v)
		if nv, ok := virtual[lower]; ok && nv != v {
			*node = nv
			return true
		}
	case map[string]any:
		changed := false
		for k, child := range v {
			c := child
			if walkReplaceVirtualIDs(&c, virtual) {
				v[k] = c
				changed = true
			}
		}
		return changed
	case []any:
		changed := false
		for i, child := range v {
			c := child
			if walkReplaceVirtualIDs(&c, virtual) {
				v[i] = c
				changed = true
			}
		}
		return changed
	}
	return false
}

func newIDRebuildTemporaryID(used map[string]struct{}, original string) string {
	for index := 0; ; index++ {
		candidate := "__id_rebuild_tmp__" + strconv.Itoa(index) + "_" + original
		if _, exists := used[candidate]; exists {
			continue
		}
		used[candidate] = struct{}{}
		return candidate
	}
}
