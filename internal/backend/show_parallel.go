package backend

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const showConcurrentRequests = 8

type showInstancePage struct {
	instance seriesInstance
	rows     []map[string]any
}

type showPageEvent struct {
	index   int
	rows    []map[string]any
	done    bool
	skipped bool
	err     error
}

// Request-owned, bounded parallel reads. Pages are published as soon as they
// arrive, so a later timeout cannot erase their prefix. Workers validate raw
// page identities; only the handler merges items or filters policy.
func (a *App) collectShowPages(r *http.Request, instances []seriesInstance, suffix string, base url.Values) ([]showInstancePage, showListAvailability) {
	cfg := a.ConfigStore.Snapshot()
	timeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	reqCtx := requestContextFrom(r.Context())
	allInstances := instances
	instances = a.supersededShowCopies(instances)
	budget := newCatalogRequestBudget()
	slots := make(chan struct{}, a.limits().shows)
	if reqCtx != nil && reqCtx.Parental != nil {
		budget = reqCtx.Parental.catalog
		slots = reqCtx.Parental.showSlots
	}
	// There can be at most 100 page events plus one terminal event per task.
	// Each worker owns one index, so the per-source outcome needs no lock: the
	// handler reads it only after every terminal event (or after workers.Wait).
	episodeSources := make([]showEpisodeSourceAvailability, len(instances))
	events := make(chan showPageEvent, 100+len(instances))
	jobs := make(chan int, len(instances))
	for i := range instances {
		jobs <- i
	}
	close(jobs)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	for worker := 0; worker < min(a.limits().shows, len(instances)); worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					events <- showPageEvent{index: index, done: true, err: ctx.Err()}
					continue
				}
				inst := instances[index]
				query, skip, err := a.showInstanceQuery(ctx, reqCtx, inst, allInstances, base, budget)
				if err == nil && !skip {
					var filteredRows []map[string]any
					_, complete, fetchErr := a.fetchShowPages(ctx, reqCtx, inst, "/Shows/"+inst.OriginalID+"/"+suffix, query, budget, func(page []map[string]any) {
						filtered := filterShowPageItems(page, inst, suffix, query)
						filteredRows = append(filteredRows, filtered...)
						if len(filtered) > 0 {
							events <- showPageEvent{index: index, rows: filtered}
						}
					})
					err = fetchErr
					a.noteShowListResult(inst, suffix, query, len(filteredRows), err)
					// An episode scan that reached the upstream's end signal is the one
					// place this request already holds the whole series, so the shared
					// inventory is published here without a second read (design 6.3).
					if suffix == "Episodes" {
						outcome := showEpisodeSourceAvailability{ServerID: inst.ServerID, SeriesOriginalID: inst.OriginalID}
						if complete && err == nil && ctx.Err() == nil {
							// fetchShowPages independently scans from zero to the end.
							// Remove only the client window, preserving all filters.
							deleteQueryValues(query, "Limit", "StartIndex")
							outcome.Published, outcome.Reason = a.publishScannedEpisodeInventory(ctx, inst, query, filteredRows)
						} else {
							outcome.Reason = "scan-incomplete"
						}
						episodeSources[index] = outcome
					}
				}
				<-slots
				events <- showPageEvent{index: index, done: true, skipped: skip, err: err}
			}
		}()
	}
	pages := make([]showInstancePage, len(instances))
	for i, inst := range instances {
		pages[i].instance = inst
	}
	state := showListAvailability{}
	received := 0
	var grace *time.Timer
	var graceC <-chan time.Time
	defer func() {
		if grace != nil {
			grace.Stop()
		}
	}()
	apply := func(event showPageEvent) {
		pages[event.index].rows = append(pages[event.index].rows, event.rows...)
		if len(event.rows) > 0 {
			state.confirmed = true
			if grace == nil && cfg.Timeouts.SearchGracePeriod > 0 {
				grace = time.NewTimer(time.Duration(cfg.Timeouts.SearchGracePeriod) * time.Millisecond)
				graceC = grace.C
			}
		}
		if event.done {
			received++
			state.confirmed = state.confirmed || (!event.skipped && event.err == nil)
			state.incomplete = state.incomplete || event.skipped || event.err != nil
			if event.err != nil && a.Logger != nil {
				status := 0
				if response, ok := asUpstreamResponseError(event.err); ok {
					status = response.StatusCode
				}
				a.Logger.Warnf("show_list trace=%s server=%s route=show-%s status=%d retained=%d incomplete=true error=%s", playbackTraceID(r), instances[event.index].ServerID, suffix, status, len(pages[event.index].rows), redactURLInError(event.err))
			}
		}
	}
	for received < len(instances) {
		select {
		case event := <-events:
			apply(event)
		case <-ctx.Done():
			state.incomplete = true
			goto drain
		case <-graceC:
			state.incomplete = true
			goto drain
		}
	}
	state.episodeSources = episodeSources
	return pages, state
drain:
	cancel()
	workers.Wait()
	state.episodeSources = episodeSources
	// Keep already queued pages even if the deadline won the select race.
	for {
		select {
		case event := <-events:
			apply(event)
		default:
			return pages, state
		}
	}
}

// episodePathParent translates a season in the series slot. Reuse the ownership
// recorded before DTO rewriting. A normal series already identified by the
// seasons page also needs no additional upstream request.
func (a *App) episodePathParent(r *http.Request, route *routeResolution, budget *catalogRequestBudget) string {
	parents := a.IDStore.resourceParentIDs("season", route.ServerID, route.OriginalID)
	if len(parents) == 1 && parents[0] != route.OriginalID {
		return parents[0]
	}
	key := seriesIdentityKey{serverID: route.ServerID, originalID: route.OriginalID}
	cacheKey := seriesMetadataCacheKey(key, seriesIdentityViewDigest(a, route.Client))
	if entry, ok := a.seriesMetadata.lookup(cacheKey, time.Now()); ok && entry.status == seriesMetadataCachePositive {
		return ""
	}
	parent, _ := a.lookupSeasonParent(r.Context(), requestContextFrom(r.Context()), route.Client, route.OriginalID, budget)
	return parent
}

func (a *App) lookupSeasonParent(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, id string, budget *catalogRequestBudget) (string, error) {
	if !budget.tryAcquire() {
		return "", errParentalBudgetExhausted
	}
	itemPath := "/Items/" + url.PathEscape(id)
	path := itemPath
	query := url.Values{"Fields": {"Type,SeriesId,ParentId"}}
	if userID := client.clientUserID(); userID != "" {
		path = "/Users/" + url.PathEscape(userID) + path
		query.Set("UserId", userID)
	}
	payload, err := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, query, nil)
	if response, ok := asUpstreamResponseError(err); path != itemPath && ok && (response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed) {
		if !budget.tryAcquire() {
			return "", errParentalBudgetExhausted
		}
		payload, err = client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, itemPath, query, nil)
	}
	if err != nil {
		return "", err
	}
	item, ok := payload.(map[string]any)
	if !ok || itemText(item, "Id") != id || itemText(item, "Type") != "Season" {
		return "", nil
	}
	parent := itemText(item, "SeriesId")
	if parent == "" {
		parent = itemText(item, "ParentId")
	}
	if parent == "" || parent == id {
		return "", nil
	}
	a.IDStore.RegisterResourceParent("season", client.ID, id, parent)
	return parent, nil
}

func filterShowPageItems(page []map[string]any, inst seriesInstance, suffix string, query url.Values) []map[string]any {
	expectedType := ""
	switch suffix {
	case "Seasons":
		expectedType = "Season"
	case "Episodes":
		expectedType = "Episode"
	}
	querySeasonID := ""
	if suffix == "Episodes" {
		querySeasonID = queryValue(query, "SeasonId")
	}
	filtered := make([]map[string]any, 0, len(page))
	for _, item := range page {
		if item == nil {
			continue
		}
		itemType, missingType, validType := showIdentityField(item, "Type")
		if !validType || (expectedType != "" && !missingType && itemType != expectedType) {
			continue
		}
		seriesID, missingSeries, validSeries := showIdentityField(item, "SeriesId")
		if !validSeries || (!missingSeries && seriesID != inst.OriginalID) {
			continue
		}
		seasonID, missingSeason, validSeason := showIdentityField(item, "SeasonId")
		if !validSeason || (suffix == "Episodes" && !missingSeason && querySeasonID != "" && seasonID != querySeasonID) {
			continue
		}
		if expectedType != "" && missingType {
			item["Type"] = expectedType
		}
		if missingSeries {
			item["SeriesId"] = inst.OriginalID
		}
		if suffix == "Episodes" && missingSeason && querySeasonID != "" {
			item["SeasonId"] = querySeasonID
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func showIdentityField(item map[string]any, key string) (value string, missing, valid bool) {
	raw, exists := item[key]
	if !exists || raw == nil {
		return "", true, true
	}
	value, valid = raw.(string)
	if !valid {
		return "", false, false
	}
	return value, value == "", true
}

// Choose a season under this *physical series*, not the first season mapping
// on the same server. Legacy cached mappings are confirmed before use.
func (a *App) showInstanceQuery(ctx context.Context, reqCtx *RequestContext, inst seriesInstance, instances []seriesInstance, base url.Values, budget *catalogRequestBudget) (url.Values, bool, error) {
	query := cloneValues(base)
	setQueryValue(query, "UserId", inst.Client.clientUserID())
	season := queryValue(query, "SeasonId")
	if season == "" {
		return query, false, nil
	}
	var candidates []AdditionalInstance
	for _, pair := range a.IDStore.PhysicalInstances(season) {
		if pair.ServerID == inst.ServerID {
			candidates = append(candidates, pair)
		}
	}
	for _, pair := range candidates {
		owns, known := a.IDStore.resourceParentMatches("season", pair.ServerID, pair.OriginalID, inst.OriginalID)
		if owns {
			setQueryValue(query, "SeasonId", pair.OriginalID)
			return query, false, nil
		}
		if known {
			continue
		}
		parent, err := a.lookupSeasonParent(ctx, reqCtx, inst.Client, pair.OriginalID, budget)
		if err != nil {
			return nil, false, err
		}
		if parent == "" {
			return nil, false, fmt.Errorf("season parent could not be confirmed")
		}
		if parent == inst.OriginalID {
			setQueryValue(query, "SeasonId", pair.OriginalID)
			return query, false, nil
		}
	}
	if len(candidates) == 0 {
		// Removing the filter here would mix in every season of other copies.
		return nil, true, nil
	}
	// The season is only mapped under a stale id of this series: find it again
	// under the copy that replaced it (docs/stale-series-copy-repair.md).
	if a.staleSeasonOwner(inst, candidates) {
		if recovered := a.recoverStaleSeason(ctx, reqCtx, inst, instances, season, budget); recovered != "" {
			setQueryValue(query, "SeasonId", recovered)
			return query, false, nil
		}
		return nil, false, fmt.Errorf("replacement season could not be confirmed")
	}
	return nil, true, nil
}
