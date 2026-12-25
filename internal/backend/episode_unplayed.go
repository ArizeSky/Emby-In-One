// episode_unplayed.go answers one question for one local user: how many episodes of
// this Series/Season has this viewer not watched yet? The answer is computed from
// the shared physical episode inventory intersected with the viewer's own watch
// rows, and is withheld (status unknown) whenever the proxy cannot prove the
// visible episode set (design 6.4 / 6.5 / 6.6). A shared upstream number is never
// substituted.
package backend

import (
	"context"
	"sort"
	"time"
)

// episodeCountKind names the two containers N-4 can answer.
type episodeCountKind string

const (
	episodeCountSeries episodeCountKind = "series"
	episodeCountSeason episodeCountKind = "season"
)

// episodeUnplayedResult is the answer for one container. Known=false means the
// proxy cannot prove the number; the response then carries neither count field.
type episodeUnplayedResult struct {
	Known    bool
	Total    int
	Watched  int
	Unplayed int
	// Reason is a short bounded label for logs and tests; it never carries an
	// upstream error text.
	Reason string
	// Err is the read failure that made the answer unknown, if any.
	Err error
}

func unknownEpisodeUnplayed(reason string, err error) episodeUnplayedResult {
	return episodeUnplayedResult{Reason: reason, Err: err}
}

// Reasons that name an unproven source range (review R9). They are bounded
// labels: no upstream text and no server identity.
const (
	episodeUnplayedReasonDiscoveryRequired   = "discovery-required"
	episodeUnplayedReasonDiscoveryIncomplete = "discovery-incomplete"
)

// containerPlayed reports the container-level Played flag this result proves: every
// visible episode is played and the set is not empty. An unknown or empty set
// never claims the whole container is watched.
func (r episodeUnplayedResult) containerPlayed() bool {
	return r.Known && r.Total > 0 && r.Unplayed == 0
}

// containerPlayedPercentage derives the watched share of the visible set. An
// unknown result has no percentage at all; the caller drops the field instead of
// writing a zero it cannot prove.
func (r episodeUnplayedResult) containerPlayedPercentage() int64 {
	if !r.Known || r.Total <= 0 {
		return 0
	}
	if r.Unplayed == 0 {
		return 100
	}
	return int64(r.Watched * 100 / r.Total)
}

// episodeInventorySource is one physical series source the count depends on, plus
// the physical season IDs that belong to the requested Season (empty for a Series).
type episodeInventorySource struct {
	key       episodeInventoryKey
	client    *UpstreamClient
	seasonIDs map[string]struct{}
	// libraryIDs is the library ancestry the generation proved for this series and
	// libraryVerified says whether that is real evidence. A series whose ancestry
	// was never proven is not "in no hidden library": when the viewer hides a
	// library on this server, an unproven attribution makes the visible set
	// unknown instead of silently counting the episodes as visible (review R11).
	libraryIDs      []string
	libraryVerified bool
}

// episodeInventoryGroup is one logical episode: every physical copy of it, deduped
// with the same identity judgement the merge path uses.
type episodeInventoryGroup struct {
	facts      dedupFacts
	virtualIDs []string
}

// episodeUnplayedFor computes the unplayed count of one Series/Season for one
// local user. It is the only producer of the two response count fields.
func (a *App) episodeUnplayedFor(ctx context.Context, reqCtx *RequestContext, userID, targetVirtualID string, kind episodeCountKind) episodeUnplayedResult {
	if a == nil || a.EpisodeInventory == nil || a.WatchStore == nil || a.IDStore == nil {
		return unknownEpisodeUnplayed("unavailable", nil)
	}
	if ctx != nil && ctx.Err() != nil {
		return unknownEpisodeUnplayed("canceled", ctx.Err())
	}
	if userID == "" || targetVirtualID == "" {
		return unknownEpisodeUnplayed("unresolved-target", nil)
	}
	if kind != episodeCountSeries && kind != episodeCountSeason {
		return unknownEpisodeUnplayed("unsupported-container", nil)
	}
	groups, proof := a.proveEpisodeInventoryGroups(ctx, reqCtx, userID, targetVirtualID, kind)
	if !proof.Known {
		return proof
	}
	watched, err := a.countWatchedGroups(userID, groups)
	if err != nil {
		return unknownEpisodeUnplayed("watch-read-failed", err)
	}
	total := len(groups)
	return episodeUnplayedResult{Known: true, Total: total, Watched: watched, Unplayed: total - watched}
}

// proveEpisodeInventoryGroups supplies the same visible set to the count and to
// explicit played/unplayed writes.
func (a *App) proveEpisodeInventoryGroups(ctx context.Context, reqCtx *RequestContext, userID, targetVirtualID string, kind episodeCountKind) ([]*episodeInventoryGroup, episodeUnplayedResult) {
	if ctx != nil && ctx.Err() != nil {
		return nil, unknownEpisodeUnplayed("canceled", ctx.Err())
	}
	sources, failure := a.episodeInventorySources(reqCtx, targetVirtualID, kind)
	if sources == nil {
		return nil, failure
	}
	snapshots, failure := a.episodeInventorySnapshotSources(userID, sources)
	if snapshots == nil {
		return nil, failure
	}
	groups, unproven := a.episodeInventoryGroups(reqCtx, sources, snapshots, kind)
	if unproven != "" {
		return nil, unknownEpisodeUnplayed(unproven, nil)
	}
	// A complete inventory of every known source is not yet an exact total: a
	// copy on an authorized server the request never discovered is missing from
	// the source set. The source range has to be proven as well (review R9).
	if reason := a.episodeInventorySourceRange(ctx, reqCtx, targetVirtualID, kind, sources, time.Now()); reason != "" {
		return nil, unknownEpisodeUnplayed(reason, nil)
	}
	return groups, episodeUnplayedResult{Known: true, Total: len(groups)}
}

// episodeInventorySnapshotSources reads the fresh snapshot of every source and
// records the library ancestry that generation proved on the source itself, so the
// visibility decision can tell "this episode is not in a hidden library" from "we
// never proved which library it belongs to".
func (a *App) episodeInventorySnapshotSources(userID string, sources []episodeInventorySource) ([]episodeInventorySnapshot, episodeUnplayedResult) {
	if a == nil || a.EpisodeInventory == nil {
		return nil, unknownEpisodeUnplayed("unavailable", nil)
	}
	snapshots := make([]episodeInventorySnapshot, 0, len(sources))
	for index := range sources {
		snapshot, found, err := a.EpisodeInventory.snapshot(sources[index].key)
		if err != nil {
			return nil, unknownEpisodeUnplayed("inventory-read-failed", err)
		}
		if !found {
			a.enqueueEpisodeInventoryRefresh(userID, sources[index].key)
			return nil, unknownEpisodeUnplayed("inventory-missing", nil)
		}
		if !snapshot.Head.freshAt(a.EpisodeInventory.clock()) {
			a.enqueueEpisodeInventoryRefresh(userID, sources[index].key)
			return nil, unknownEpisodeUnplayed("inventory-stale", nil)
		}
		// Older generations may reference an ID that never reached SQLite.
		a.IDStore.mu.RLock()
		durable := a.IDStore.inventoryIDsDurableLocked(sources[index].key.ServerID, snapshot.Entries)
		a.IDStore.mu.RUnlock()
		if !durable {
			a.enqueueEpisodeInventoryRefresh(userID, sources[index].key)
			return nil, unknownEpisodeUnplayed("inventory-identity-unconfirmed", nil)
		}
		sources[index].libraryIDs = snapshot.Head.LibraryIDs
		sources[index].libraryVerified = snapshot.Head.LibraryVerified
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, episodeUnplayedResult{}
}

// episodeInventorySources resolves the expected physical sources of one container.
// The set is every allowed, visible physical copy of the series — not just the copy
// the current page happened to render (design 6.4 step 1). A Season resolves its
// real physical parent series through IDStore season ownership, never by number.
func (a *App) episodeInventorySources(reqCtx *RequestContext, targetVirtualID string, kind episodeCountKind) ([]episodeInventorySource, episodeUnplayedResult) {
	instances := a.IDStore.PhysicalInstances(targetVirtualID)
	if len(instances) == 0 {
		return nil, unknownEpisodeUnplayed("no-physical-instance", nil)
	}
	var sources []episodeInventorySource
	now := time.Now()
	if kind == episodeCountSeries {
		for _, instance := range a.seriesScopeCopies(reqCtx, instances, now) {
			source, failure := a.episodeInventorySourceFor(instance.ServerID, instance.OriginalID)
			if source == nil {
				return nil, failure
			}
			sources = append(sources, *source)
		}
	} else {
		seasons := map[AdditionalInstance][]string{}
		for _, instance := range instances {
			if !a.episodeInventoryServerUsable(reqCtx, instance.ServerID) {
				continue
			}
			owners := a.IDStore.resourceParentIDs("season", instance.ServerID, instance.OriginalID)
			if len(owners) != 1 {
				return nil, unknownEpisodeUnplayed("season-parent-unconfirmed", nil)
			}
			parent := AdditionalInstance{OriginalID: owners[0], ServerID: instance.ServerID}
			seasons[parent] = append(seasons[parent], instance.OriginalID)
		}
		for _, parent := range a.seriesScopeCopies(reqCtx, a.seasonParentFamily(seasons), now) {
			ids := seasons[parent]
			source, failure := a.episodeInventorySourceFor(parent.ServerID, parent.OriginalID)
			if source == nil {
				return nil, failure
			}
			if len(ids) == 0 {
				if a.EpisodeInventory == nil {
					return nil, unknownEpisodeUnplayed("season-parent-unconfirmed", nil)
				}
				head, found, err := a.EpisodeInventory.head(source.key)
				if err != nil || !found || !head.freshAt(a.EpisodeInventory.clock()) {
					if err == nil && reqCtx != nil && reqCtx.ProxyUser != nil {
						a.enqueueEpisodeInventoryRefresh(reqCtx.ProxyUser.UserID, source.key)
					}
					return nil, unknownEpisodeUnplayed("season-parent-unconfirmed", err)
				}
			}
			for _, id := range ids {
				source.seasonIDs[id] = struct{}{}
			}
			sources = append(sources, *source)
		}
	}
	if len(sources) == 0 {
		return nil, unknownEpisodeUnplayed("no-visible-source", nil)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].key.String() < sources[j].key.String() })
	return sources, episodeUnplayedResult{}
}

// episodeInventorySourceFor resolves one online source and its content-view hash.
// An offline source is unknown, never "assume nothing is unplayed there".
func (a *App) episodeInventorySourceFor(serverID, seriesOriginalID string) (*episodeInventorySource, episodeUnplayedResult) {
	client := a.upstreamClientFor(serverID)
	if client == nil || !client.IsOnline() {
		return nil, unknownEpisodeUnplayed("source-offline", nil)
	}
	viewHash, err := episodeInventoryViewHash(client)
	if err != nil {
		return nil, unknownEpisodeUnplayed("source-offline", err)
	}
	return &episodeInventorySource{
		key: episodeInventoryKey{
			ServerID:         serverID,
			SeriesOriginalID: seriesOriginalID,
			ViewHash:         viewHash,
		},
		client:    client,
		seasonIDs: map[string]struct{}{},
	}, episodeUnplayedResult{}
}

// episodeInventoryServerUsable is the combined grant/aggregation predicate. A
// ConfigStore-less App (unit tests) falls back to the grant check alone.
func (a *App) episodeInventoryServerUsable(reqCtx *RequestContext, serverID string) bool {
	if a == nil || serverID == "" {
		return false
	}
	if a.ConfigStore == nil {
		return a.isServerAllowed(reqCtx, serverID)
	}
	return a.canUseAggregatedServer(reqCtx, serverID)
}

// episodeInventoryCandidateServers includes offline authorized servers. A server
// missing from the live pool still needs discovery evidence before an exact count.
func (a *App) episodeInventoryCandidateServers(reqCtx *RequestContext) []string {
	if a.ConfigStore != nil {
		return a.browsePolicyServers(reqCtx)
	}
	var servers []string
	if a.Upstream != nil {
		for _, client := range a.Upstream.Clients() {
			if a.episodeInventoryServerUsable(reqCtx, client.ID) {
				servers = append(servers, client.ID)
			}
		}
	}
	return servers
}

// episodeInventorySourceRange proves that the count depends on every source the
// user can see. Each candidate server is either one of the fresh sources above,
// or carries scope-valid discovery evidence that it holds no copy of this
// series. A missing proof requests at most one bounded copy search and answers
// unknown; it never turns a partial candidate set into an exact total.
func (a *App) episodeInventorySourceRange(ctx context.Context, reqCtx *RequestContext, targetVirtualID string, kind episodeCountKind, sources []episodeInventorySource, now time.Time) string {
	candidates := a.episodeInventoryCandidateServers(reqCtx)
	if len(candidates) == 0 {
		return ""
	}
	sourceServers := make(map[string]struct{}, len(sources))
	members := make([]seriesDiscoveryFamilyMember, 0, len(sources))
	for _, source := range sources {
		sourceServers[source.key.ServerID] = struct{}{}
		members = append(members, seriesDiscoveryFamilyMember{
			serverID:   source.key.ServerID,
			originalID: source.key.SeriesOriginalID,
			viewDigest: seriesIdentityViewDigest(a, source.client),
		})
	}
	familyDigest := seriesDiscoveryFamilyDigest(members)
	uncovered, withoutEvidence := 0, 0
	for _, serverID := range candidates {
		if _, covered := sourceServers[serverID]; covered {
			continue
		}
		client := a.upstreamClientFor(serverID)
		evidence, found := a.lookupSeriesDiscoveryEvidence(familyDigest, client, now)
		if found && evidence.Complete && !evidence.HasCopy {
			continue
		}
		uncovered++
		if client != nil && client.IsOnline() && (!found || (evidence.Complete && evidence.HasCopy)) {
			// No proof at all, or a proven copy that is not in the family (its
			// inventory cannot be counted): both need a fresh bounded search.
			withoutEvidence++
		}
	}
	if uncovered == 0 {
		return ""
	}
	if withoutEvidence > 0 {
		a.prefetchSeriesDiscovery(ctx, reqCtx, targetVirtualID, kind, sources)
		return episodeUnplayedReasonDiscoveryRequired
	}
	return episodeUnplayedReasonDiscoveryIncomplete
}

// Numbers can prove absence on a complete copy, but never establish ownership.
func missingSeasonCopiesConfirmed(sources []episodeInventorySource, snapshots []episodeInventorySnapshot) bool {
	number := -1
	for i, source := range sources {
		for _, entry := range snapshots[i].Entries {
			if _, ok := source.seasonIDs[entry.SeasonOriginalID]; !ok {
				continue
			}
			if entry.SeasonNumber < 0 || number >= 0 && number != entry.SeasonNumber {
				return false
			}
			number = entry.SeasonNumber
		}
	}
	for i, source := range sources {
		if len(source.seasonIDs) > 0 {
			continue
		}
		for _, entry := range snapshots[i].Entries {
			if number < 0 || entry.SeasonNumber < 0 || entry.SeasonNumber == number {
				return false
			}
		}
	}
	return true
}

// episodeInventoryGroups applies hidden-library, parental and season-parent
// filtering, then reduces the physical entries to logical episodes with the same
// identity judgement the merge path uses.
//
// A non-empty returned reason means the visible set cannot be proven at all (an
// unverifiable parental rating or a missing season attribution): the caller answers
// unknown instead of an invented number.
func (a *App) episodeInventoryGroups(reqCtx *RequestContext, sources []episodeInventorySource, snapshots []episodeInventorySnapshot, kind episodeCountKind) ([]*episodeInventoryGroup, string) {
	hidden := a.hiddenLibrariesFor(reqCtx)
	maxRating, blockUnrated := 0, false
	if reqCtx != nil && reqCtx.Parental != nil {
		maxRating, blockUnrated = reqCtx.Parental.maxRating, reqCtx.Parental.blockUnrated
	}
	restricted := maxRating > 0 || blockUnrated
	groups := make([]*episodeInventoryGroup, 0)
	providerBuckets := map[string][]*episodeInventoryGroup{}
	signatureBuckets := map[string][]*episodeInventoryGroup{}
	seriesGroups := func(serverID, seriesID string) map[string]struct{} {
		return a.IDStore.episodeSeriesGroups(a.IDStore.GetOrCreateVirtualID(seriesID, serverID))
	}
	addBuckets := func(group *episodeInventoryGroup) {
		for provider, providerID := range group.facts.providers {
			key := providerBucketKey(group.facts, provider, providerID)
			providerBuckets[key] = appendUniqueGroup(providerBuckets[key], group)
		}
		for _, signature := range group.facts.episodeSignatures {
			for seriesGroup := range signature.seriesGroups {
				key := episodeSignatureBucketKey(seriesGroup, signature)
				signatureBuckets[key] = appendUniqueGroup(signatureBuckets[key], group)
			}
		}
	}
	checkedMissing := false
	for index, source := range sources {
		if kind == episodeCountSeason && len(source.seasonIDs) == 0 {
			if !checkedMissing && !missingSeasonCopiesConfirmed(sources, snapshots) {
				return nil, "season-parent-unconfirmed"
			}
			checkedMissing = true
			continue
		}
		for _, entry := range snapshots[index].Entries {
			visible, unproven := a.episodeInventoryEntryVisible(entry, source, kind, hidden, maxRating, blockUnrated, restricted)
			if unproven != "" {
				return nil, unproven
			}
			if !visible {
				continue
			}
			facts := dedupFactsOf(entry.Metadata)
			if facts.typ != "Episode" {
				continue
			}
			if signature, ok := episodeSeriesSignature(entry.Metadata, source.key.ServerID, seriesGroups); ok {
				facts.episodeSignatures = append(facts.episodeSignatures, signature)
			}
			if matched := matchEpisodeGroup(facts, providerBuckets, signatureBuckets); matched != nil {
				mergeDedupFacts(&matched.facts, facts)
				matched.virtualIDs = append(matched.virtualIDs, entry.VirtualItemID)
				addBuckets(matched)
				continue
			}
			group := &episodeInventoryGroup{facts: facts, virtualIDs: []string{entry.VirtualItemID}}
			groups = append(groups, group)
			addBuckets(group)
		}
	}
	return groups, ""
}

// episodeInventoryEntryVisible decides one physical episode. The second return
// value asks the caller to answer unknown instead of silently dropping the entry:
// dropping it would shrink the visible set the count claims to be exact about.
func (a *App) episodeInventoryEntryVisible(entry episodeInventoryEntry, source episodeInventorySource, kind episodeCountKind, hidden map[string]map[string]struct{}, maxRating int, blockUnrated, restricted bool) (bool, string) {
	if entryType, _ := entry.Metadata["Type"].(string); entryType != "Episode" {
		return false, ""
	}
	if series, _ := entry.Metadata["SeriesId"].(string); series != source.key.SeriesOriginalID {
		return false, ""
	}
	if len(hidden) > 0 {
		if libraries, ok := hidden[source.key.ServerID]; ok && len(libraries) > 0 {
			// A standard episode DTO carries no LibraryId, so the entry's own field is
			// only a hint. The generation's verified ancestry is the authority, and an
			// unproven ancestry is unknown — counting it as visible would report an
			// exact number for a visible set the proxy never established (review R11).
			if !source.libraryVerified {
				return false, "library-attribution"
			}
			hiddenAncestry := false
			for _, library := range source.libraryIDs {
				if _, isHidden := libraries[library]; isHidden {
					hiddenAncestry = true
					break
				}
			}
			if hiddenAncestry {
				return false, ""
			}
			if library, _ := entry.Metadata["LibraryId"].(string); library != "" {
				if _, isHidden := libraries[library]; isHidden {
					return false, ""
				}
			}
		}
	}
	if restricted {
		score, presence := classifyItemRating(entry.Metadata)
		if presence == ratingMissing {
			// The inventory stores the episode's own rating only. Inheriting an
			// unverified parent rating would let an unproven item through the
			// filter, so the whole container is unknown instead.
			return false, "parental-unconfirmed"
		}
		if decideRating(score, presence, maxRating, blockUnrated) == parentalDeny {
			return false, ""
		}
	}
	if kind == episodeCountSeason {
		if entry.SeasonOriginalID == "" {
			return false, "season-attribution"
		}
		if _, ok := source.seasonIDs[entry.SeasonOriginalID]; !ok {
			return false, ""
		}
		owners := a.IDStore.resourceParentIDs("season", source.key.ServerID, entry.SeasonOriginalID)
		if len(owners) > 0 && !containsString(owners, source.key.SeriesOriginalID) {
			return false, ""
		}
	}
	return true, ""
}

// appendUniqueGroup adds a group to a bucket once.
func appendUniqueGroup(bucket []*episodeInventoryGroup, candidate *episodeInventoryGroup) []*episodeInventoryGroup {
	for _, group := range bucket {
		if group == candidate {
			return bucket
		}
	}
	return append(bucket, candidate)
}

// matchEpisodeGroup finds the logical episode a new candidate belongs to, using the
// merge path's buckets and its identity judgement. Bucket and provider order are
// sorted so the same inventory always yields the same grouping.
func matchEpisodeGroup(facts dedupFacts, providerBuckets, signatureBuckets map[string][]*episodeInventoryGroup) *episodeInventoryGroup {
	providers := make([]string, 0, len(facts.providers))
	for provider := range facts.providers {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	candidates := make([]*episodeInventoryGroup, 0)
	seen := map[*episodeInventoryGroup]struct{}{}
	add := func(bucket []*episodeInventoryGroup) {
		for _, group := range bucket {
			if _, ok := seen[group]; ok {
				continue
			}
			seen[group] = struct{}{}
			candidates = append(candidates, group)
		}
	}
	for _, provider := range providers {
		add(providerBuckets[providerBucketKey(facts, provider, facts.providers[provider])])
	}
	for _, signature := range facts.episodeSignatures {
		seriesGroups := make([]string, 0, len(signature.seriesGroups))
		for seriesGroup := range signature.seriesGroups {
			seriesGroups = append(seriesGroups, seriesGroup)
		}
		sort.Strings(seriesGroups)
		for _, seriesGroup := range seriesGroups {
			add(signatureBuckets[episodeSignatureBucketKey(seriesGroup, signature)])
		}
	}
	for _, group := range candidates {
		if episodeMatch(facts, group.facts) {
			return group
		}
	}
	return nil
}

// countWatchedGroups reads the viewer's watch rows for every alias of every logical
// episode and counts the played ones. A read failure is an error, never zero.
func (a *App) countWatchedGroups(userID string, groups []*episodeInventoryGroup) (int, error) {
	aliases := make(map[string]struct{})
	for _, group := range groups {
		for _, alias := range a.groupAliases(group) {
			aliases[alias] = struct{}{}
		}
	}
	ids := make([]string, 0, len(aliases))
	for alias := range aliases {
		ids = append(ids, alias)
	}
	sort.Strings(ids)
	rows, err := a.WatchStore.GetProgressBatch(userID, ids)
	if err != nil {
		return 0, err
	}
	watched := 0
	for _, group := range groups {
		merged := mergeWatchProgress(a.groupAliases(group), rows)
		if merged != nil && merged.Played {
			watched++
		}
	}
	return watched, nil
}

// groupAliases lists every public alias of one logical episode: the physical
// entries' own virtual IDs plus the aliases the IDStore verified for them.
func (a *App) groupAliases(group *episodeInventoryGroup) []string {
	seen := make(map[string]struct{}, len(group.virtualIDs)*2)
	aliases := make([]string, 0, len(group.virtualIDs)*2)
	appendAlias := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		aliases = append(aliases, id)
	}
	for _, virtualID := range group.virtualIDs {
		appendAlias(virtualID)
		if a.IDStore == nil {
			continue
		}
		for _, alias := range a.IDStore.AliasVirtualIDs(virtualID) {
			appendAlias(alias)
		}
	}
	sort.Strings(aliases)
	return aliases
}

// containerEpisodeKind maps an item type to the counting mode. Leaf items and
// other containers are not counted at all.
func containerEpisodeKind(itemType string) (episodeCountKind, bool) {
	switch itemType {
	case "Series":
		return episodeCountSeries, true
	case "Season":
		return episodeCountSeason, true
	}
	return "", false
}
