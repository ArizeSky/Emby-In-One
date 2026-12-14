package backend

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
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
	// Rounds are per owner and query; several users paging at once each hold
	// their own. The byte ceiling bounds memory.
	catalogBrowseMaxEntries = 64
	catalogBrowseMaxBytes   = 64 << 20
	catalogBrowseMaxItems   = 50000
	catalogBrowseTTL        = 5 * time.Minute
	// Implicit rounds serve clients that page with StartIndex only. They are
	// keyed by owner+query, so one browser tab per query is the documented
	// limit; the cap only bounds memory, it does not promise window isolation.
	catalogBrowseImplicitCap = 64
	// catalogBrowseMaxAliasRelated bounds the related identity ids a round keeps
	// for its digest (currently the series of its episode/season members). The
	// full family of those series is what changes when two series copies merge,
	// so they must be part of the recorded digest; a cap keeps a pathological
	// round (one series per member) bounded at roughly 450 KiB. A round above the
	// cap cannot prove its full digest and is conservatively invalidated when the
	// alias generation moves.
	catalogBrowseMaxAliasRelated = 8192
)

// Partial reasons are diagnostic. They never turn a truncated round into a
// complete one; callers key behaviour off catalogBrowseView.Incomplete.
const (
	catalogBrowsePartialByteLimit = "browse-byte-limit"
	catalogBrowsePartialItemLimit = "browse-item-limit"
	// Two frozen members became one alias family while the round was built.
	catalogBrowsePartialFamilyMerged = "browse-family-merged"
)

var errCatalogBrowseCapacity = errors.New("catalog browse round cannot be stored")
var errCatalogBrowseBuildChanged = errors.New("catalog browse aliases changed during candidate collection")

// catalogBrowseAliasUnverifiable is a digest sentinel that can never equal a
// recorded digest. A round whose related-identity list had to be truncated does
// not cover every family its members depend on, so a moved generation cannot be
// confirmed as unrelated: it is refused instead of served with a possibly stale
// order.
const catalogBrowseAliasUnverifiable = "alias-unverifiable"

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
	// A session digest scopes implicit rounds when there is no device ID.
	ImplicitSession string
	// View is the content-view digest: which upstream account (clientUserID)
	// answered for each server the round was frozen from. Temporary online state
	// is excluded on purpose, but replacing the upstream account changes it, so
	// every round built under the previous account is invalidated immediately.
	View string
	// Alias recomputes the alias-family digest of the frozen members and their
	// related identity ids, so two entries that became one logical entry after
	// the round was frozen cannot both appear inside the same round.
	Alias catalogBrowseAliasDigest
	// AliasGeneration, when set, reports a counter that changes whenever any
	// alias family the digest reads may have changed. It is read before the
	// digest is computed, so a recorded generation never claims a newer state
	// than the digest saw; while it is unchanged the digest cannot have moved
	// and recomputing it is skipped. Without it every page recomputes.
	AliasGeneration func() uint64
	// AliasChangedSince, when set, narrows a generation comparison to the alias
	// families of the given ids: it reports whether any of them may have moved
	// after the generation. Without it any generation step counts as a change.
	AliasChangedSince func(gen uint64, ids []string) bool
	// FamilyDuplicates returns the positions of ids whose alias family already
	// appeared earlier in the list. A build that itself discovers copies moves
	// the families of its own members; that alone is not a stale build. When
	// two frozen members have since become one family, the later ones are
	// dropped and the round is published as incomplete; two related series
	// becoming one still refuses the build.
	FamilyDuplicates func(ids []string) []int
	// Captured before collecting the candidates for a new round.
	BuildAliasGeneration *uint64
	BuildParentsCurrent  func() bool
}

func (req *catalogBrowseRequest) recordBuildAliasGeneration() {
	if req.AliasGeneration != nil {
		generation := req.AliasGeneration()
		req.BuildAliasGeneration = &generation
	}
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
	// aliasRelated are the related identity ids (the series of episode/season
	// members) the digest was computed from. They are not members: they are
	// frozen separately so a continuation page can recompute the same digest.
	aliasRelated []string
	// aliasPartial reports that aliasRelated had to be truncated, so the digest
	// is not known to cover every family the members depend on.
	aliasPartial bool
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
	// Build counters expose the first-page build pipeline (review C-03): how
	// many builds actually ran, how many equivalent creations were merged into
	// one of them, how many requests waited for a build slot or a merged build,
	// and how many bounded waits were refused with a retryable error.
	Builds        uint64 `json:"builds"`
	BuildMerged   uint64 `json:"buildMerged"`
	BuildWaits    uint64 `json:"buildWaits"`
	BuildRejected uint64 `json:"buildRejected"`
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
	// builds coordinates new-round creation: equivalent concurrent creations
	// share one build and build concurrency has a hard ceiling (review C-03).
	builds catalogBrowseBuildCoordinator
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
	if needBytes > s.maxBytes || needEntries > s.maxEntries {
		return false
	}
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
	// A member's own alias family is not the only identity it depends on: an
	// episode is deduplicated through its parent series family, and two series
	// copies can merge while the frozen episode bytes stay identical. The round
	// digest has to cover those related families too, or a round frozen before
	// the series merge keeps serving both episodes while a fresh listing already
	// serves one (review C-02: root rounds carry no container RelatedIDs, so the
	// member alias digest alone cannot see a series-level identity merge).
	//
	// Related ids are collected from the kept members only, never from items the
	// byte/item budget dropped: the digest is recomputed over the same frozen
	// member set, so both sides must be the same.
	var related []string
	relatedPartial := false
	relatedSeen := map[string]bool{}
	for _, item := range items {
		if len(kept) >= limitItems {
			truncated = true
			break
		}
		member, size := encodeBrowseMember(item)
		seriesID, _ := item["SeriesId"].(string)
		seriesID = strings.TrimSpace(seriesID)
		newRelated := req.Alias != nil && seriesID != "" && !relatedSeen[seriesID]
		if newRelated && len(related) < catalogBrowseMaxAliasRelated {
			size += int64(len(seriesID)) + 16
		}
		if bytes+size > limitBytes {
			truncated = true
			break
		}
		kept = append(kept, member)
		bytes += size
		if !newRelated {
			continue
		}
		if len(related) >= catalogBrowseMaxAliasRelated {
			relatedPartial = true
			continue
		}
		relatedSeen[seriesID] = true
		related = append(related, seriesID)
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
	var digestIDs []string
	memberIDCount := 0
	if req.Alias != nil {
		if req.AliasGeneration != nil {
			aliasGen, hasAliasGen = req.AliasGeneration(), true
		}
		digestIDs = browseMemberIDs(kept)
		memberIDCount = len(digestIDs)
		if len(related) > 0 {
			digestIDs = append(digestIDs, related...)
		}
		alias = req.Alias(digestIDs)
	}
	// A build only has to be repeated when a family it merged moved while it
	// ran. With the per-family check, a move after the digest was read is left
	// to the lookup path, which recomputes the digest once the generation moved.
	if req.BuildAliasGeneration != nil && hasAliasGen && req.AliasChangedSince != nil {
		if req.AliasChangedSince(*req.BuildAliasGeneration, digestIDs) {
			if req.FamilyDuplicates == nil || len(req.FamilyDuplicates(digestIDs[memberIDCount:])) > 0 {
				return nil, errCatalogBrowseBuildChanged
			}
			if duplicates := req.FamilyDuplicates(digestIDs[:memberIDCount]); len(duplicates) > 0 {
				// Keep the first member of each merged family instead of
				// discarding the whole build: no duplicate is frozen, and the
				// round never claims to be exact. Byte accounting keeps the
				// dropped members, which only overstates the round's size.
				kept = dropBrowseMembers(kept, duplicates)
				incomplete = true
				if reason == "" {
					reason = catalogBrowsePartialFamilyMerged
				}
				digestIDs = append(browseMemberIDs(kept), digestIDs[memberIDCount:]...)
				memberIDCount = len(kept)
				alias = req.Alias(digestIDs)
			}
		}
	}
	// Explicit parent listings can discover new child copies during normal
	// collection. Check the pre-collection parent families outside the store
	// lock. Any subsequent mutation still invalidates the generation below.
	if req.BuildParentsCurrent != nil && !req.BuildParentsCurrent() {
		return nil, errCatalogBrowseBuildChanged
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	now := s.nowTime()
	if req.AliasChangedSince == nil && req.BuildAliasGeneration != nil &&
		(*req.BuildAliasGeneration != aliasGen || req.AliasGeneration() != aliasGen) {
		return nil, errCatalogBrowseBuildChanged
	}
	// The parent families were checked before the digest; only the short window
	// up to this lock is left, and the parents are not among the digest ids.
	if req.BuildParentsCurrent != nil && hasAliasGen && req.AliasGeneration() != aliasGen {
		return nil, errCatalogBrowseBuildChanged
	}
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
		aliasRelated:  related,
		aliasPartial:  relatedPartial,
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
	key := catalogBrowseImplicitKey(req)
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
	related, partial := snap.aliasRelated, snap.aliasPartial
	s.mu.Unlock()

	var gen uint64
	hasGen := req.AliasGeneration != nil
	if hasGen {
		gen = req.AliasGeneration()
	}
	digest := req.Alias(append(browseMemberIDs(frozen), related...))
	if partial && hasGen {
		// The recorded digest does not cover every related family this round
		// depends on (the related list hit its per-round cap). A moved generation
		// may have changed a family that was not recorded, so the round cannot be
		// proven stable: refuse it instead of serving a possibly stale order.
		digest = catalogBrowseAliasUnverifiable
	}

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
	key := catalogBrowseImplicitKey(req)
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
	builds := s.builds.stats()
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
		Builds:           builds.builds,
		BuildMerged:      builds.merged,
		BuildWaits:       builds.waits,
		BuildRejected:    builds.rejected,
	}
	for _, snap := range s.entries {
		if stats.OldestTime.IsZero() || snap.createdAt.Before(stats.OldestTime) {
			stats.OldestTime = snap.createdAt
		}
	}
	return stats
}

// catalogBrowseBuildKeys is the identity two concurrent first-page requests must
// share to reuse one build. It is the same identity a continuation must present:
// owner+query+policy+view. The alias digest is deliberately absent: it is
// recomputed from the ID store on every page and is not a property the request
// chooses.
func catalogBrowseBuildKey(req catalogBrowseRequest) string {
	return catalogBrowseImplicitKey(req) + "\x00" + req.Policy + "\x00" + req.View
}

func catalogBrowseImplicitKey(req catalogBrowseRequest) string {
	return req.Owner + "\x00" + req.ImplicitSession + "\x00" + req.Query
}

// ---------------------------------------------------------------------------
// Concurrent new-round creation
// ---------------------------------------------------------------------------

const (
	// catalogBrowseMaxConcurrentBuilds is the ceiling on listings collected at
	// a time (design 4.7). Each build already fans out to every upstream and
	// holds its decoded candidates, so a cold home screen on a 4-core host
	// peaked at two busy cores and doubled its heap with four builds. The rest
	// wait for a slot with a bounded timeout and otherwise receive a retryable
	// refusal, so a burst of first pages cannot multiply the upstream cost or
	// drive the round store to evict every other reader's round.
	catalogBrowseMaxConcurrentBuilds = 2
	// catalogBrowseBuildWait bounds both waits one first page may spend: waiting
	// for a build slot, and waiting for an equivalent in-flight build it merged
	// into. A request never blocks on another user's build indefinitely.
	catalogBrowseBuildWait = 10 * time.Second
)

// catalogBrowseBuildFlight is one in-flight new-round build that equivalent
// concurrent creations can share. id/ok are written once before done is closed.
type catalogBrowseBuildFlight struct {
	done chan struct{}
	id   string
	ok   bool
}

type catalogBrowseBuildStats struct {
	builds   uint64
	merged   uint64
	waits    uint64
	rejected uint64
}

// catalogBrowseBuildCoordinator is the app-local coordination state for new
// round creation. The zero value is usable: maps, the slot channel and the
// timeout default are created on first use, and the coordinator owns no
// goroutine.
type catalogBrowseBuildCoordinator struct {
	mu      sync.Mutex
	flights map[string]*catalogBrowseBuildFlight
	slots   chan struct{}
	// maxBuilds and wait are test overrides (and future configuration hooks).
	maxBuilds int
	wait      time.Duration
	builds    uint64
	merged    uint64
	waits     uint64
	rejected  uint64
}

func (c *catalogBrowseBuildCoordinator) defaultsLocked() {
	if c.flights == nil {
		c.flights = make(map[string]*catalogBrowseBuildFlight)
	}
	if c.slots == nil {
		limit := c.maxBuilds
		if limit <= 0 {
			limit = catalogBrowseMaxConcurrentBuilds
		}
		c.slots = make(chan struct{}, limit)
	}
}

func (c *catalogBrowseBuildCoordinator) waitTimeoutLocked() time.Duration {
	if c.wait > 0 {
		return c.wait
	}
	return catalogBrowseBuildWait
}

func (c *catalogBrowseBuildCoordinator) stats() catalogBrowseBuildStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return catalogBrowseBuildStats{builds: c.builds, merged: c.merged, waits: c.waits, rejected: c.rejected}
}

func catalogBrowseBuildContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// beginBuild registers the caller as the builder of one new round, joins an
// equivalent in-flight build, or refuses after a bounded wait for a slot.
//
// A follower calls awaitBuild. A leader completes its flight with the published
// round ID before writing a page. It defers completion with an empty ID to
// release the slot even if collection fails or panics.
//
// Equivalent means the full round identity (owner+query+policy+view). It is not
// a cache: only an already-running build is joined. A later first page with the
// same query still starts a new round, which is what an explicit refresh is.
func (s *catalogBrowseStore) beginBuild(ctx context.Context, key string) (flight *catalogBrowseBuildFlight, complete func(string), leader bool, refused bool) {
	c := &s.builds
	c.mu.Lock()
	c.defaultsLocked()
	if existing, ok := c.flights[key]; ok {
		c.merged++
		c.waits++
		c.mu.Unlock()
		return existing, nil, false, false
	}
	flight = &catalogBrowseBuildFlight{done: make(chan struct{})}
	c.flights[key] = flight
	slots := c.slots
	wait := c.waitTimeoutLocked()
	c.mu.Unlock()

	select {
	case slots <- struct{}{}:
	default:
		c.mu.Lock()
		c.waits++
		c.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case slots <- struct{}{}:
			timer.Stop()
		case <-timer.C:
			s.abortBuild(key, flight)
			return nil, nil, false, true
		case <-catalogBrowseBuildContext(ctx).Done():
			timer.Stop()
			s.abortBuild(key, flight)
			return nil, nil, false, true
		}
	}

	c.mu.Lock()
	c.builds++
	c.mu.Unlock()
	completed := false
	return flight, func(id string) {
		if completed {
			return
		}
		completed = true
		s.finishBuild(key, flight, id, id != "")
		<-slots
	}, true, false
}

// abortBuild drops a flight whose leader could not obtain a build slot and wakes
// its followers with a failure they translate into a retryable refusal.
func (s *catalogBrowseStore) abortBuild(key string, flight *catalogBrowseBuildFlight) {
	c := &s.builds
	c.mu.Lock()
	if c.flights[key] == flight {
		delete(c.flights, key)
	}
	c.rejected++
	flight.id, flight.ok = "", false
	c.mu.Unlock()
	close(flight.done)
}

// awaitBuild waits for the equivalent build this request merged into. It returns
// the published round id, or ok=false when the build failed or the bounded wait
// expired; the caller must then answer with a retryable error, never with a
// freshly scanned page.
func (s *catalogBrowseStore) awaitBuild(ctx context.Context, flight *catalogBrowseBuildFlight) (string, bool) {
	c := &s.builds
	c.mu.Lock()
	wait := c.waitTimeoutLocked()
	c.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.id, flight.ok
	case <-timer.C:
		c.mu.Lock()
		c.rejected++
		c.mu.Unlock()
		return "", false
	case <-catalogBrowseBuildContext(ctx).Done():
		c.mu.Lock()
		c.rejected++
		c.mu.Unlock()
		return "", false
	}
}

// finishBuild publishes the result of a leader's build.
// id is empty when the build failed; followers are then refused instead of being
// answered from a page whose response the leader already wrote to its own
// writer.
func (s *catalogBrowseStore) finishBuild(key string, flight *catalogBrowseBuildFlight, id string, ok bool) {
	c := &s.builds
	c.mu.Lock()
	if c.flights[key] == flight {
		delete(c.flights, key)
	}
	flight.id, flight.ok = id, ok
	c.mu.Unlock()
	close(flight.done)
}
