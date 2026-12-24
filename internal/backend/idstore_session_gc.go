package backend

import (
	"fmt"
	"strings"
	"time"
)

// Every id_mappings row belongs to one identity class.
//
// A resource mapping is an ID a client keeps: items, containers, users, image
// tags. It must resolve for as long as the client holds it, so it is never
// reclaimed. A session mapping is a rewritten SessionId/PlaySessionId: clients mint
// a fresh one per play attempt and drop it afterwards, which makes these the rows
// that grow without bound on a busy server.
//
// Session mappings are still written durably. sessionForSource passes an unknown
// session straight through to the upstream, so a mapping that only lived in memory
// would silently address the wrong upstream session after a restart; the life
// cycle below bounds the rows instead of trading away that correctness.
const (
	idKindResource = "resource"
	idKindSession  = "session"
)

const (
	// sessionMappingTTL is how long a session mapping outlives its last use. A play
	// attempt lives for minutes to hours; a day keeps retries and resumed sessions
	// working while still bounding the table to roughly one day of playback starts.
	sessionMappingTTL = 24 * time.Hour
	// sessionMappingGCBatch caps one collector round: each removed row is a write
	// and the round holds the store lock while it removes them.
	sessionMappingGCBatch = 500
	// sessionMappingGCRounds caps one collector call, so a large backlog drains over
	// several ticks instead of holding the lock for a long stretch.
	sessionMappingGCRounds = 20
)

// normaliseIDKind maps a stored kind to a known value. A kind that is absent or
// unrecognised is a resource mapping: the column did not exist before the session
// life cycle, and no row may become collectable by accident.
func normaliseIDKind(kind string) string {
	if kind == idKindSession {
		return idKindSession
	}
	return idKindResource
}

// effectiveKind is the kind an idBatchRow is written with.
func (row idBatchRow) effectiveKind() string { return normaliseIDKind(row.kind) }

// ensureIDMappingLifecycleSchema adds the (kind, last_seen) columns to a database
// created before they existed. CREATE TABLE IF NOT EXISTS leaves an existing table
// alone, so an upgrade has to migrate in place. Both defaults are correct for
// pre-existing rows: session rows were indistinguishable then and every such row is
// a resource mapping.
func ensureIDMappingLifecycleSchema(db *sqliteDB) error {
	columns := []struct{ name, ddl string }{
		{"kind", `ALTER TABLE id_mappings ADD COLUMN kind TEXT NOT NULL DEFAULT 'resource'`},
		{"last_seen", `ALTER TABLE id_mappings ADD COLUMN last_seen INTEGER NOT NULL DEFAULT 0`},
	}
	for _, column := range columns {
		has, err := tableHasColumn(db, "id_mappings", column.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if err := db.exec(column.ddl); err != nil {
			return fmt.Errorf("add id_mappings.%s: %w", column.name, err)
		}
	}
	// Resource identities dominate the table and are never GC candidates. Index
	// only session timestamps so periodic cleanup does not scan the whole library.
	return db.exec(`CREATE INDEX IF NOT EXISTS idx_session_last_seen
		ON id_mappings(last_seen) WHERE kind = 'session'`)
}

// observeEntryKindLocked records a reference to an entry that already exists.
//
// A resource reference wins over a session one: the same upstream string is now an
// item ID that a client may present after any restart, so the mapping has to stop
// being collectable. The row is marked unpersisted so the next write promotes it
// on disk too. The reverse is ignored — a session reference must never make an
// item mapping collectable.
func (s *IDStore) observeEntryKindLocked(entry *idEntry, kind string) {
	if entry.kind != sessionMapping {
		return
	}
	if kind == idKindSession {
		entry.times.lastSeen.Store(time.Now().Unix())
		return
	}
	entry.kind = resourceMapping
	entry.persisted = false
}

// GetOrCreateSessionVirtualID mints or looks up a SessionId/PlaySessionId mapping.
// Such a row carries a life cycle; see CleanupSessionMappings.
func (s *IDStore) GetOrCreateSessionVirtualID(originalID, serverID string) string {
	return s.getOrCreateVirtualID(originalID, serverID, idKindSession, nil)
}

// GetOrCreateSessionVirtualID is the batched form of the store method.
func (b *idWriteBatch) GetOrCreateSessionVirtualID(originalID, serverID string) string {
	return b.store.getOrCreateVirtualID(originalID, serverID, idKindSession, b)
}

// idMappingCandidate is one provisional collection target: a session row whose
// stored last_seen is older than the cutoff.
type idMappingCandidate struct {
	virtualID string
	lastSeen  int64
	// originalID and serverID key the play-attempt ownership edges that share this
	// session's lifetime: the session/session-source edges are registered under the
	// UPSTREAM session id, and the source-session edges under the public (virtual)
	// one, prefixed with the source id.
	originalID string
	serverID   string
}

// CleanupSessionMappings deletes session mappings that nothing has resolved for
// ttl (0 selects sessionMappingTTL) and reports how many rows it removed.
//
// Only session rows are candidates. A resource mapping is an item ID a client may
// present at any later time, and id_additional_instances or user_watch_progress can
// reference it; reclaiming those would break stored client state. This collector
// bounds the per-play-attempt rows, it does not prune the identity space.
func (s *IDStore) CleanupSessionMappings(ttl time.Duration) (int, error) {
	if ttl <= 0 {
		ttl = sessionMappingTTL
	}
	if s.db == nil {
		return 0, nil
	}
	removed := 0
	for round := 0; round < sessionMappingGCRounds; round++ {
		// The candidate query runs without the store lock: it is a read, and the
		// decision made from it is re-checked against the live entry below.
		candidates, err := s.staleSessionMappings(time.Now().Add(-ttl).Unix())
		if err != nil {
			return removed, err
		}
		if len(candidates) == 0 {
			break
		}
		count, err := s.collectSessionMappings(candidates, ttl)
		removed += count
		if err != nil {
			return removed, err
		}
		if count == 0 {
			// Nothing was reclaimable, so the next round would read the same rows.
			break
		}
	}
	return removed, nil
}

const sqliteStaleSessionMappings = `SELECT virtual_id, last_seen, original_id, server_id FROM id_mappings
 WHERE kind = 'session' AND last_seen < ? LIMIT ?`

// staleSessionMappings reads one batch of session rows whose stored last_seen is
// older than cutoff. The stored value is only a hint — a row can be fresher in
// memory — so the collector re-checks every candidate before deleting it.
//
// The whole prepare/step/finalize sequence runs under the connection read lock:
// this is a runtime read on the shared handle, so it must not interleave with
// another store's open transaction (see sqlite_conn.go withReadLock).
func (s *IDStore) staleSessionMappings(cutoff int64) ([]idMappingCandidate, error) {
	var candidates []idMappingCandidate
	err := s.db.withReadLock(func() error {
		stmt, err := s.db.prepare(sqliteStaleSessionMappings)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(cutoff, sessionMappingGCBatch); err != nil {
			return err
		}
		for {
			hasRow, err := stmt.step()
			if err != nil {
				return err
			}
			if !hasRow {
				return nil
			}
			candidates = append(candidates, idMappingCandidate{
				virtualID: stmt.columnText(0), lastSeen: stmt.columnInt64(1),
				originalID: stmt.columnText(2), serverID: stmt.columnText(3),
			})
		}
	})
	if err != nil {
		return nil, err
	}
	return candidates, nil
}

// collectSessionMappings re-checks one batch of candidates against the live
// entries and removes the ones that are still stale, in one transaction under the
// store lock so a concurrent resolve cannot re-register a row that is being
// deleted.
func (s *IDStore) collectSessionMappings(candidates []idMappingCandidate, ttl time.Duration) (int, error) {
	finishRebuildOperation := s.beginRebuildOperation()
	defer finishRebuildOperation()
	cutoff := time.Now().Add(-ttl).Unix()
	s.waitForRebuild()
	s.mu.Lock()
	defer s.mu.Unlock()

	var expired, refresh, promoted []idMappingCandidate
	for _, candidate := range candidates {
		entry, ok := s.virtualToOriginal[candidate.virtualID]
		if !ok {
			// No live entry: the durable row is an orphan left behind by a failed
			// write. The query carries its native identity so its ownership edges
			// can still be reclaimed together with the durable row.
			expired = append(expired, candidate)
			continue
		}
		if entry.kind != sessionMapping {
			// Promoted to a resource mapping while the row still says "session".
			// Rewrite the row instead of leaving a collectable candidate in the
			// table for every later round to trip over.
			promoted = append(promoted, candidate)
			continue
		}
		live := entry.times.lastSeen.Load()
		if live >= cutoff {
			// Still in use. Record the use so the next process start does not treat
			// the row as idle, at most once per stale window.
			if live > entry.times.lastSeenPersisted {
				refresh = append(refresh, idMappingCandidate{virtualID: candidate.virtualID, lastSeen: live})
				entry.times.lastSeenPersisted = live
			}
			continue
		}
		candidate.originalID = entry.OriginalID
		candidate.serverID = s.serverIDLocked(entry.server)
		expired = append(expired, candidate)
	}
	if len(expired) == 0 && len(refresh) == 0 && len(promoted) == 0 {
		return 0, nil
	}

	// Capture the whole aggregation before deleting any source-session edge. The
	// same plan is applied to disk and memory, with memory changed only on success.
	relations := s.expiredSessionRelationKeysLocked(expired)
	if err := s.db.withWriteTx(func() error {
		for _, candidate := range promoted {
			if err := s.db.execParams(`UPDATE id_mappings SET kind = 'resource' WHERE kind = 'session' AND virtual_id = ?`, candidate.virtualID); err != nil {
				return err
			}
		}
		for _, candidate := range refresh {
			if err := s.db.execParams(`UPDATE id_mappings SET last_seen = ? WHERE kind = 'session' AND virtual_id = ?`, candidate.lastSeen, candidate.virtualID); err != nil {
				return err
			}
		}
		for _, candidate := range expired {
			if err := s.db.execParams(`DELETE FROM id_mappings WHERE virtual_id = ? AND kind = 'session'`, candidate.virtualID); err != nil {
				return err
			}
			// A reclaimed ID must not leave references behind: additional instances
			// (defensive — session rows have none) and the per-attempt source-session
			// relations that are keyed by the public session ID.
			if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE virtual_id = ?`, candidate.virtualID); err != nil {
				return err
			}
		}
		for _, key := range relations {
			if err := s.db.execParams(`DELETE FROM id_resource_parents WHERE kind = ? AND server_id = ? AND resource_id = ?`, key.kind, key.serverID, key.resourceID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		for _, candidate := range refresh {
			if entry, ok := s.virtualToOriginal[candidate.virtualID]; ok {
				entry.times.lastSeenPersisted = 0
			}
		}
		return 0, err
	}

	for _, candidate := range expired {
		s.dropMappingLocked(candidate.virtualID)
	}
	for _, key := range relations {
		delete(s.resourceParents, key)
	}
	return len(expired), nil
}

// dropMappingLocked forgets one mapping in memory. The caller holds the write lock
// and the durable row is already gone.
func (s *IDStore) dropMappingLocked(virtualID string) {
	entry, ok := s.virtualToOriginal[virtualID]
	if !ok {
		return
	}
	delete(s.virtualToOriginal, virtualID)
	// Every family the dropped entry linked holds one of its copies' original ids.
	touched := s.pairHoldersLocked([]string{virtualID}, entry.OriginalID)
	for _, other := range entry.others {
		touched = s.pairHoldersLocked(touched, other.OriginalID)
	}
	s.bumpAliasFamiliesLocked(touched)
	if s.originalToVirtual[compositeKey(entry.OriginalID, s.serverIDLocked(entry.server))] == virtualID {
		delete(s.originalToVirtual, compositeKey(entry.OriginalID, s.serverIDLocked(entry.server)))
	}
	for _, other := range entry.others {
		if s.originalToVirtual[compositeKey(other.OriginalID, s.serverIDLocked(other.server))] == virtualID {
			delete(s.originalToVirtual, compositeKey(other.OriginalID, s.serverIDLocked(other.server)))
		}
	}
	s.originalIDToVirtual[entry.OriginalID] = removeStringValue(s.originalIDToVirtual[entry.OriginalID], virtualID)
	if len(s.originalIDToVirtual[entry.OriginalID]) == 0 {
		delete(s.originalIDToVirtual, entry.OriginalID)
	}
	// Routing hints and image sources are keyed by resource IDs; a session ID
	// cannot appear there, but the two constant-time maps are cheap to clear.
	delete(s.activeStreamServer, virtualID)
	s.deleteDisplaySourceLocked(virtualID)
}

// expiredSessionRelationKeysLocked plans ownership cleanup under the store lock.
// A public session names native sessions on every aggregated server through its
// source-session parents. Other public sessions or a surviving mapping can still
// own a native session; retain its native-keyed edges until the last owner dies.
func (s *IDStore) expiredSessionRelationKeysLocked(removed []idMappingCandidate) []resourceRelationKey {
	if len(removed) == 0 {
		return nil
	}
	publicSessions := make(map[string]bool, len(removed))
	nativeSessions := map[resourceRelationKey]bool{}
	retained := map[resourceRelationKey]bool{}
	for _, candidate := range removed {
		publicSessions[candidate.virtualID] = true
		if candidate.originalID != "" && candidate.serverID != "" {
			nativeSessions[resourceRelationKey{"session", candidate.serverID, candidate.originalID}] = true
		}
	}
	var keys []resourceRelationKey
	for key, parents := range s.resourceParents {
		if key.kind != "source-session" {
			continue
		}
		public, _, ok := strings.Cut(key.resourceID, "|")
		if !ok {
			continue
		}
		expired := publicSessions[public]
		if expired {
			keys = append(keys, key)
		}
		for native := range parents.each {
			nativeKey := resourceRelationKey{"session", key.serverID, native}
			if expired {
				nativeSessions[nativeKey] = true
			} else {
				retained[nativeKey] = true
			}
		}
	}
	for key := range nativeSessions {
		if retained[key] {
			continue
		}
		if mapped := s.originalToVirtual[compositeKey(key.resourceID, key.serverID)]; mapped != "" && !publicSessions[mapped] {
			continue // An independent session/resource identity still owns these edges.
		}
		keys = append(keys, key, resourceRelationKey{"session-source", key.serverID, key.resourceID})
	}
	return keys
}

// removeStringValue removes every occurrence of value from values.
func removeStringValue(values []string, value string) []string {
	if len(values) == 0 {
		return values
	}
	out := values[:0]
	for _, item := range values {
		if item != value {
			out = append(out, item)
		}
	}
	return out
}
