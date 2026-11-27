package backend

import (
	"net/http"
	"net/url"
	"strings"
)

// handleTaxonomyPersonCredits serves the person works chain behind the real
// Emby route: GET /Persons/{Name}/Credits. It resolves the person first, then
// lists the credited items through the ordinary catalog candidate seam so
// authorization, hidden libraries, parental filtering, deduplication and the
// frozen paging round all come from the existing implementation.
func (a *App) handleTaxonomyPersonCredits(w http.ResponseWriter, r *http.Request) {
	kind := taxonomyDetailPersonKind
	entity, ok := a.resolveTaxonomyDetail(w, r, kind)
	if !ok {
		return
	}
	query := cloneValues(r.URL.Query())
	roundID := takeCatalogBrowseID(query)
	start, limit := catalogBrowseWindow(query)
	if err := validateCatalogSort(query); err != nil {
		writeCatalogSortError(w, err)
		return
	}
	ensureCatalogSortFields(query)
	reqCtx := requestContextFrom(r.Context())
	target := taxonomyWorksTarget{VirtualID: entity.VirtualID, Instances: entity.Instances}
	listing := catalogBrowseListing{
		Path:    taxonomyWorksPath(kind, entity.VirtualID),
		Query:   query,
		RoundID: roundID,
		Start:   start,
		Limit:   limit,
		// The content view names every authorized owner, online or not, so a
		// page continuation still matches the round frozen while they were up.
		ViewServers: a.taxonomyWorksViewServers(reqCtx, target),
		RelatedIDs:  []string{entity.VirtualID},
	}
	if roundID == "" && start == 0 {
		build, ok := a.taxonomyWorksBuild(w, r, kind, target, query)
		if !ok {
			return
		}
		listing.Build = build
	}
	a.serveItemsListing(w, r, listing)
}

// taxonomyWorksTarget is the minimal proof a works listing needs: the entity's
// virtual ID and the physical instances that provably own it. The ordinary
// Items taxonomy-filter path can build the same target from a resolved filter
// ID, so it reuses this listing seam instead of collecting a second catalog.
type taxonomyWorksTarget struct {
	VirtualID string
	Instances []AdditionalInstance
}

func taxonomyWorksPath(kind taxonomyDetailKind, virtualID string) string {
	return "/" + kind.route + "/" + virtualID + "/Credits"
}

// taxonomyWorksViewServers names the authorized servers that provably own one
// entity, in configuration order. The temporary online flag is deliberately
// excluded: a server that drops for a moment must not invalidate the frozen
// round that was built while it was readable.
func (a *App) taxonomyWorksViewServers(reqCtx *RequestContext, target taxonomyWorksTarget) []string {
	owned := map[string]bool{}
	for _, instance := range target.Instances {
		if instance.ServerID != "" {
			owned[instance.ServerID] = true
		}
	}
	cfg := a.ConfigStore.Snapshot()
	servers := make([]string, 0, len(owned))
	for _, upstream := range cfg.Upstream {
		if owned[upstream.ID] && a.canUseAggregatedServer(reqCtx, upstream.ID) {
			servers = append(servers, upstream.ID)
		}
	}
	return servers
}

// taxonomyWorksScope resolves the readable copies of one entity in configuration
// order. Only servers that provably own the entity are queried; an in-scope
// owner that is offline makes the listing incomplete instead of exact.
func (a *App) taxonomyWorksScope(reqCtx *RequestContext, target taxonomyWorksTarget) (clients []*UpstreamClient, missing int) {
	owned := map[string]bool{}
	for _, instance := range target.Instances {
		if instance.ServerID != "" {
			owned[instance.ServerID] = true
		}
	}
	cfg := a.ConfigStore.Snapshot()
	for _, upstream := range cfg.Upstream {
		if !owned[upstream.ID] || !a.canUseAggregatedServer(reqCtx, upstream.ID) {
			continue
		}
		client := a.Upstream.ClientByID(upstream.ID)
		if client == nil || !client.IsOnline() {
			missing++
			continue
		}
		clients = append(clients, client)
	}
	return clients, missing
}

// taxonomyWorksBuild prepares the fresh-round collector for one entity's works.
// The virtual filter ID goes to the shared scanner, which translates it per
// server and turns a server that does not own the entity into a complete empty
// result. query carries the client's own filters and sort.
//
// Only the person credits chain is wired here; the other taxonomy works filters
// belong to the ordinary Items path, which owns their per-server translation
// (translateTaxonomyFilterQuery is that shared seam).
func (a *App) taxonomyWorksBuild(w http.ResponseWriter, r *http.Request, kind taxonomyDetailKind, target taxonomyWorksTarget, query url.Values) (catalogBrowseBuild, bool) {
	reqCtx := requestContextFrom(r.Context())
	if kind.worksFilter != "PersonIds" {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"kind":      "taxonomy-works-unsupported",
			"message":   "该类型暂不支持作品列表",
			"retryable": false,
		})
		return nil, false
	}
	// Local per-user state filters cannot be answered from the shared upstream
	// account: its watched/played flags belong to another user. The ordinary
	// catalog path replaces them with the local filter; this works listing has
	// no such filter yet, so it refuses explicitly instead of returning someone
	// else's rows.
	if isUserRestricted(r) && fallbackCarriesLocalStateFilters(query) {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"kind":      "taxonomy-works-local-state-unsupported",
			"message":   "作品列表暂不支持本地观看状态筛选",
			"retryable": false,
		})
		return nil, false
	}
	clients, missing := a.taxonomyWorksScope(reqCtx, target)
	if len(clients) == 0 {
		if missing > 0 {
			writeTaxonomyDetailIncomplete(w, "works-upstream-offline")
		} else {
			a.writeRouteAccessError(w, http.StatusForbidden)
		}
		return nil, false
	}
	// Paging belongs to the proxy: the frozen round cuts the page after
	// authorization and deduplication. A virtual ParentId means nothing to a
	// works filter, so it is not forwarded as an upstream container.
	scanQuery := cloneValues(query)
	deleteQueryValues(scanQuery, "StartIndex", "Limit", catalogBrowseParam, "ParentId", "parentId", "parentid")
	setQueryValue(scanQuery, "Recursive", "true")
	setQueryValue(scanQuery, kind.worksFilter, target.VirtualID)
	appendTaxonomyWorksFields(scanQuery)
	build := func() ([]map[string]any, bool, bool) {
		results, incomplete := a.fetchCatalogCountCandidates(r.Context(), reqCtx, clients, scanQuery)
		merged, items, incompleteOut := a.finalizeCatalogRootCandidates(r, results, incomplete, false)
		if !a.parentalResponseReady(w, r, merged) {
			return nil, false, false
		}
		incompleteOut = incompleteOut || missing > 0 || incompleteResultsMarked(w) || payloadMarksIncomplete(merged)
		if _, unconfirmed := a.parentalReadCounts(r); unconfirmed > 0 {
			incompleteOut = true
		}
		if err := sortCatalogItems(items, query); err != nil {
			writeCatalogSortError(w, err)
			return nil, false, false
		}
		if incompleteOut {
			a.warnTruncatedMerge(len(items))
		}
		return items, incompleteOut, true
	}
	return build, true
}

// appendTaxonomyWorksFields asks the upstream for the fields parental filtering,
// episode identity and deduplication read, without dropping what the client
// already requested.
func appendTaxonomyWorksFields(query url.Values) {
	wanted := []string{"OfficialRating", "CustomRating", "Type", "ParentId", "SeriesId", "SeasonId", "ProviderIds", "ProductionYear"}
	key := queryKey(query, "Fields")
	if key == "" {
		key = "Fields"
	}
	existing := splitQueryList(strings.Join(query[key], ","))
	seen := make(map[string]bool, len(existing))
	fields := make([]string, 0, len(existing)+len(wanted))
	for _, field := range existing {
		lower := strings.ToLower(field)
		if seen[lower] {
			continue
		}
		seen[lower] = true
		fields = append(fields, field)
	}
	for _, field := range wanted {
		lower := strings.ToLower(field)
		if seen[lower] {
			continue
		}
		seen[lower] = true
		fields = append(fields, field)
	}
	setQueryValue(query, key, strings.Join(fields, ","))
}

// deleteQueryValues removes every case variant of the given parameters.
func deleteQueryValues(values url.Values, names ...string) {
	for key := range values {
		for _, name := range names {
			if strings.EqualFold(key, name) {
				delete(values, key)
				break
			}
		}
	}
}

// taxonomyFilterQueryKeys are the Items filters that carry virtual taxonomy IDs.
var taxonomyFilterQueryKeys = []string{"GenreIds", "StudioIds", "ArtistIds", "MusicGenreIds"}

// translateTaxonomyFilterQuery rewrites every virtual taxonomy filter in query
// to the ids of one upstream. It reports false when a filter names an entity
// that server does not own: querying it without the filter would return that
// server's whole library, so the caller must skip the server instead.
//
// The ordinary Items taxonomy-filter path consumes this seam; the detail routes
// reach the same translation through the shared scanner.
func (a *App) translateTaxonomyFilterQuery(values url.Values, serverID string) (url.Values, bool) {
	translated := cloneValues(values)
	for _, key := range taxonomyFilterQueryKeys {
		raw := queryValue(translated, key)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		ids, ok := a.translateTaxonomyIDs(raw, serverID)
		if !ok {
			return nil, false
		}
		setQueryValue(translated, key, ids)
	}
	if people := queryValue(translated, "PersonIds"); strings.TrimSpace(people) != "" {
		result := translateBatchIDQueryForServer(url.Values{"PersonIds": []string{people}}, serverID, a.IDStore)
		if result.Err != nil || result.Empty {
			return nil, false
		}
		setQueryValue(translated, "PersonIds", result.Query.Get("PersonIds"))
	}
	return translated, true
}
