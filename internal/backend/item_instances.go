package backend

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Library-scoped listings intentionally keep their source's content. Discover
// exact provider matches on detail so a copy outside that library can still
// contribute versions and episodes, without a whole-catalog scan.
func (a *App) discoverItemCopies(r *http.Request, primary *routeResolution, item map[string]any, inventory *inventoryCopyCheck) bool {
	defer a.logDetailStage(r, "discovery", time.Now())
	kind, _ := item["Type"].(string)
	if kind != "Series" && kind != "Movie" && kind != "Episode" {
		return false
	}
	providers := dedupFactsOf(item).providers
	terms := []string{}
	for key, id := range providers {
		terms = append(terms, key+"."+id)
	}
	sort.Strings(terms)
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	if len(clients) <= 1 {
		return false
	}
	// The caller has exactly one accessible copy. Compute the cache decisions
	// once, before starting any network work or publishing any associations.
	matches := make([][]string, len(clients))
	skip := map[string]bool{primary.ServerID: true}
	if kind == "Episode" {
		a.findInventoryCopies(r, primary.ServerID, item, clients, matches, skip, inventory)
	}
	incomplete := false
	if len(terms) > 0 {
		query := url.Values{"AnyProviderIdEquals": {strings.Join(terms, ",")}, "IncludeItemTypes": {kind}, "Recursive": {"true"}, "Fields": {"ProviderIds"}, "Limit": {"100"}}
		incomplete = a.searchItemCopies(r, clients, skip, matches, query, item)
	}

	// Commit in allowedClients order, regardless of cache hits or HTTP order,
	// as one write unit.
	batch := a.IDStore.beginWriteBatch()
	for i, ids := range matches {
		seen := make(map[string]bool, len(ids))
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			batch.AssociateAdditionalInstance(r.PathValue("itemId"), id, clients[i].ID)
		}
	}
	if err := batch.commit(); err != nil {
		incomplete = true
	}
	return incomplete
}

func (a *App) findInventoryCopies(r *http.Request, serverID string, item map[string]any, clients []*UpstreamClient, matches [][]string, skip map[string]bool, inventory *inventoryCopyCheck) {
	seriesID := itemText(item, "SeriesId")
	if seriesID == "" {
		return
	}
	resolver := newSeriesIdentityResolver(a, r.Context(), requestContextFrom(r.Context()), nil)
	target := &seriesIdentityMember{
		key:       seriesIdentityKey{serverID: serverID, originalID: seriesID},
		virtualID: a.IDStore.GetOrCreateVirtualID(seriesID, serverID),
	}
	family, _ := resolver.discoveryFamily(target)
	digest := seriesDiscoveryFamilyDigest(family)
	series := make(map[string][]string)
	for _, member := range family {
		series[member.serverID] = append(series[member.serverID], member.originalID)
	}
	season := episodeInventoryCoordinate(item, "ParentIndexNumber")
	episode := episodeInventoryCoordinate(item, "IndexNumber")
	inventory.members = []dedupFacts{dedupFactsOf(item)}
	for i, client := range clients {
		if skip[client.ID] {
			continue
		}
		copies := series[client.ID]
		if len(copies) == 0 {
			evidence, found := resolver.discoveryEvidence(digest, client)
			if !found || !evidence.Complete {
				continue
			}
			if !evidence.HasCopy {
				skip[client.ID] = true
				continue
			}
			copies = []string{evidence.CopyOriginalID}
		}
		if a.EpisodeInventory == nil || season < 0 || episode < 0 {
			continue
		}
		view, err := episodeInventoryViewHash(client)
		if err != nil {
			continue
		}
		// Use the same coordinate as collectShowEpisodes. A missing entry
		// (even on a fresh source) is not proof of absence.
		complete := true
		for _, id := range copies {
			key := episodeInventoryKey{ServerID: client.ID, SeriesOriginalID: id, ViewHash: view}
			entries := a.EpisodeInventory.freshEpisodes(key, season, episode)
			if len(entries) == 0 {
				complete = false
			}
			for _, entry := range entries {
				facts := dedupFactsOf(entry.Metadata)
				if len(facts.providers) == 0 {
					inventory.pending = append(inventory.pending, seriesInstance{ServerID: client.ID, OriginalID: entry.EpisodeOriginalID, Client: client})
					continue
				}
				if episodeGroupAccepts(inventory.members, facts) {
					matches[i] = append(matches[i], entry.EpisodeOriginalID)
					inventory.members = append(inventory.members, facts)
				}
			}
		}
		skip[client.ID] = complete
	}
}

func (a *App) searchItemCopies(r *http.Request, clients []*UpstreamClient, skip map[string]bool, matches [][]string, query url.Values, item map[string]any) bool {
	timeouts := a.ConfigStore.Snapshot().Timeouts
	global := time.Duration(timeouts.Global) * time.Millisecond
	if global <= 0 {
		global = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), global)
	defer cancel()
	perServer := global
	if timeouts.API > 0 {
		perServer = min(perServer, time.Duration(timeouts.API)*time.Millisecond)
	}
	// For ordinary reads the metadata grace period bounds each speculative
	// lookup. An explicit source selection keeps the full API/global budget.
	if timeouts.MetadataGracePeriod > 0 && queryValue(r.URL.Query(), waitAllSourcesParam) != "1" {
		perServer = min(perServer, time.Duration(timeouts.MetadataGracePeriod)*time.Millisecond)
	}
	jobs := make(chan int, len(clients))
	for i, client := range clients {
		if !skip[client.ID] {
			jobs <- i
		}
	}
	close(jobs)
	var incomplete atomic.Bool
	var workers sync.WaitGroup
	kind := query.Get("IncludeItemTypes")
	for range min(a.limits().shows, len(jobs)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					incomplete.Store(true)
					return
				}
				client := clients[i]
				searchCtx, stop := context.WithTimeout(ctx, perServer)
				payload, err := client.RequestJSON(searchCtx, requestContextFrom(r.Context()), a.Identity, http.MethodGet,
					"/Users/"+client.clientUserID()+"/Items", cloneValues(query), nil)
				stop()
				if err != nil {
					incomplete.Store(true)
					continue
				}
				if block, ok := payload.(map[string]any); ok && payloadMarksIncomplete(block) {
					incomplete.Store(true)
				}
				ids := matchingCopyIDs(item, kind, asItems(payload))
				matches[i] = append(matches[i], ids...)
			}
		}()
	}
	workers.Wait()
	return incomplete.Load()
}

// Compare only shared namespaces. Disjoint providers give no evidence either way.
func sharedProviders(a, b dedupFacts) (same, different bool) {
	for key, id := range a.providers {
		if other, ok := b.providers[key]; ok {
			same = same || id == other
			different = different || id != other
		}
	}
	return
}

func matchingCopyIDs(item map[string]any, kind string, candidates []map[string]any) []string {
	primary := dedupFactsOf(item)
	known := dedupFacts{providers: make(map[string]string)}
	primarySeason := episodeInventoryCoordinate(item, "ParentIndexNumber")
	primaryNumber := episodeInventoryCoordinate(item, "IndexNumber")
	season, number := primarySeason, primaryNumber
	var ids []string
	for _, candidate := range candidates {
		id := itemID(candidate)
		if candidate["Type"] != kind || id == "" {
			continue
		}
		facts := dedupFactsOf(candidate)
		same, different := sharedProviders(primary, facts)
		if !same || different {
			continue
		}
		if kind == "Episode" {
			s, n := episodeInventoryCoordinate(candidate, "ParentIndexNumber"), episodeInventoryCoordinate(candidate, "IndexNumber")
			if coordinateConflict(primarySeason, s) || coordinateConflict(primaryNumber, n) {
				continue
			}
			if coordinateConflict(season, s) || coordinateConflict(number, n) {
				return nil
			}
			season, number = max(season, s), max(number, n)
		}
		if _, conflict := sharedProviders(known, facts); conflict {
			return nil
		}
		for key, value := range facts.providers {
			known.providers[key] = value
		}
		ids = append(ids, id)
	}
	return ids
}

func coordinateConflict(a, b int) bool { return a >= 0 && b >= 0 && a != b }

// A shared season and episode number already anchors the match. Only
// uniformly contradictory evidence from a member splits the group.
func episodeGroupAccepts(group []dedupFacts, candidate dedupFacts) bool {
	for _, member := range group {
		if same, different := sharedProviders(member, candidate); different && !same {
			return false
		}
	}
	return true
}

// Older or sparse episode listings can omit ProviderIds. Let the normal
// detail fan-out retrieve these copies, but publish no alias until the
// returned metadata agrees with the whole group.
type inventoryCopyCheck struct {
	pending []seriesInstance
	members []dedupFacts
}

func (check *inventoryCopyCheck) appendPending(instances []seriesInstance) []seriesInstance {
	if len(check.pending) == 0 {
		return instances
	}
	seen := make(map[seriesInstance]bool, len(instances))
	for _, inst := range instances {
		seen[inst] = true
	}
	for _, inst := range check.pending {
		if !seen[inst] {
			instances = append(instances, inst)
			seen[inst] = true
		}
	}
	return instances
}
