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
// usable and it owns no goroutine. Members are stored as their encoded JSON,
// so nothing can mutate a frozen entry and every page decodes a fresh copy
// that a later overlay (personal UserData) is free to change.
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
	// AliasGeneration, when set, reports a counter that changes whenever any
	// alias family the digest reads may have changed. It is read before the
	// digest is computed, so a recorded generation never claims a newer state
	// than the digest saw; while it is unchanged the digest cannot have moved
	// and recomputing it is skipped. Without it every page recomputes.
	AliasGeneration func() uint64
}

// catalogBrowseMember is one frozen member: its id and its encoded JSON. The
// bytes are never modified after Put, which is what isolates a round from every
// caller; raw is nil only when the item could not be encoded, and decodes back
// to a nil item exactly as a failed JSON clone did.
type catalogBrowseMember struct {
	id  string
	raw []byte
}

// browseMemberIDs lists the frozen member ids a round would recompute a digest
// from. It is the same set at freeze time (the kept members) and at lookup time
// (the stored members), which is what makes the comparison meaningful.
func browseMemberIDs(members []catalogBrowseMember) []string {
	ids := make([]string, 0, len(members))
	for _, member := range members {
		ids = append(ids, member.id)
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
	id     string
	owner  string
	query  string
	policy string
	view   string
	alias  string
	// aliasGen is the generation the alias digest is known to hold at. It only
	// moves forward, and only after a recomputation confirmed the digest.
	aliasGen      uint64
	hasAliasGen   bool
	members       []catalogBrowseMember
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
	// Counters give the freeze/unfreeze path an observable behaviour instead of
	// only a current size: how many rounds were published, evicted by pressure,
	// timed out, refused for capacity, and how lookups resolved (review C-03).
	Created          uint64 `json:"created"`
	Evicted          uint64 `json:"evicted"`
	Expired          uint64 `json:"expired"`
	CapacityRejected uint64 `json:"capacityRejected"`
	LookupHits       uint64 `json:"lookupHits"`
	LookupMisses     uint64 `json:"lookupMisses"`
}

// catalogBrowseStore is the zero-value-usable app-local round store.
type catalogBrowseStore struct {
	mu       sync.Mutex
	entries  map[string]*catalogBrowseSnapshot
	implicit map[string]string
	bytes    int64
	seq      uint64
	// Behaviour counters, guarded by mu (see catalogBrowseStats).
	created          uint64
	evicted          uint64
	expired          uint64
	capacityRejected uint64
	lookupHits       uint64
	lookupMisses     uint64
	now              func() time.Time
	maxEntries       int
	maxBytes         int64
	maxItems         int
	ttl              time.Duration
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
			s.expired++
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
		s.evicted++
	}
	return len(s.entries)+needEntries <= s.maxEntries && s.bytes+needBytes <= s.maxBytes
}

// decodeBrowseMembers produces the independent copy a response gets to mutate.
// It is the same JSON round trip a clone used to perform, so value types and
// fields are unchanged.
func decodeBrowseMembers(members []catalogBrowseMember) []map[string]any {
	if len(members) == 0 {
		return nil
	}
	out := make([]map[string]any, len(members))
	for i, member := range members {
		var decoded map[string]any
		if member.raw != nil {
			_ = json.Unmarshal(member.raw, &decoded)
		}
		out[i] = decoded
	}
	return out
}

// encodeBrowseMember encodes one item once and measures it the way the budget
// counts it: the encoded size plus a small per-item overhead. An item that
// cannot be encoded keeps the historical size estimate and freezes as nil.
func encodeBrowseMember(item map[string]any) (catalogBrowseMember, int64) {
	raw, err := json.Marshal(item)
	if err != nil {
		return catalogBrowseMember{}, int64(len(item)*32) + 64
	}
	return catalogBrowseMember{id: itemID(item), raw: raw}, int64(len(raw)) + 64
}

// browseLimits reads the budget under the lock so encoding can run outside it.
func (s *catalogBrowseStore) browseLimits() (maxItems int, maxBytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	return s.maxItems, s.maxBytes
}

// Put freezes one listing and returns the published round. A round that cannot
// hold a single item is refused (errCatalogBrowseCapacity) instead of being
// published half-built.
//
// It truncates at the byte/item budget and reports Incomplete with a reason:
// the stored prefix stays a stable, addressable set of members, and no caller
// may turn it into an exact total.
//
// Each item is encoded exactly once, outside the lock; only eviction and
// insertion hold it, so other readers never queue behind the encoding.
func (s *catalogBrowseStore) Put(req catalogBrowseRequest, items []map[string]any, incomplete bool, reason string) (*catalogBrowseSnapshot, error) {
	if req.Owner == "" || req.Query == "" {
		s.noteCapacityRejected()
		return nil, errCatalogBrowseCapacity
	}
	limitItems, limitBytes := s.browseLimits()

	kept := make([]catalogBrowseMember, 0, min(len(items), limitItems))
	var bytes int64
	truncated := false
	for _, item := range items {
		if len(kept) >= limitItems {
			truncated = true
			break
		}
		member, size := encodeBrowseMember(item)
		if bytes+size > limitBytes {
			truncated = true
			break
		}
		kept = append(kept, member)
		bytes += size
	}
	// An empty member set is a legitimate listing (an empty library, a filter
	// that matches nothing). It is published as an empty round; only a set that
	// exists but does not fit the byte budget is a capacity problem.
	if truncated && len(kept) == 0 {
		s.noteCapacityRejected()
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
	// The alias digest reads the ID store, not the round store; computing it
	// before taking the lock keeps the two locks unnested.
	alias := ""
	var aliasGen uint64
	hasAliasGen := false
	if req.Alias != nil {
		if req.AliasGeneration != nil {
			aliasGen, hasAliasGen = req.AliasGeneration(), true
		}
		alias = req.Alias(browseMemberIDs(kept))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	now := s.nowTime()
	if !s.evictLocked(now, bytes, 1) {
		s.capacityRejected++
		return nil, errCatalogBrowseCapacity
	}

	s.seq++
	snap := &catalogBrowseSnapshot{
		id:            randomHex(16),
		owner:         req.Owner,
		query:         req.Query,
		policy:        req.Policy,
		view:          req.View,
		alias:         alias,
		aliasGen:      aliasGen,
		hasAliasGen:   hasAliasGen,
		members:       kept,
		bytes:         bytes,
		incomplete:    incomplete,
		partialReason: reason,
		createdAt:     now,
		expiresAt:     now.Add(s.timeoutLocked()),
		seq:           s.seq,
	}
	s.entries[snap.id] = snap
	s.bytes += bytes
	s.created++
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

// matchLocked validates one resolved snapshot against the caller's identity,
// permissions and content view. The alias families are checked separately (see
// resolveWindow) because recomputing them must not hold the store lock.
// Anything that no longer matches is a changed round, never a silently
// re-scanned page.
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
	return catalogBrowseOK
}

// aliasCurrentLocked reports whether the round's alias digest is known to be
// current without recomputing it: the caller does not verify aliases, or the
// generation recorded with the digest is still the store's generation.
func aliasCurrentLocked(snap *catalogBrowseSnapshot, req catalogBrowseRequest) bool {
	if req.Alias == nil {
		return true
	}
	return req.AliasGeneration != nil && snap.hasAliasGen && req.AliasGeneration() == snap.aliasGen
}

// pageOfLocked selects the requested window. A start past the end returns an
// empty page with the frozen total, which is what "this round has no more
// members" looks like; it never re-opens the round for more candidates.
//
// It returns the window's encoded members instead of decoded items: the bytes
// are immutable, so the caller decodes them after releasing the lock.
func (s *catalogBrowseStore) pageOfLocked(snap *catalogBrowseSnapshot, start, limit int) (catalogBrowseView, []catalogBrowseMember) {
	total := len(snap.members)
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
		Total:         total,
		StartIndex:    start,
		Incomplete:    snap.incomplete,
		PartialReason: snap.partialReason,
		ExpiresAt:     snap.expiresAt,
	}, snap.members[start:end]
}

// decodedPage finishes a page outside the lock.
func decodedPage(view catalogBrowseView, members []catalogBrowseMember) (catalogBrowseView, catalogBrowseStatus) {
	view.Items = decodeBrowseMembers(members)
	return view, catalogBrowseOK
}

// Lookup resolves an explicit round id and returns the requested page.
func (s *catalogBrowseStore) Lookup(id string, req catalogBrowseRequest, start, limit int) (catalogBrowseView, catalogBrowseStatus) {
	view, members, status := s.lookupWindow(id, req, start, limit)
	s.noteLookup(status == catalogBrowseOK)
	if status != catalogBrowseOK {
		return catalogBrowseView{}, status
	}
	return decodedPage(view, members)
}

func (s *catalogBrowseStore) lookupWindow(id string, req catalogBrowseRequest, start, limit int) (catalogBrowseView, []catalogBrowseMember, catalogBrowseStatus) {
	return s.resolveWindow(req, start, limit, func() (*catalogBrowseSnapshot, catalogBrowseStatus) {
		snap, ok := s.entries[id]
		if !ok || id == "" {
			return nil, catalogBrowseExpired
		}
		return snap, catalogBrowseOK
	})
}

// resolveWindow locates a round (locate runs under the lock), validates it and
// selects the page window. When the alias digest is not known to be current it
// is recomputed with the lock released, then the round is re-validated: it may
// have been dropped, evicted or expired meanwhile. A digest that differs from
// the frozen one is a changed round; a confirmed one records the generation
// read before the recomputation, so later pages can skip it.
func (s *catalogBrowseStore) resolveWindow(req catalogBrowseRequest, start, limit int, locate func() (*catalogBrowseSnapshot, catalogBrowseStatus)) (catalogBrowseView, []catalogBrowseMember, catalogBrowseStatus) {
	s.mu.Lock()
	s.ensureLocked()
	snap, status := locate()
	if status == catalogBrowseOK {
		status = s.matchLocked(snap, req, s.nowTime())
	}
	if status != catalogBrowseOK {
		s.mu.Unlock()
		return catalogBrowseView{}, nil, status
	}
	if aliasCurrentLocked(snap, req) {
		view, members := s.pageOfLocked(snap, start, limit)
		s.mu.Unlock()
		return view, members, catalogBrowseOK
	}
	frozen, recorded := snap.members, snap.alias
	s.mu.Unlock()

	var gen uint64
	hasGen := req.AliasGeneration != nil
	if hasGen {
		gen = req.AliasGeneration()
	}
	digest := req.Alias(browseMemberIDs(frozen))

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[snap.id] != snap {
		return catalogBrowseView{}, nil, catalogBrowseExpired
	}
	if !s.nowTime().Before(snap.expiresAt) {
		s.dropLocked(snap.id)
		return catalogBrowseView{}, nil, catalogBrowseExpired
	}
	if digest != recorded {
		return catalogBrowseView{}, nil, catalogBrowseChanged
	}
	if hasGen && (!snap.hasAliasGen || gen > snap.aliasGen) {
		snap.aliasGen, snap.hasAliasGen = gen, true
	}
	view, members := s.pageOfLocked(snap, start, limit)
	return view, members, catalogBrowseOK
}

// LookupImplicit resolves the active round for an owner+query, for clients that
// page with StartIndex only.
func (s *catalogBrowseStore) LookupImplicit(req catalogBrowseRequest, start, limit int) (catalogBrowseView, catalogBrowseStatus) {
	view, members, status := s.lookupImplicitWindow(req, start, limit)
	s.noteLookup(status == catalogBrowseOK)
	if status != catalogBrowseOK {
		return catalogBrowseView{}, status
	}
	return decodedPage(view, members)
}

func (s *catalogBrowseStore) lookupImplicitWindow(req catalogBrowseRequest, start, limit int) (catalogBrowseView, []catalogBrowseMember, catalogBrowseStatus) {
	key := req.Owner + "\x00" + req.Query
	return s.resolveWindow(req, start, limit, func() (*catalogBrowseSnapshot, catalogBrowseStatus) {
		id, ok := s.implicit[key]
		if !ok {
			return nil, catalogBrowseRequired
		}
		snap, ok := s.entries[id]
		if !ok {
			delete(s.implicit, key)
			return nil, catalogBrowseExpired
		}
		return snap, catalogBrowseOK
	})
}

// Drop forgets one round, e.g. when a client explicitly refreshes.
// noteCapacityRejected counts a refused publish outside the main lock section
// (the early refusals happen before the store lock is taken).
func (s *catalogBrowseStore) noteCapacityRejected() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	s.capacityRejected++
}

// noteLookup records one resolved lookup. It runs after the response data was
// selected, so it cannot affect the outcome.
func (s *catalogBrowseStore) noteLookup(ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	if ok {
		s.lookupHits++
	} else {
		s.lookupMisses++
	}
}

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
	stats := catalogBrowseStats{
		Entries:          len(s.entries),
		Bytes:            s.bytes,
		Implicit:         len(s.implicit),
		Created:          s.created,
		Evicted:          s.evicted,
		Expired:          s.expired,
		CapacityRejected: s.capacityRejected,
		LookupHits:       s.lookupHits,
		LookupMisses:     s.lookupMisses,
	}
	for _, snap := range s.entries {
		if stats.OldestTime.IsZero() || snap.createdAt.Before(stats.OldestTime) {
			stats.OldestTime = snap.createdAt
		}
	}
	return stats
}
