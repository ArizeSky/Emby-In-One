package backend

// watch_item_preferences.go stores per-viewer item decisions that are not watch
// progress: currently HideFromResume (design E.2). They live in their own table
// because the progress rows answer "where did the user stop", while these answer
// "what did the user decide about this item" — mixing them would let a hidden
// item with no progress vanish from the local record (and be resurrected by the
// next overlay default).
//
// Every explicit decision — including an explicit false — allocates a revision
// from the same watch_state_clock the played/unplayed decision uses and writes
// it to the whole verified alias family of the item. A reader takes the row with
// the highest revision per field across that family, so an alias that was added
// later (or a primary copy that was promoted) still resolves to the user's most
// recent decision instead of a stale per-ID value.

import (
	"fmt"
	"strings"
)

// itemPreference is the merged view of one item's alias family.
type itemPreference struct {
	HideFromResume bool
	// HideRevision is the watch_state_clock revision of the explicit decision.
	// Zero means no explicit HideFromResume decision was recorded for the family,
	// so readers must not claim either value.
	HideRevision int64
}

// known reports whether any explicit decision exists for the family.
func (p itemPreference) known() bool { return p.HideRevision > 0 }

// ensureItemPreferenceSchema creates the local item-preference table. It never
// touches existing rows and is idempotent for databases created before this
// feature existed.
func ensureItemPreferenceSchema(db *sqliteDB) error {
	if db == nil {
		return nil
	}
	return db.exec(`
		CREATE TABLE IF NOT EXISTS user_item_preferences (
			proxy_user_id TEXT NOT NULL,
			virtual_item_id TEXT NOT NULL,
			hide_from_resume INTEGER NOT NULL DEFAULT 0,
			hide_revision INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (proxy_user_id, virtual_item_id)
		);
		CREATE INDEX IF NOT EXISTS idx_item_preferences_user ON user_item_preferences(proxy_user_id);
	`)
}

// SetHideFromResume records one explicit HideFromResume decision for every alias
// of the item. The clock bump and the alias rows commit in one transaction: a
// failure leaves the previous decision and the clock untouched, so a retry
// allocates a fresh revision instead of reusing a published one.
func (ws *WatchStore) SetHideFromResume(proxyUserID, virtualItemID string, hide bool) error {
	if ws == nil {
		return fmt.Errorf("watch store is nil")
	}
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if proxyUserID == "" || virtualItemID == "" {
		return fmt.Errorf("item preference requires a user and an item")
	}
	// Resolve the alias family before taking the store lock: aliasFamily takes
	// the read lock itself, and the write transaction below holds the write lock.
	aliases := ws.aliasFamily(virtualItemID)
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.db.withWriteTx(func() error {
		revision, err := nextClockRevision(ws.db)
		if err != nil {
			return err
		}
		for _, alias := range aliases {
			if alias == "" {
				continue
			}
			if err := ws.db.execParams(`
				INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET
					hide_from_resume = excluded.hide_from_resume,
					hide_revision = excluded.hide_revision
			`, proxyUserID, alias, boolToInt(hide), revision); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetItemPreferences reads the raw preference rows of the given virtual item
// IDs, keyed by ID. One alias family may span several rows; mergeItemPreferences
// resolves the family (the store itself never assumes one row per media item).
func (ws *WatchStore) GetItemPreferences(proxyUserID string, virtualItemIDs []string) (map[string]itemPreference, error) {
	if ws == nil || len(virtualItemIDs) == 0 {
		return map[string]itemPreference{}, nil
	}
	finishRebuildOperation := ws.db.beginRebuildOperation()
	defer finishRebuildOperation()
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	out := make(map[string]itemPreference, len(virtualItemIDs))
	err := ws.db.withReadLock(func() error {
		for start := 0; start < len(virtualItemIDs); start += progressBatchIDs {
			end := min(start+progressBatchIDs, len(virtualItemIDs))
			chunk := virtualItemIDs[start:end]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			args := make([]any, 0, len(chunk)+1)
			args = append(args, proxyUserID)
			for _, id := range chunk {
				args = append(args, id)
			}
			stmt, err := ws.db.prepare(`
				SELECT virtual_item_id, hide_from_resume, hide_revision
				FROM user_item_preferences
				WHERE proxy_user_id = ? AND virtual_item_id IN (` + placeholders + `)
			`)
			if err != nil {
				return err
			}
			if err := stmt.bindAll(args...); err != nil {
				stmt.finalize()
				return err
			}
			for {
				hasRow, stepErr := stmt.step()
				if stepErr != nil {
					stmt.finalize()
					return stepErr
				}
				if !hasRow {
					break
				}
				out[stmt.columnText(0)] = itemPreference{
					HideFromResume: stmt.columnInt(1) != 0,
					HideRevision:   stmt.columnInt64(2),
				}
			}
			stmt.finalize()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// mergeItemPreferences folds one alias family's rows into the decision the
// overlay and the resume list answer with. The field with the highest revision
// wins; a family without any explicit decision stays unknown (revision zero), so
// no reader invents an unset value.
func mergeItemPreferences(aliases []string, rows map[string]itemPreference) itemPreference {
	var merged itemPreference
	for _, alias := range aliases {
		row, ok := rows[alias]
		if !ok || row.HideRevision <= 0 {
			continue
		}
		if row.HideRevision > merged.HideRevision {
			merged = row
		}
	}
	return merged
}

// deleteUserItemPreferences removes one user's item decisions. It runs inside
// the WatchStore.DeleteUser transaction so a user deletion is one atomic unit.
func deleteUserItemPreferences(db *sqliteDB, proxyUserID string) error {
	if db == nil {
		return nil
	}
	return db.execParams(`DELETE FROM user_item_preferences WHERE proxy_user_id = ?`, proxyUserID)
}
