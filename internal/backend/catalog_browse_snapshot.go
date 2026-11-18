package backend

import (
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"
)

// A browse round freezes the members, their order and the display copy of one
// listing. Upstream rescans may keep finding more raw candidates, but they can
// no longer move, insert or drop an entry of a published round: a client that
// pages through a frozen round sees exactly the members it was promised.
//
// The round is deliberately a per-App, in-memory store: the zero value is
// usable, it owns no goroutine, and every payload handed out is a clone, so a
// later overlay (personal UserData) can never poison the frozen entry.
//
// A round never holds personal state. Items are stored with UserData removed;
// the caller re-applies the requesting user's overlay on every page.
const (
	catalogBrowseMaxEntries = 16
	catalogBrowseMaxBytes   = 32 << 20
	catalogBrowseMaxItems   = 50000
	catalogBrowseTTL        = 5 * time.Minute
	// Implicit rounds serve clients that page with StartIndex only. They are
	// keyed by owner+query, so one browser tab per query is the documented
	// limit; the cap only bounds memory, it does not promise window isolation.
	catalogBrowseImplicitCap = 64
)

// Partial reasons are diagnostic. They never turn a truncated round into a
// complete one; callers key behaviour off catalogBrowseView.Incomplete.
const (
	catalogBrowsePartialByteLimit = "browse-byte-limit"
	catalogBrowsePartialItemLimit = "browse-item-limit"
)

var errCatalogBrowseCapacity = errors.New("catalog browse round cannot be stored")

// catalogBrowseStatus is the outcome of resolving a round id.
type catalogBrowseStatus int

const (
	catalogBrowseOK catalogBrowseStatus = iota
	// catalogBrowseExpired: unknown, evicted or timed out. The round is over.
	catalogBrowseExpired
	// catalogBrowseChanged: the permission/configuration view changed.
	catalogBrowseChanged
	// catalogBrowseMismatch: the round belongs to another owner or query.
	catalogBrowseMismatch
	// catalogBrowseRequired: a non-zero offset arrived with no locatable round.
	catalogBrowseRequired
)

// catalogBrowseAliasDigest recomputes the alias-family digest of a round's
// member ids. The store owns no ID store, so the caller passes the
// recomputation and the store only compares it with the digest recorded when the
// round was frozen.
type catalogBrowseAliasDigest func(memberIDs []string) string

// catalogBrowseRequest is the identity a caller must present to reuse a round.
type catalogBrowseRequest struct {
	Owner  string
	Query  string
	Policy string
	// View is the content-view digest: which upstream account (clientUserID)
	// answered for each server the round was frozen from. Temporary online state
	// is excluded on purpose, but replacing the upstream account changes it, so
	// every round built under the previous account is invalidated immediately.
	View string
	// Alias recomputes the alias-family digest of the frozen members, so two
	// entries that became one logical entry after the round was frozen cannot
	// both appear inside the same round.
	Alias catalogBrowseAliasDigest
}

// browseMemberIDs lists the frozen member ids a round would recompute a digest
// from. It is the same set at freeze time (the kept members) and at lookup time
// (the stored members), which is what makes the comparison meaningful.
func browseMemberIDs(items []map[string]any) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, itemID(item))
	}
	return ids
}

// catalogBrowseView is one frozen page.
type catalogBrowseView struct {
	ID            string
	Items         []map[string]any
	Total         int
	StartIndex    int
	Incomplete    bool
	PartialReason string
	ExpiresAt     time.Time
}

type catalogBrowseSnapshot struct {
	id            string
	owner         string
	query         string
	policy        string
	view          string
	alias         string
	items         []map[string]any
	bytes         int64
	incomplete    bool
	partialReason string
	createdAt     time.Time
	expiresAt     time.Time
	seq           uint64
}

type catalogBrowseStats struct {
	Entries    int
	Bytes      int64
	Implicit   int
	OldestTime time.Time
}

// catalogBrowseStore is the zero-value-usable app-local round store.
type catalogBrowseStore struct {
	mu         sync.Mutex
	entries    map[string]*catalogBrowseSnapshot
	implicit   map[string]string
	bytes      int64
	seq        uint64
	now        func() time.Time
	maxEntries int
	maxBytes   int64
	maxItems   int
	ttl        time.Duration
}

func (s *catalogBrowseStore) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *catalogBrowseStore) ensureLocked() {
	if s.entries == nil {
		s.entries = make(map[string]*catalogBrowseSnapshot)
	}
	if s.implicit == nil {
		s.implicit = make(map[string]string)
	}
	if s.maxEntries <= 0 {
		s.maxEntries = catalogBrowseMaxEntries
	}
	if s.maxBytes <= 0 {
		s.maxBytes = catalogBrowseMaxBytes
	}
	if s.maxItems <= 0 {
		s.maxItems = catalogBrowseMaxItems
	}
	if s.ttl <= 0 {
		s.ttl = catalogBrowseTTL
	}
}

func (s *catalogBrowseStore) timeoutLocked() time.Duration {
	if s.ttl > 0 {
		return s.ttl
	}
	return catalogBrowseTTL
}

// dropLocked forgets one round and every implicit pointer to it.
func (s *catalogBrowseStore) dropLocked(id string) {
	snap, ok := s.entries[id]
	if !ok {
		return
	}
	delete(s.entries, id)
	s.bytes -= snap.bytes
	for key, value := range s.implicit {
		if value == id {
			delete(s.implicit, key)
		}
	}
}

// evictLocked drops expired rounds first, then the oldest ones, until the new
// round fits. It returns false when nothing can be evicted, so the caller
// refuses to publish instead of exceeding the byte budget.
func (s *catalogBrowseStore) evictLocked(now time.Time, needBytes int64, needEntries int) bool {
	for id, snap := range s.entries {
		if !now.Before(snap.expiresAt) {
			s.dropLocked(id)
		}
	}
	if len(s.entries)+needEntries <= s.maxEntries && s.bytes+needBytes <= s.maxBytes {
		return true
	}
	ordered := make([]*catalogBrowseSnapshot, 0, len(s.entries))
	for _, snap := range s.entries {
		ordered = append(ordered, snap)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].seq < ordered[j].seq })
	for _, snap := range ordered {
		if len(s.entries)+needEntries <= s.maxEntries && s.bytes+needBytes <= s.maxBytes {
			return true
		}
		s.dropLocked(snap.id)
	}
	return len(s.entries)+needEntries <= s.maxEntries && s.bytes+needBytes <= s.maxBytes
}

// cloneBrowseItems produces the independent copy a response gets to mutate.
func cloneBrowseItems(items []map[string]any) []map[string]any {
	if len(items) == 0 {
		return nil
	}
	out := make([]map[string]any, len(items))
	for i, item := range items {
		out[i] = deepCloneMap(item)
	}
	return out
}

// browseItemBytes measures the stored payload the same way it will be counted:
// the encoded size of the frozen item plus a small per-item overhead.
func browseItemBytes(item map[string]any) int64 {
	raw, err := json.Marshal(item)
	if err != nil {
		return int64(len(item)*32) + 64
	}
	return int64(len(raw)) + 64
}

// Put freezes one listing and returns the published round. A round that cannot
// hold a single item is refused (errCatalogBrowseCapacity) instead of being
// published half-built.
//
// It truncates at the byte/item budget and reports Incomplete with a reason:
// the stored prefix stays a stable, addressable set of members, and no caller
// may turn it into an exact total.
func (s *catalogBrowseStore) Put(req catalogBrowseRequest, items []map[string]any, incomplete bool, reason string) (*catalogBrowseSnapshot, error) {
	if req.Owner == "" || req.Query == "" {
		return nil, errCatalogBrowseCapacity
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	now := s.nowTime()

	kept := make([]map[string]any, 0, len(items))
	var bytes int64
	truncated := false
	limitItems := s.maxItems
	for _, item := range items {
		if len(kept) >= limitItems {
			truncated = true
			break
		}
		size := browseItemBytes(item)
		if bytes+size > s.maxBytes {
			truncated = true
			break
		}
		kept = append(kept, deepCloneMap(item))
		bytes += size
	}
	// An empty member set is a legitimate listing (an empty library, a filter
	// that matches nothing). It is published as an empty round; only a set that
	// exists but does not fit the byte budget is a capacity problem.
	if truncated && len(kept) == 0 {
		return nil, errCatalogBrowseCapacity
	}
	if truncated {
		incomplete = true
		if reason == "" {
			if len(kept) >= limitItems {
				reason = catalogBrowsePartialItemLimit
			} else {
				reason = catalogBrowsePartialByteLimit
			}
		}
	}
	if !s.evictLocked(now, bytes, 1) {
		return nil, errCatalogBrowseCapacity
	}

	s.seq++
	alias := ""
	if req.Alias != nil {
		alias = req.Alias(browseMemberIDs(kept))
	}
	snap := &catalogBrowseSnapshot{
		id:            randomHex(16),
		owner:         req.Owner,
		query:         req.Query,
		policy:        req.Policy,
		view:          req.View,
		alias:         alias,
		items:         kept,
		bytes:         bytes,
		incomplete:    incomplete,
		partialReason: reason,
		createdAt:     now,
		expiresAt:     now.Add(s.timeoutLocked()),
		seq:           s.seq,
	}
	s.entries[snap.id] = snap
	s.bytes += bytes
	s.setImplicitLocked(req, snap.id)
	return snap, nil
}

// setImplicitLocked points the owner+query key at the newest round, bounded by
// catalogBrowseImplicitCap so a client that never reuses a round cannot grow
// the map.
func (s *catalogBrowseStore) setImplicitLocked(req catalogBrowseRequest, id string) {
	key := req.Owner + "\x00" + req.Query
	if _, exists := s.implicit[key]; !exists && len(s.implicit) >= catalogBrowseImplicitCap {
		var oldestKey string
		var oldestSeq uint64
		for candidate := range s.implicit {
			snap := s.entries[s.implicit[candidate]]
			if snap == nil {
				delete(s.implicit, candidate)
				continue
			}
			if oldestKey == "" || snap.seq < oldestSeq {
				oldestKey, oldestSeq = candidate, snap.seq
			}
		}
		if oldestKey != "" {
			delete(s.implicit, oldestKey)
		}
	}
	s.implicit[key] = id
}

// matchLocked validates one resolved snapshot against the caller's identity.
// A round is only served while the caller's permissions, its content view and
// its alias families still describe the frozen members; anything else is a
// changed round, never a silently re-scanned page.
func (s *catalogBrowseStore) matchLocked(snap *catalogBrowseSnapshot, req catalogBrowseRequest, now time.Time) catalogBrowseStatus {
	if !now.Before(snap.expiresAt) {
		s.dropLocked(snap.id)
		return catalogBrowseExpired
	}
	if snap.owner != req.Owner || snap.query != req.Query {
		return catalogBrowseMismatch
	}
	if snap.policy != req.Policy || snap.view != req.View {
		return catalogBrowseChanged
	}
	if req.Alias != nil && snap.alias != req.Alias(browseMemberIDs(snap.items)) {
		return catalogBrowseChanged
	}
	return catalogBrowseOK
}

// pageOf clones the requested window. A start past the end returns an empty
// page with the frozen total, which is what "this round has no more members"
// looks like; it never re-opens the round for more candidates.
func (s *catalogBrowseStore) pageOfLocked(snap *catalogBrowseSnapshot, start, limit int) catalogBrowseView {
	total := len(snap.items)
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := total
	if limit > 0 && limit < end-start {
		end = start + limit
	}
	return catalogBrowseView{
		ID:            snap.id,
		Items:         cloneBrowseItems(snap.items[start:end]),
		Total:         total,
		StartIndex:    start,
		Incomplete:    snap.incomplete,
		PartialReason: snap.partialReason,
		ExpiresAt:     snap.expiresAt,
	}
}

// Lookup resolves an explicit round id and returns the requested page.
func (s *catalogBrowseStore) Lookup(id string, req catalogBrowseRequest, start, limit int) (catalogBrowseView, catalogBrowseStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	now := s.nowTime()
	snap, ok := s.entries[id]
	if !ok || id == "" {
		return catalogBrowseView{}, catalogBrowseExpired
	}
	if status := s.matchLocked(snap, req, now); status != catalogBrowseOK {
		return catalogBrowseView{}, status
	}
	return s.pageOfLocked(snap, start, limit), catalogBrowseOK
}

// LookupImplicit resolves the active round for an owner+query, for clients that
// page with StartIndex only.
func (s *catalogBrowseStore) LookupImplicit(req catalogBrowseRequest, start, limit int) (catalogBrowseView, catalogBrowseStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	now := s.nowTime()
	id, ok := s.implicit[req.Owner+"\x00"+req.Query]
	if !ok {
		return catalogBrowseView{}, catalogBrowseRequired
	}
	snap, ok := s.entries[id]
	if !ok {
		delete(s.implicit, req.Owner+"\x00"+req.Query)
		return catalogBrowseView{}, catalogBrowseExpired
	}
	if status := s.matchLocked(snap, req, now); status != catalogBrowseOK {
		return catalogBrowseView{}, status
	}
	return s.pageOfLocked(snap, start, limit), catalogBrowseOK
}

// Drop forgets one round, e.g. when a client explicitly refreshes.
func (s *catalogBrowseStore) Drop(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	s.dropLocked(id)
}

func (s *catalogBrowseStore) Stats() catalogBrowseStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	stats := catalogBrowseStats{Entries: len(s.entries), Bytes: s.bytes, Implicit: len(s.implicit)}
	for _, snap := range s.entries {
		if stats.OldestTime.IsZero() || snap.createdAt.Before(stats.OldestTime) {
			stats.OldestTime = snap.createdAt
		}
	}
	return stats
}
