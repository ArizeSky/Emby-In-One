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
func (a *App) discoverItemCopies(r *http.Request, primary *routeResolution, item map[string]any) bool {
	defer a.logDetailStage(r, "discovery", time.Now())
	kind, _ := item["Type"].(string)
	if kind != "Series" && kind != "Movie" && kind != "Episode" {
		return false
	}
	providers, _ := item["ProviderIds"].(map[string]any)
	terms := []string{}
	for key, value := range providers {
		if id, ok := value.(string); ok && id != "" {
			terms = append(terms, strings.ToLower(key)+"."+id)
		}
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
		a.findInventoryCopies(r, primary.ServerID, item, clients, matches, skip)
	}
	incomplete := false
	if len(terms) > 0 {
		query := url.Values{"AnyProviderIdEquals": {strings.Join(terms, ",")}, "IncludeItemTypes": {kind}, "Recursive": {"true"}, "Fields": {"ProviderIds"}, "Limit": {"100"}}
		incomplete = a.searchItemCopies(r, clients, skip, matches, query, providers)
	}

	// Commit in allowedClients order, regardless of cache hits or HTTP order,
	// as one write unit.
	batch := a.IDStore.beginWriteBatch()
	defer func() { _ = batch.commit() }()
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

func (a *App) findInventoryCopies(r *http.Request, serverID string, item map[string]any, clients []*UpstreamClient, matches [][]string, skip map[string]bool) {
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
			ids := a.EpisodeInventory.freshEpisodeIDs(key, season, episode)
			if len(ids) == 0 {
				complete = false
			}
			matches[i] = append(matches[i], ids...)
		}
		skip[client.ID] = complete
	}
}

func (a *App) searchItemCopies(r *http.Request, clients []*UpstreamClient, skip map[string]bool, matches [][]string, query url.Values, providers map[string]any) bool {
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
				for _, candidate := range asItems(payload) {
					if candidate["Type"] != kind || !matchingProvider(providers, candidate) {
						continue
					}
					if id, _ := candidate["Id"].(string); id != "" {
						matches[i] = append(matches[i], id)
					}
				}
			}
		}()
	}
	workers.Wait()
	return incomplete.Load()
}

func matchingProvider(providers map[string]any, candidate map[string]any) bool {
	other, _ := candidate["ProviderIds"].(map[string]any)
	for key, value := range providers {
		id, ok := value.(string)
		if !ok || id == "" {
			continue
		}
		for otherKey, otherValue := range other {
			if strings.EqualFold(key, otherKey) && id == otherValue {
				return true
			}
		}
	}
	return false
}
