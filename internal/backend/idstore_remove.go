package backend

import (
	"slices"
	"sort"
	"strings"
)

type serverIDRemovalGroup struct {
	virtualID     string
	primaryTarget bool
	remove        bool
	route         AdditionalInstance
}

// RemoveByServerID removes an upstream's instances while retaining each virtual
// identity that still has a surviving copy. Durable mappings and watch-state
// rehoming commit together; in-memory indexes and routing hints change only after
// that transaction succeeds.
//
// Proxy-local media list members are references to these virtual identities, not
// to a server, so this method does not prune them: the caller
// (handleAdminUpstreamDelete) runs App.reconcileLocalMediaListReferences after the
// transaction, which removes only members whose virtual ID lost every copy. A
// temporarily offline server keeps its mappings and therefore keeps its members.
func (s *IDStore) RemoveByServerID(serverID string) error {
	return s.removeServer(serverID, nil)
}

func (s *IDStore) removeServer(serverID string, inventory *episodeInventoryStore) error {
	if serverID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	groups := make([]serverIDRemovalGroup, 0)
	removedVirtualIDs := map[string]bool{}
	replacements := map[string]*idEntry{}
	for virtualID, entry := range s.virtualToOriginal {
		survivors := entry.others
		primaryTarget := s.serverIDLocked(entry.server) == serverID
		if !primaryTarget && !slices.ContainsFunc(survivors, func(pair storedInstance) bool { return s.serverIDLocked(pair.server) == serverID }) {
			continue
		}
		survivors = slices.DeleteFunc(slices.Clone(survivors), func(pair storedInstance) bool { return s.serverIDLocked(pair.server) == serverID })
		if primaryTarget && len(survivors) == 0 {
			removedVirtualIDs[virtualID] = true
			groups = append(groups, serverIDRemovalGroup{virtualID: virtualID, remove: true})
			continue
		}
		// Rehoming does not change the lifecycle. Reuse its clock without
		// copying an atomic value or mutating the original before commit.
		next := &idEntry{OriginalID: entry.OriginalID, server: entry.server, others: survivors,
			kind: entry.kind, times: entry.times, persisted: entry.persisted}
		if primaryTarget {
			sort.Slice(survivors, func(i, j int) bool {
				if survivors[i].server != survivors[j].server {
					return s.serverIDLocked(survivors[i].server) < s.serverIDLocked(survivors[j].server)
				}
				return survivors[i].OriginalID < survivors[j].OriginalID
			})
			next.OriginalID, next.server = survivors[0].OriginalID, survivors[0].server
			if len(survivors) > 1 {
				next.others = survivors[1:]
			} else {
				next.others = nil
			}
			next.persisted = true // The transaction upserts even a previously deferred primary.
		}
		groups = append(groups, serverIDRemovalGroup{
			virtualID: virtualID, primaryTarget: primaryTarget,
			route: AdditionalInstance{OriginalID: next.OriginalID, ServerID: s.serverIDLocked(next.server)},
		})
		for _, pair := range next.others {
			if pair.durable {
				next.durableCount++
			}
		}
		replacements[virtualID] = next
	}

	if inventory != nil {
		inventory.publishMu.Lock()
		defer inventory.publishMu.Unlock()
	}
	var bytes int64
	var series int
	if s.db != nil {
		if err := s.db.withWriteTx(func() error {
			if err := s.removeServerRows(serverID, groups, replacements); err != nil {
				return err
			}
			if inventory != nil {
				var err error
				bytes, series, err = inventory.readTotals()
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if inventory != nil {
		inventory.forgetServer(serverID, bytes, series)
	}
	for id := range removedVirtualIDs {
		for peer := range s.episodeSeparations[id] {
			delete(s.episodeSeparations[peer], id)
			if len(s.episodeSeparations[peer]) == 0 {
				delete(s.episodeSeparations, peer)
			}
		}
		delete(s.episodeSeparations, id)
		delete(s.virtualToOriginal, id)
	}
	for id, entry := range replacements {
		s.virtualToOriginal[id] = entry
	}
	for key := range s.resourceParents {
		if key.serverID == serverID {
			delete(s.resourceParents, key)
		}
	}
	s.rebuildIndexesLocked()
	for virtualID, stream := range s.activeStreamServer {
		if stream.ServerID == serverID || removedVirtualIDs[virtualID] {
			delete(s.activeStreamServer, virtualID)
		}
	}
	for key, source := range s.imageSources {
		virtualID, _, _ := strings.Cut(key, "|")
		if source.ServerID == serverID || removedVirtualIDs[virtualID] {
			s.removeImageLocked(key)
		}
	}
	s.deleteDisplaySourcesForServerLocked(serverID, removedVirtualIDs)
	return nil
}

// The temporary primary key lets each local row find its destination in one
// indexed lookup. A removed group has no survivor.
func (s *IDStore) removeServerRows(serverID string, groups []serverIDRemovalGroup, replacements map[string]*idEntry) error {
	db := s.db
	if err := db.exec(`CREATE TEMP TABLE removal_groups (
		virtual_id TEXT PRIMARY KEY, removed INTEGER NOT NULL, server_id TEXT NOT NULL, original_id TEXT NOT NULL
	) WITHOUT ROWID`); err != nil {
		return err
	}
	if err := s.stageRemovalGroups(groups, replacements); err != nil {
		return err
	}
	hasWatch, err := tableExists(db, "user_watch_progress")
	if err != nil {
		return err
	}
	if hasWatch {
		if err := db.exec(`DELETE FROM user_watch_progress WHERE virtual_item_id IN
			(SELECT virtual_id FROM removal_groups WHERE removed = 1)`); err != nil {
			return err
		}
		if err := db.execParams(`UPDATE user_watch_progress AS w
			SET (server_id, original_item_id) = (SELECT g.server_id, g.original_id
				FROM removal_groups g WHERE g.virtual_id = w.virtual_item_id)
			WHERE w.server_id = ? AND w.virtual_item_id IN
				(SELECT virtual_id FROM removal_groups WHERE removed = 0)`, serverID); err != nil {
			return err
		}
		if err := db.exec(`UPDATE user_watch_progress AS w
			SET series_original_id = (SELECT g.original_id FROM removal_groups g WHERE g.virtual_id = w.series_virtual_id)
			WHERE series_virtual_id IN (SELECT virtual_id FROM removal_groups WHERE removed = 0)`); err != nil {
			return err
		}
		if err := db.execParams(`DELETE FROM user_watch_progress WHERE server_id = ?`, serverID); err != nil {
			return err
		}
	}
	hasPreferences, err := tableExists(db, "user_item_preferences")
	if err != nil {
		return err
	}
	if hasPreferences {
		if err := db.exec(`DELETE FROM user_item_preferences WHERE virtual_item_id IN
			(SELECT virtual_id FROM removal_groups WHERE removed = 1)`); err != nil {
			return err
		}
	}
	if err := db.exec(`DELETE FROM id_additional_instances WHERE virtual_id IN (SELECT virtual_id FROM removal_groups WHERE removed = 1);
		DELETE FROM id_mappings WHERE virtual_id IN (SELECT virtual_id FROM removal_groups WHERE removed = 1);
		DELETE FROM id_episode_separations WHERE first_id IN (SELECT virtual_id FROM removal_groups WHERE removed = 1)
		OR second_id IN (SELECT virtual_id FROM removal_groups WHERE removed = 1);
		DROP TABLE temp.removal_groups;`); err != nil {
		return err
	}
	for _, query := range []string{
		`DELETE FROM id_additional_instances WHERE server_id = ?`,
		`DELETE FROM id_resource_parents WHERE server_id = ?`,
		`DELETE FROM id_mappings WHERE server_id = ?`,
	} {
		if err := db.execParams(query, serverID); err != nil {
			return err
		}
	}
	if err := s.deleteImageSourcesForServer(serverID); err != nil {
		return err
	}
	for _, table := range []string{"episode_inventory_entries", "episode_inventory_heads"} {
		exists, err := tableExists(db, table)
		if err != nil {
			return err
		}
		if exists {
			if err := db.execParams("DELETE FROM "+table+" WHERE server_id = ?", serverID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *IDStore) stageRemovalGroups(groups []serverIDRemovalGroup, replacements map[string]*idEntry) error {
	stage, err := s.db.prepare(`INSERT INTO temp.removal_groups VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stage.finalize()
	promote, err := s.db.prepare(sqliteUpsertIDMapping)
	if err != nil {
		return err
	}
	defer promote.finalize()
	dropCopy, err := s.db.prepare(`DELETE FROM id_additional_instances WHERE virtual_id = ? AND original_id = ? AND server_id = ?`)
	if err != nil {
		return err
	}
	defer dropCopy.finalize()
	for _, group := range groups {
		if err := stage.exec(group.virtualID, boolToInt(group.remove), group.route.ServerID, group.route.OriginalID); err != nil {
			return err
		}
		if !group.primaryTarget {
			continue
		}
		next := replacements[group.virtualID]
		row := s.primaryRowLocked(group.virtualID, next)
		if err := promote.exec(row.virtualID, row.originalID, row.serverID, row.kind, row.lastSeen); err != nil {
			return err
		}
		if err := dropCopy.exec(row.virtualID, row.originalID, row.serverID); err != nil {
			return err
		}
	}
	return nil
}
