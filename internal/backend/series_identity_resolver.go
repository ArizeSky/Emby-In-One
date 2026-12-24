package backend

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The series identity resolver completes parent-series identity before any
// episode signature is computed (design §3.1/§3.2). It never fails a request:
// whatever could not be confirmed only makes the resolution partial, and the
// caller keeps those episodes separate behind the existing incomplete-results
// marker.
const (
	// seriesIdentityMetadataChunkSize is the largest Ids list sent per batch.
	seriesIdentityMetadataChunkSize = 100
	// seriesIdentityDiscoverySeriesLimit bounds how many referenced series
	// families one request may look for copies of.
	seriesIdentityDiscoverySeriesLimit = 8
	// seriesIdentityDiscoveryAttemptLimit bounds the provider-id discovery HTTP
	// attempts one request may spend.
	seriesIdentityDiscoveryAttemptLimit = 16
	// seriesIdentityDiscoveryPageSize is the page size (and the "may be more"
	// signal) of one provider-id discovery query.
	seriesIdentityDiscoveryPageSize = 100
	// seriesIdentityClusterMemberLimit caps how many copies of one series are
	// linked in a single resolution. Larger families are left untouched: an
	// unbounded family is worse than an unfinished one.
	seriesIdentityClusterMemberLimit = 16
	// seriesIdentityViewDigestVersion invalidates cached records when the shape
	// of the view digest changes.
	seriesIdentityViewDigestVersion = "series-identity-view-v1"
)

// Machine-readable reason classes for seriesIdentityResolution.Reason.
const (
	seriesResolutionReasonOK          = "ok"
	seriesResolutionReasonBudget      = "budget"
	seriesResolutionReasonUpstream    = "upstream"
	seriesResolutionReasonTruncated   = "truncated"
	seriesResolutionReasonNoProviders = "no-providers"
)

// seriesIdentityResolution reports how complete the series identity work for
// one request is. ParentFactsComplete is enough to dedupe the current
// candidate list; DiscoveryComplete also proves the copy search finished, which
// a later exact total needs.
type seriesIdentityResolution struct {
	ParentFactsComplete bool
	DiscoveryComplete   bool
	Reason              string
}

func seriesIdentityResolutionOK() seriesIdentityResolution {
	return seriesIdentityResolution{
		ParentFactsComplete: true,
		DiscoveryComplete:   true,
		Reason:              seriesResolutionReasonOK,
	}
}

// requestCatalogBudget returns the shared per-request upstream budget. The
// catalog handlers already created it for the candidate scan, so series
// completion spends from the same total instead of granting itself a new one.
func requestCatalogBudget(reqCtx *RequestContext) *catalogRequestBudget {
	if reqCtx != nil && reqCtx.Parental != nil && reqCtx.Parental.catalog != nil {
		return reqCtx.Parental.catalog
	}
	return newCatalogRequestBudget()
}

type seriesIdentityKey struct {
	serverID   string
	originalID string
}

type seriesIdentityMember struct {
	key       seriesIdentityKey
	facts     dedupFacts
	virtualID string
}

type seriesIdentityResolver struct {
	app    *App
	ctx    context.Context
	reqCtx *RequestContext
	budget *catalogRequestBudget
	now    time.Time
	batch  *idWriteBatch

	// clients holds only the upstreams this request may use; discovery never
	// asks a server the account is not granted or that aggregation excluded.
	clients map[string]*UpstreamClient
	digests map[string]string
	// knownFacts keeps the facts this resolution verified for physical series,
	// so a discovery candidate is checked against the whole known family.
	knownFacts map[seriesIdentityKey]dedupFacts

	parentFactsIncomplete bool
	discoveryIncomplete   bool
	budgetExhausted       bool
	upstreamFailed        bool
	truncated             bool
	noProviders           bool
}

func newSeriesIdentityResolver(a *App, ctx context.Context, reqCtx *RequestContext, budget *catalogRequestBudget) *seriesIdentityResolver {
	if ctx == nil {
		ctx = context.Background()
	}
	if budget == nil {
		budget = newCatalogRequestBudget()
	}
	resolver := &seriesIdentityResolver{
		app:        a,
		ctx:        ctx,
		reqCtx:     reqCtx,
		budget:     budget,
		now:        time.Now(),
		clients:    map[string]*UpstreamClient{},
		digests:    map[string]string{},
		knownFacts: map[seriesIdentityKey]dedupFacts{},
	}
	if a != nil && a.Upstream != nil {
		for _, client := range a.allowedClients(reqCtx) {
			if client != nil && client.ID != "" {
				resolver.clients[client.ID] = client
			}
		}
	}
	return resolver
}

// ensureEpisodeSeriesIdentities resolves the parent series of every Episode in
// results, links the copies that the existing judgement confirms, and registers
// them in one IDStore write batch. It must run in the request orchestration
// layer before any episode signature is computed (design §3.1/§3.4).
func (a *App) ensureEpisodeSeriesIdentities(ctx context.Context, reqCtx *RequestContext, results []upstreamItemsResult, budget *catalogRequestBudget) seriesIdentityResolution {
	if a == nil || a.IDStore == nil {
		return seriesIdentityResolutionOK()
	}
	referenced := referencedEpisodeSeries(results)
	fromResponse := responseSeriesFacts(results)
	if len(referenced) == 0 && len(fromResponse) == 0 {
		// Nothing in this response needs a parent series: no upstream call and
		// no budget spend.
		return seriesIdentityResolutionOK()
	}

	resolver := newSeriesIdentityResolver(a, ctx, reqCtx, budget)
	resolver.batch = a.IDStore.beginWriteBatch()
	defer resolver.batch.commit()

	facts, complete := resolver.resolveParentFacts(referenced, fromResponse)
	resolver.knownFacts = facts
	if !complete {
		resolver.parentFactsIncomplete = true
		// A referenced series whose facts stayed unknown could not be searched,
		// so the copy search is not complete either.
		resolver.discoveryIncomplete = true
	}
	members, byKey := resolver.membersFromFacts(facts)
	resolver.registerSeriesFamilies(groupSeriesMembers(members))

	// Copy discovery only concerns series this response actually references as
	// an episode parent; a plain series list needs no provider scan. A family
	// that already has several known copies is still searched: the number of
	// copies already in SQLite is not evidence that no further copy exists
	// (review R6).
	targets := make([]*seriesIdentityMember, 0, len(referenced))
	for _, key := range referenced {
		member, ok := byKey[key]
		if !ok {
			continue
		}
		if member.virtualID == "" {
			member.virtualID = resolver.batch.GetOrCreateVirtualID(key.originalID, key.serverID)
		}
		targets = append(targets, member)
	}
	resolver.discoverSeriesCopies(targets)
	return resolver.resolution()
}

// ensureSeriesRouteIdentity completes the identity of the one series a
// /Shows/{id}/... route points at. It runs before collectAllowedInstances so a
// copy that only provider ids reveal still contributes its episodes to the
// route.
func (a *App) ensureSeriesRouteIdentity(ctx context.Context, reqCtx *RequestContext, virtualSeriesID string, budget *catalogRequestBudget) seriesIdentityResolution {
	if a == nil || a.IDStore == nil || strings.TrimSpace(virtualSeriesID) == "" {
		return seriesIdentityResolutionOK()
	}
	resolved, status := a.resolveRouteForRequest(reqCtx, virtualSeriesID)
	if status != 0 || resolved == nil || resolved.Client == nil || resolved.ServerID == "" || resolved.OriginalID == "" {
		return seriesIdentityResolutionOK()
	}

	resolver := newSeriesIdentityResolver(a, ctx, reqCtx, budget)
	resolver.batch = a.IDStore.beginWriteBatch()
	defer resolver.batch.commit()

	key := seriesIdentityKey{serverID: resolved.ServerID, originalID: resolved.OriginalID}
	facts, complete := resolver.resolveParentFacts([]seriesIdentityKey{key}, nil)
	if !complete {
		resolver.parentFactsIncomplete = true
		resolver.discoveryIncomplete = true
		return resolver.resolution()
	}
	member := &seriesIdentityMember{key: key, facts: facts[key], virtualID: resolver.batch.GetOrCreateVirtualID(key.originalID, key.serverID)}
	resolver.knownFacts = facts
	resolver.discoverSeriesCopies([]*seriesIdentityMember{member})
	return resolver.resolution()
}

func (r *seriesIdentityResolver) resolution() seriesIdentityResolution {
	return seriesIdentityResolution{
		ParentFactsComplete: !r.parentFactsIncomplete,
		DiscoveryComplete:   !r.discoveryIncomplete,
		Reason:              r.reason(),
	}
}

func (s seriesIdentityResolution) showListIncomplete() bool {
	if !s.ParentFactsComplete {
		return true
	}
	switch s.Reason {
	case seriesResolutionReasonUpstream, seriesResolutionReasonTruncated, seriesResolutionReasonBudget:
		return !s.DiscoveryComplete
	default:
		// A series without provider IDs has no provider search to finish.
		return false
	}
}

func (r *seriesIdentityResolver) reason() string {
	switch {
	case r.budgetExhausted:
		return seriesResolutionReasonBudget
	case r.upstreamFailed:
		return seriesResolutionReasonUpstream
	case r.truncated:
		return seriesResolutionReasonTruncated
	case r.noProviders:
		return seriesResolutionReasonNoProviders
	}
	return seriesResolutionReasonOK
}

// referencedEpisodeSeries collects the distinct (server, SeriesId) pairs of the
// Episode rows in this response: those are the parents whose facts must be
// complete before an episode signature is trusted.
func referencedEpisodeSeries(results []upstreamItemsResult) []seriesIdentityKey {
	seen := map[seriesIdentityKey]bool{}
	out := make([]seriesIdentityKey, 0)
	for _, result := range results {
		if result.ServerID == "" {
			continue
		}
		for _, item := range result.Items {
			if typ, _ := item["Type"].(string); typ != "Episode" {
				continue
			}
			seriesID, _ := item["SeriesId"].(string)
			seriesID = strings.TrimSpace(seriesID)
			if seriesID == "" {
				continue
			}
			key := seriesIdentityKey{serverID: result.ServerID, originalID: seriesID}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, key)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].serverID != out[j].serverID {
			return out[i].serverID < out[j].serverID
		}
		return out[i].originalID < out[j].originalID
	})
	return out
}

// responseSeriesFacts reuses Series DTOs the response already carries, keyed by
// their physical identity. A row without an Id or with another type is ignored.
func responseSeriesFacts(results []upstreamItemsResult) map[seriesIdentityKey]dedupFacts {
	facts := map[seriesIdentityKey]dedupFacts{}
	for _, result := range results {
		if result.ServerID == "" {
			continue
		}
		for _, item := range result.Items {
			if typ, _ := item["Type"].(string); typ != "Series" {
				continue
			}
			id, _ := item["Id"].(string)
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			facts[seriesIdentityKey{serverID: result.ServerID, originalID: id}] = dedupFactsOf(item)
		}
	}
	return facts
}

// resolveParentFacts fills the facts of every referenced series from the
// response, the App cache or one bounded batch query per server. The second
// result reports whether every referenced series ended up with facts.
func (r *seriesIdentityResolver) resolveParentFacts(referenced []seriesIdentityKey, fromResponse map[seriesIdentityKey]dedupFacts) (map[seriesIdentityKey]dedupFacts, bool) {
	facts := make(map[seriesIdentityKey]dedupFacts, len(referenced)+len(fromResponse))
	for key, value := range fromResponse {
		facts[key] = value
	}
	seen := make(map[seriesIdentityKey]bool, len(referenced))
	missing := make([]seriesIdentityKey, 0, len(referenced))
	for _, key := range referenced {
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, ok := facts[key]; ok {
			continue
		}
		client := r.clients[key.serverID]
		if client == nil {
			// The response referenced a parent on a server this request may not
			// query; the facts stay unknown rather than guessed.
			r.upstreamFailed = true
			continue
		}
		cacheKey := seriesMetadataCacheKey(key, r.viewDigest(client))
		entry, ok := r.app.seriesMetadata.lookup(cacheKey, r.now)
		if !ok {
			missing = append(missing, key)
			continue
		}
		switch entry.status {
		case seriesMetadataCachePositive:
			facts[key] = entry.facts
		case seriesMetadataCacheNegative:
			r.upstreamFailed = true
		}
	}

	if len(missing) > 0 {
		byServer := map[string][]string{}
		for _, key := range missing {
			byServer[key.serverID] = append(byServer[key.serverID], key.originalID)
		}
		servers := make([]string, 0, len(byServer))
		for serverID := range byServer {
			servers = append(servers, serverID)
		}
		sort.Strings(servers)
		stopped := false
		for _, serverID := range servers {
			if stopped {
				break
			}
			client := r.clients[serverID]
			if client == nil {
				continue
			}
			ids := byServer[serverID]
			sort.Strings(ids)
			for start := 0; start < len(ids); start += seriesIdentityMetadataChunkSize {
				if stopped {
					break
				}
				end := min(start+seriesIdentityMetadataChunkSize, len(ids))
				if !r.budget.tryAcquire() {
					r.budgetExhausted = true
					stopped = true
					break
				}
				r.fetchParentFactsChunk(client, ids[start:end], facts)
			}
		}
	}

	complete := true
	for key := range seen {
		if _, ok := facts[key]; !ok {
			complete = false
			break
		}
	}
	return facts, complete
}

// fetchParentFactsChunk reads one batch of parent Series DTOs. A returned row is
// accepted only when its Id was requested and its Type is Series, because an
// upstream may ignore Ids, answer a different type, or return extra rows.
func (r *seriesIdentityResolver) fetchParentFactsChunk(client *UpstreamClient, ids []string, facts map[seriesIdentityKey]dedupFacts) {
	query := url.Values{}
	query.Set("Ids", strings.Join(ids, ","))
	query.Set("Fields", "ProviderIds,ProductionYear,Name,Type")
	query.Set("EnableTotalRecordCount", "false")
	payload, err := client.RequestJSON(r.ctx, r.reqCtx, r.app.Identity, http.MethodGet, "/Items", query, nil)
	if err != nil {
		// Tolerated for this chunk: the facts stay unknown, so this is never
		// counted as a successful lookup.
		r.upstreamFailed = true
		r.storeNegativeParentFacts(client, ids)
		return
	}
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	accepted := make(map[string]dedupFacts, len(ids))
	for _, item := range asItems(payload) {
		id, _ := item["Id"].(string)
		id = strings.TrimSpace(id)
		if !requested[id] {
			continue
		}
		if typ, _ := item["Type"].(string); typ != "Series" {
			continue
		}
		accepted[id] = dedupFactsOf(item)
	}
	for _, id := range ids {
		if values, ok := accepted[id]; ok {
			key := seriesIdentityKey{serverID: client.ID, originalID: id}
			facts[key] = values
			r.app.seriesMetadata.store(seriesMetadataCacheKey(key, r.viewDigest(client)), values, seriesMetadataCachePositive, r.now)
			continue
		}
		r.upstreamFailed = true
		r.storeNegativeParentFacts(client, []string{id})
	}
}

func (r *seriesIdentityResolver) storeNegativeParentFacts(client *UpstreamClient, ids []string) {
	for _, id := range ids {
		key := seriesIdentityKey{serverID: client.ID, originalID: id}
		r.app.seriesMetadata.store(seriesMetadataCacheKey(key, r.viewDigest(client)), dedupFacts{}, seriesMetadataCacheNegative, r.now)
	}
}

// membersFromFacts builds the deterministic member list: the identity judgement
// must not depend on map iteration order.
func (r *seriesIdentityResolver) membersFromFacts(facts map[seriesIdentityKey]dedupFacts) ([]*seriesIdentityMember, map[seriesIdentityKey]*seriesIdentityMember) {
	keys := make([]seriesIdentityKey, 0, len(facts))
	for key := range facts {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].serverID != keys[j].serverID {
			return keys[i].serverID < keys[j].serverID
		}
		return keys[i].originalID < keys[j].originalID
	})
	members := make([]*seriesIdentityMember, 0, len(keys))
	index := make(map[seriesIdentityKey]*seriesIdentityMember, len(keys))
	for _, key := range keys {
		member := &seriesIdentityMember{key: key, facts: facts[key]}
		members = append(members, member)
		index[key] = member
	}
	return members, index
}

// groupSeriesMembers unions physical series that the existing judgement
// confirms. Two clusters are only joined when no server appears on both sides
// (two copies on one server keep their own seasons) and no cross pair reports a
// strong-evidence conflict: a name/year intermediate may not bridge three
// series whose provider ids contradict each other (design §3.3).
func groupSeriesMembers(members []*seriesIdentityMember) [][]*seriesIdentityMember {
	if len(members) < 2 {
		return nil
	}
	parent := make([]int, len(members))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(index int) int {
		for parent[index] != index {
			parent[index] = parent[parent[index]]
			index = parent[index]
		}
		return index
	}
	// Each root keeps its members' indices in ascending order, so a cluster is
	// read without rescanning every member (which made grouping quadratic).
	rootIndices := make([][]int, len(members))
	for i := range rootIndices {
		rootIndices[i] = []int{i}
	}
	union := func(left, right int) {
		leftRoot, rightRoot := find(left), find(right)
		if leftRoot == rightRoot {
			return
		}
		if rightRoot < leftRoot {
			leftRoot, rightRoot = rightRoot, leftRoot
		}
		parent[rightRoot] = leftRoot
		rootIndices[leftRoot] = mergeSortedIndices(rootIndices[leftRoot], rootIndices[rightRoot])
		rootIndices[rightRoot] = nil
	}
	clusterMembers := func(root int) []*seriesIdentityMember {
		out := make([]*seriesIdentityMember, 0, len(rootIndices[root]))
		for _, index := range rootIndices[root] {
			out = append(out, members[index])
		}
		return out
	}

	providerIndex := map[string][]int{}
	nameIndex := map[string][]int{}
	for index, member := range members {
		for provider, providerID := range member.facts.providers {
			bucket := providerBucketKey(member.facts, provider, providerID)
			providerIndex[bucket] = append(providerIndex[bucket], index)
		}
		// Index every named member: the existing judgement allows the title/year
		// fallback when only one side carries providers, and it alone decides
		// whether that fallback is allowed. Indexing provider-less members only
		// would hide the one-sided pair from the candidate search.
		if member.facts.name != "" {
			nameIndex[member.facts.name] = append(nameIndex[member.facts.name], index)
		}
	}

	for index, member := range members {
		candidates := make([]int, 0, 2)
		seen := map[int]bool{}
		add := func(bucket []int) {
			for _, candidate := range bucket {
				if candidate >= index || seen[candidate] {
					continue
				}
				seen[candidate] = true
				candidates = append(candidates, candidate)
			}
		}
		for provider, providerID := range member.facts.providers {
			add(providerIndex[providerBucketKey(member.facts, provider, providerID)])
		}
		add(nameIndex[member.facts.name])
		sort.Ints(candidates)
		for _, candidate := range candidates {
			if find(index) == find(candidate) {
				continue
			}
			if !movieSeriesMatch(member.facts, members[candidate].facts) {
				continue
			}
			if !seriesClustersCompatible(clusterMembers(find(index)), clusterMembers(find(candidate))) {
				continue
			}
			union(index, candidate)
		}
	}

	clusters := make([][]*seriesIdentityMember, 0)
	seenRoots := map[int]bool{}
	roots := make([]int, 0, len(members))
	for index := range members {
		root := find(index)
		if seenRoots[root] {
			continue
		}
		seenRoots[root] = true
		roots = append(roots, root)
	}
	sort.Ints(roots)
	for _, root := range roots {
		membersOfRoot := clusterMembers(root)
		if len(membersOfRoot) < 2 {
			continue
		}
		clusters = append(clusters, membersOfRoot)
	}
	return clusters
}

func mergeSortedIndices(left, right []int) []int {
	out := make([]int, 0, len(left)+len(right))
	for len(left) > 0 && len(right) > 0 {
		if left[0] < right[0] {
			out, left = append(out, left[0]), left[1:]
		} else {
			out, right = append(out, right[0]), right[1:]
		}
	}
	out = append(out, left...)
	return append(out, right...)
}

// seriesClustersCompatible rejects a union that would put two copies of the
// same server into one family, or that would connect two members whose strong
// provider evidence conflicts.
func seriesClustersCompatible(left, right []*seriesIdentityMember) bool {
	servers := make(map[string]bool, len(left))
	for _, member := range left {
		servers[member.key.serverID] = true
	}
	for _, member := range right {
		if servers[member.key.serverID] {
			return false
		}
	}
	for _, leftMember := range left {
		for _, rightMember := range right {
			if seriesProviderConflict(leftMember.facts, rightMember.facts) {
				return false
			}
		}
	}
	return true
}

// Each new link needs a shared provider or the existing name/year fallback.
// Within a proven family, disjoint provider namespaces do not contradict one
// another. Different values for the same provider do.
func seriesProviderConflict(left, right dedupFacts) bool {
	for provider, id := range left.providers {
		if other, ok := right.providers[provider]; ok && other != id {
			return true
		}
	}
	return false
}

// registerSeriesFamilies links every confirmed family in the caller's single
// write batch. Each pair is associated in both directions so AliasVirtualIDs
// answers with the whole family from any member, and no existing mapping is
// rewritten or removed.
func (r *seriesIdentityResolver) registerSeriesFamilies(clusters [][]*seriesIdentityMember) {
	if r.batch == nil {
		return
	}
	for _, cluster := range clusters {
		if len(cluster) < 2 {
			continue
		}
		if len(cluster) > seriesIdentityClusterMemberLimit {
			cluster = cluster[:seriesIdentityClusterMemberLimit]
		}
		for _, member := range cluster {
			member.virtualID = r.batch.GetOrCreateVirtualID(member.key.originalID, member.key.serverID)
			r.knownFacts[member.key] = member.facts
		}
		for i := 0; i < len(cluster); i++ {
			for j := i + 1; j < len(cluster); j++ {
				r.batch.AssociateAdditionalInstance(cluster[i].virtualID, cluster[j].key.originalID, cluster[j].key.serverID)
				r.batch.AssociateAdditionalInstance(cluster[j].virtualID, cluster[i].key.originalID, cluster[i].key.serverID)
			}
		}
	}
}

// discoverSeriesCopies looks for provider matches on the remaining allowed peers.
// When the family grows, its provider terms and the scope of negative evidence
// change together. The next pass uses that expanded scope.
func (r *seriesIdentityResolver) discoverSeriesCopies(targets []*seriesIdentityMember) {
	if len(targets) == 0 || r.batch == nil {
		return
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].key.serverID != targets[j].key.serverID {
			return targets[i].key.serverID < targets[j].key.serverID
		}
		return targets[i].key.originalID < targets[j].key.originalID
	})
	handled := map[string]bool{}
	attempts, started := 0, 0
	for _, target := range targets {
		newSearch := true
		for {
			family, servers := r.discoveryFamily(target)
			digest := seriesDiscoveryFamilyDigest(family)
			if handled[digest] {
				break
			}
			if newSearch {
				if started == seriesIdentityDiscoverySeriesLimit {
					r.noteDiscoveryIncomplete(seriesResolutionReasonTruncated)
					return
				}
				started++
				newSearch = false
			}
			handled[digest] = true
			if !r.discoverSeriesFamily(target, family, digest, r.discoveryPeers(servers), &attempts) {
				break
			}
		}
	}
}

// discoverSeriesFamily runs one pass for a fixed scope and returns true when
// a newly linked copy requires a pass with the expanded family.
func (r *seriesIdentityResolver) discoverSeriesFamily(target *seriesIdentityMember, family []seriesDiscoveryFamilyMember, digest string, peers []*UpstreamClient, attempts *int) bool {
	if len(peers) == 0 {
		return false
	}
	var pending []*UpstreamClient
	for _, peer := range peers {
		evidence, found := r.discoveryEvidence(digest, peer)
		if found && !evidence.Complete {
			r.noteDiscoveryIncomplete(evidence.Reason)
			continue
		}
		if !found || evidence.HasCopy {
			pending = append(pending, peer)
		}
	}
	if len(pending) == 0 {
		return false
	}
	facts, anchor, complete := r.discoveryFamilyFacts(target, family)
	if !complete {
		r.discoveryIncomplete = true
	}
	if anchor == nil {
		if r.reason() == seriesResolutionReasonOK {
			r.noteDiscoveryIncomplete(seriesResolutionReasonUpstream)
		}
		return false
	}
	target = anchor
	terms := discoveryProviderTerms(facts)
	if len(terms) == 0 {
		r.noteDiscoveryIncomplete(seriesResolutionReasonNoProviders)
		r.storeIncompleteDiscoveryEvidence(digest, pending, seriesResolutionReasonNoProviders)
		return false
	}
	query := discoveryProviderQuery(terms)
	for i, peer := range pending {
		if *attempts >= seriesIdentityDiscoveryAttemptLimit {
			r.noteDiscoveryIncomplete(seriesResolutionReasonTruncated)
			r.storeIncompleteDiscoveryEvidence(digest, pending[i:], seriesResolutionReasonTruncated)
			return false
		}
		if !r.budget.tryAcquire() {
			r.noteDiscoveryIncomplete(seriesResolutionReasonBudget)
			r.storeIncompleteDiscoveryEvidence(digest, pending[i:], seriesResolutionReasonBudget)
			return false
		}
		(*attempts)++
		payload, err := peer.getListJSON(r.ctx, r.reqCtx, r.app.Identity, "/Users/"+peer.clientUserID()+"/Items", query)
		if err != nil {
			r.noteDiscoveryIncomplete(seriesResolutionReasonUpstream)
			r.storeIncompleteDiscoveryEvidence(digest, []*UpstreamClient{peer}, seriesResolutionReasonUpstream)
			continue
		}
		copyID, conclusive := r.registerDiscoveredCopies(target, peer, payload, facts)
		if !conclusive {
			r.noteDiscoveryIncomplete(seriesResolutionReasonTruncated)
			r.storeIncompleteDiscoveryEvidence(digest, []*UpstreamClient{peer}, seriesResolutionReasonTruncated)
			continue
		}
		evidence := seriesDiscoveryEvidence{Complete: complete, HasCopy: copyID != "", CopyOriginalID: copyID, Reason: seriesDiscoveryReasonOK}
		if !complete {
			evidence.Reason = r.reason()
			if evidence.Reason == seriesResolutionReasonOK {
				evidence.Reason = seriesResolutionReasonUpstream
			}
		}
		r.storeDiscoveryEvidence(digest, peer, evidence)
		if copyID != "" {
			return true
		}
	}
	return false
}

func discoveryProviderQuery(terms []string) url.Values {
	return url.Values{
		"AnyProviderIdEquals": {strings.Join(terms, ",")},
		"IncludeItemTypes":    {"Series"},
		"Recursive":           {"true"},
		"Fields":              {"ProviderIds,ProductionYear,Name,Type"},
		"Limit":               {strconv.Itoa(seriesIdentityDiscoveryPageSize)},
	}
}

// registerDiscoveredCopies registers the validated rows of one discovery page
// and reports the confirmed copy (empty when the page proves none) together with
// whether the page was conclusive. A full page or an envelope that still owes
// rows is a truncated view, not proof that no further copy exists. Likewise a
// demoted same-family old id alone proves nothing about a replacement, so it is
// never conclusive either.
func (r *seriesIdentityResolver) registerDiscoveredCopies(target *seriesIdentityMember, peer *UpstreamClient, payload any, familyFacts []dedupFacts) (string, bool) {
	block, ok := payload.(map[string]any)
	if !ok {
		return "", false
	}
	raw, ok := block["Items"].([]any)
	if !ok {
		raw, ok = block["items"].([]any)
	}
	if !ok {
		return "", false
	}
	items := asItems(raw)
	conclusive := len(raw) == len(items) && len(items) < seriesIdentityDiscoveryPageSize
	if incompleteItemWindow(block, len(items), false) {
		return "", false
	}

	copyID := ""
	var copyFacts dedupFacts
	skippedDemotedMatch := false
	for _, item := range items {
		id := strings.TrimSpace(itemText(item, "Id"))
		facts := dedupFactsOf(item)
		if id == "" || facts.typ != "Series" || len(facts.providers) == 0 {
			conclusive = false
			continue
		}
		matched, conflict := false, false
		for _, known := range familyFacts {
			shared, _ := providerIdentityMatch(known, facts)
			matched = matched || shared
			conflict = conflict || seriesProviderConflict(known, facts)
		}
		if !matched || conflict {
			continue
		}
		pair := AdditionalInstance{OriginalID: id, ServerID: peer.ID}
		if r.app.replicaDemotions.demoted(pair, r.now) && slices.Contains(r.app.IDStore.PhysicalInstances(target.virtualID), pair) {
			// The stale id a rescan replaced is not a new copy of anything, but
			// seeing it also does not prove that the server holds no replacement.
			skippedDemotedMatch = true
			continue
		}
		if copyID != "" && copyID != id {
			// Multiple matching copies on one server have no unique attribution.
			return "", false
		}
		copyID, copyFacts = id, facts
	}
	if copyID == "" {
		if skippedDemotedMatch {
			return "", false
		}
		return "", conclusive
	}
	if !conclusive {
		return "", false
	}
	candidateVirtualID := r.batch.GetOrCreateVirtualID(copyID, peer.ID)
	r.batch.AssociateAdditionalInstance(target.virtualID, copyID, peer.ID)
	r.batch.AssociateAdditionalInstance(candidateVirtualID, target.key.originalID, target.key.serverID)
	key := seriesIdentityKey{serverID: peer.ID, originalID: copyID}
	r.knownFacts[key] = copyFacts
	r.app.seriesMetadata.store(seriesMetadataCacheKey(key, r.viewDigest(peer)), copyFacts, seriesMetadataCachePositive, r.now)
	return copyID, true
}

func providerTerms(providers map[string]string) []string {
	terms := make([]string, 0, len(providers))
	for provider, providerID := range providers {
		provider = strings.ToLower(strings.TrimSpace(provider))
		providerID = strings.TrimSpace(providerID)
		if provider == "" || providerID == "" {
			continue
		}
		terms = append(terms, provider+"."+providerID)
	}
	sort.Strings(terms)
	return terms
}

// viewDigest memoizes the content-view digest of one client for this request.
// The digest itself is shared with the discovery evidence scope, so a metadata
// record and an evidence record can never disagree about the same view.
func (r *seriesIdentityResolver) viewDigest(client *UpstreamClient) string {
	if client == nil {
		return ""
	}
	if digest, ok := r.digests[client.ID]; ok {
		return digest
	}
	digest := seriesIdentityViewDigest(r.app, client)
	r.digests[client.ID] = digest
	return digest
}

func (r *seriesIdentityResolver) targetViewDigest(serverID string) string {
	if client := r.clients[serverID]; client != nil {
		return r.viewDigest(client)
	}
	return ""
}

func seriesMetadataCacheKey(key seriesIdentityKey, viewDigest string) string {
	return "meta\x00" + key.serverID + "\x00" + key.originalID + "\x00" + viewDigest
}
