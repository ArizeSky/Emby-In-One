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

// ensureIDMappingLifecycleColumns adds the (kind, last_seen) columns to a database
// created before they existed. CREATE TABLE IF NOT EXISTS leaves an existing table
// alone, so an upgrade has to migrate in place. Both defaults are correct for
// pre-existing rows: session rows were indistinguishable then and every such row is
// a resource mapping.
func ensureIDMappingLifecycleColumns(db *sqliteDB) error {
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
	return nil
}

// observeEntryKindLocked records a reference to an entry that already exists.
//
// A resource reference wins over a session one: the same upstream string is now an
// item ID that a client may present after any restart, so the mapping has to stop
// being collectable. The row is marked unpersisted so the next write promotes it
// on disk too. The reverse is ignored — a session reference must never make an
// item mapping collectable.
func (s *IDStore) observeEntryKindLocked(entry *idEntry, kind string) {
	if entry.Kind != idKindSession {
		return
	}
	if kind == idKindSession {
		entry.lastSeen.Store(time.Now().Unix())
		return
	}
	entry.Kind = idKindResource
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

// staleSessionMappings reads one batch of session rows whose stored last_seen is
// older than cutoff. The stored value is only a hint — a row can be fresher in
// memory — so the collector re-checks every candidate before deleting it.
func (s *IDStore) staleSessionMappings(cutoff int64) ([]idMappingCandidate, error) {
	stmt, err := s.db.prepare(`SELECT virtual_id, last_seen FROM id_mappings
		WHERE kind = 'session' AND last_seen < ? LIMIT ?`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(cutoff, sessionMappingGCBatch); err != nil {
		return nil, err
	}
	var candidates []idMappingCandidate
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			return candidates, nil
		}
		candidates = append(candidates, idMappingCandidate{virtualID: stmt.columnText(0), lastSeen: stmt.columnInt64(1)})
	}
}

// collectSessionMappings re-checks one batch of candidates against the live
// entries and removes the ones that are still stale, in one transaction under the
// store lock so a concurrent resolve cannot re-register a row that is being
// deleted.
func (s *IDStore) collectSessionMappings(candidates []idMappingCandidate, ttl time.Duration) (int, error) {
	cutoff := time.Now().Add(-ttl).Unix()
	s.mu.Lock()
	defer s.mu.Unlock()

	var expired, refresh, promoted []idMappingCandidate
	for _, candidate := range candidates {
		entry, ok := s.virtualToOriginal[candidate.virtualID]
		if !ok {
			// No live entry: the durable row is an orphan left behind by a failed
			// write, and only the database has to lose it.
			expired = append(expired, candidate)
			continue
		}
		if entry.Kind != idKindSession {
			// Promoted to a resource mapping while the row still says "session".
			// Rewrite the row instead of leaving a collectable candidate in the
			// table for every later round to trip over.
			promoted = append(promoted, candidate)
			continue
		}
		live := entry.lastSeen.Load()
		if live >= cutoff {
			// Still in use. Record the use so the next process start does not treat
			// the row as idle, at most once per stale window.
			if live > entry.lastSeenPersisted {
				refresh = append(refresh, idMappingCandidate{virtualID: candidate.virtualID, lastSeen: live})
				entry.lastSeenPersisted = live
			}
			continue
		}
		candidate.originalID = entry.OriginalID
		candidate.serverID = entry.ServerID
		expired = append(expired, candidate)
	}
	if len(expired) == 0 && len(refresh) == 0 && len(promoted) == 0 {
		return 0, nil
	}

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
			// The play-attempt ownership edges live exactly as long as the session
			// row: session/session-source are keyed by the upstream session id on the
			// session's own server, while source-session is keyed by
			// "<public session>|<source id>" on EVERY server the aggregation used.
			// Scoping the whole statement to one server would leave the other servers'
			// rows behind — deleted in memory, still in the table, back after a restart.
			key := candidate.virtualID + "|"
			if err := s.db.execParams(`DELETE FROM id_resource_parents
				WHERE (kind IN ('session', 'session-source') AND server_id = ? AND resource_id = ?)
				   OR (kind = 'source-session' AND substr(resource_id, 1, length(?)) = ?)`,
				candidate.serverID, candidate.originalID, key, key); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		for _, candidate := range refresh {
			if entry, ok := s.virtualToOriginal[candidate.virtualID]; ok {
				entry.lastSeenPersisted = 0
			}
		}
		return 0, err
	}

	for _, candidate := range expired {
		s.dropMappingLocked(candidate.virtualID)
	}
	s.forgetSessionRelationsLocked(expired)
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
	if s.originalToVirtual[compositeKey(entry.OriginalID, entry.ServerID)] == virtualID {
		delete(s.originalToVirtual, compositeKey(entry.OriginalID, entry.ServerID))
	}
	for _, other := range entry.OtherInstances {
		if s.originalToVirtual[compositeKey(other.OriginalID, other.ServerID)] == virtualID {
			delete(s.originalToVirtual, compositeKey(other.OriginalID, other.ServerID))
		}
	}
	s.originalIDToVirtual[entry.OriginalID] = removeStringValue(s.originalIDToVirtual[entry.OriginalID], virtualID)
	if len(s.originalIDToVirtual[entry.OriginalID]) == 0 {
		delete(s.originalIDToVirtual, entry.OriginalID)
	}
	// Routing hints and image sources are keyed by resource IDs; a session ID
	// cannot appear there, but the two constant-time maps are cheap to clear.
	delete(s.activeStreamServer, virtualID)
	delete(s.displaySources, virtualID)
}

// forgetSessionRelationsLocked drops the in-memory source-session relations whose
// key embeds a reclaimed session ID. Those keys are the only ones built from a
// virtual ID (media_playback pairs the public PlaySessionId with a source ID), so
// one pass over the relation map removes them all.
func (s *IDStore) forgetSessionRelationsLocked(removed []idMappingCandidate) {
	if len(removed) == 0 || len(s.resourceParents) == 0 {
		return
	}
	// Two key shapes die with the session: exact (server, upstream session id) for the
	// session/session-source edges, and "<public session>|<source id>" for the
	// source-session ones. Building both lookups once keeps this O(relations).
	exact := make(map[resourceRelationKey]bool, len(removed)*2)
	publicSessions := make(map[string]bool, len(removed))
	for _, candidate := range removed {
		publicSessions[candidate.virtualID] = true
		if candidate.originalID == "" || candidate.serverID == "" {
			continue
		}
		exact[resourceRelationKey{"session", candidate.serverID, candidate.originalID}] = true
		exact[resourceRelationKey{"session-source", candidate.serverID, candidate.originalID}] = true
	}
	for key := range s.resourceParents {
		drop := exact[key]
		if !drop && key.kind == "source-session" {
			if base, _, ok := strings.Cut(key.resourceID, "|"); ok {
				drop = publicSessions[base]
			}
		}
		if !drop {
			continue
		}
		delete(s.resourceParents, key)
		delete(s.resourceParentsDurable, key)
	}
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
