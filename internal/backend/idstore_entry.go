package backend

import "sync/atomic"

// One dictionary per IDStore. Index zero represents the empty server ID.
// Append only, including across server removal: no outstanding mapping can
// ever be decoded with a different server's name. Protected by IDStore.mu.
type serverNumber uint32

func (s *IDStore) internServerLocked(id string) serverNumber {
	if id == "" {
		return 0
	}
	if n := s.serverNumbers[id]; n != 0 {
		return n
	}
	if s.serverNumbers == nil {
		s.serverNumbers = make(map[string]serverNumber)
	}
	s.serverIDs = append(s.serverIDs, id)
	n := serverNumber(len(s.serverIDs))
	s.serverNumbers[id] = n
	return n
}

func (s *IDStore) serverIDLocked(n serverNumber) string {
	if n == 0 {
		return ""
	}
	return s.serverIDs[n-1]
}

func (s *IDStore) lookupServerLocked(id string) (serverNumber, bool) {
	if id == "" {
		return 0, true
	}
	n, ok := s.serverNumbers[id]
	return n, ok
}

type mappingKind uint8

const (
	resourceMapping mappingKind = iota
	sessionMapping
)

func (k mappingKind) storedKind() string {
	if k == sessionMapping {
		return idKindSession
	}
	return idKindResource
}

// Resolves touch lastSeen under RLock, so only this field needs atomic access.
// A promoted session retains its timestamp: primary rewrites and rehoming
// must preserve the same last_seen as the original entry.
type mappingTimes struct {
	lastSeen          atomic.Int64
	lastSeenPersisted int64
}

// The marker follows its physical copy through sorting and removal. The
// server number refers to the same append-only dictionary as the primary.
type storedInstance struct {
	OriginalID string
	server     serverNumber
	durable    bool
}

type idEntry struct {
	OriginalID   string
	others       []storedInstance
	durableCount int32
	times        *mappingTimes
	server       serverNumber
	kind         mappingKind
	// An in-memory primary can precede its batch commit. Ordinary callers
	// must persist it (and any pending copies) before emitting its public ID.
	persisted bool
}

func (s *IDStore) newEntryLocked(originalID, serverID, kind string, seen int64) *idEntry {
	e := &idEntry{OriginalID: originalID, server: s.internServerLocked(serverID)}
	if kind == idKindSession {
		e.kind = sessionMapping
	}
	if e.kind == sessionMapping || seen != 0 {
		e.times = &mappingTimes{}
		e.times.lastSeen.Store(seen)
	}
	return e
}

func (e *idEntry) markPersisted(seen int64) {
	e.persisted = true
	if e.times != nil {
		e.times.lastSeenPersisted = seen
	}
}

func (s *IDStore) primaryRowLocked(id string, e *idEntry) idBatchRow {
	row := idBatchRow{virtualID: id, originalID: e.OriginalID, serverID: s.serverIDLocked(e.server), kind: e.kind.storedKind()}
	if e.times != nil {
		row.lastSeen = e.times.lastSeen.Load()
	}
	return row
}
