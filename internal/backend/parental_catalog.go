package backend

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (a *App) writeMergedParentalResponse(w http.ResponseWriter, r *http.Request, results []upstreamItemsResult, incomplete bool) {
	if requestAbandoned(r.Context()) {
		return
	}
	results = a.parentalVisibleResults(r, results)
	items := a.mergeRoundRobinItemsWithOptions(results, a.clientFacingUserIDFor(r), mergeOptions{deferPersist: true})
	if err := validateCatalogSort(r.URL.Query()); err != nil {
		writeCatalogSortError(w, err)
		return
	}
	if strings.TrimSpace(firstQueryValue(r.URL.Query(), "SortBy", "sortBy")) != "" {
		if err := sortCatalogItems(items, r.URL.Query()); err != nil {
			writeCatalogSortError(w, err)
			return
		}
	} else if strings.Contains(strings.ToLower(r.URL.Path), "/resume") {
		sortResumeItemsByLastPlayed(items)
	}
	payload := paginateItems(items, r.URL.Query())
	if incomplete {
		markIncompleteResults(w, payload)
	}
	if !a.strictSanitizedUserDataItems(w, r, asItems(payload)) {
		return
	}
	a.sanitizeRestrictedItemMedia(r, asItems(payload))
	if !a.parentalResponseReady(w, r, payload) || !a.persistPageOrUnavailable(w, payload) {
		return
	}
	if incompleteResultsMarked(w) {
		markIncompleteResults(w, payload)
	}
	writeJSON(w, http.StatusOK, payload)
}

// containerClients resolves the readable instances of one container. A container
// is scoped to the route's server and its verified copies, never to every
// aggregated server: another library must not answer for this ParentId.
func (a *App) containerClients(reqCtx *RequestContext, resolved *routeResolution) []*UpstreamClient {
	instances := a.collectAllowedInstances(reqCtx, resolved)
	clients := make([]*UpstreamClient, 0, len(instances))
	seen := make(map[string]bool, len(instances))
	for _, instance := range instances {
		if instance.Client == nil || seen[instance.ServerID] {
			continue
		}
		seen[instance.ServerID] = true
		clients = append(clients, instance.Client)
	}
	if len(clients) == 0 && resolved != nil && resolved.Client != nil {
		clients = append(clients, resolved.Client)
	}
	return clients
}

// buildUserContainerBrowse resolves and translates the upstream query only for
// a new round. Continuations use the original virtual ParentId in their key.
func (a *App) buildUserContainerBrowse(w http.ResponseWriter, r *http.Request, parentID string, requested url.Values) catalogBrowseBuild {
	return func() ([]map[string]any, bool, bool) {
		reqCtx := requestContextFrom(r.Context())
		resolved, status := a.resolveRouteForRequest(reqCtx, parentID)
		if status != 0 || resolved == nil {
			// An unavailable or unauthorized container is not a confirmed empty
			// library: answer the route-access error instead of an empty 200 that a
			// client would cache as "this folder is empty" (review C-04).
			if status == 0 {
				status = http.StatusNotFound
			}
			a.writeRouteAccessError(w, status)
			return nil, false, false
		}
		query := cloneValues(requested)
		setQueryValue(query, "ParentId", resolved.OriginalID)
		// 分类过滤保持虚拟 ID：共享扫描会按每台服务器翻译一次。这里若先翻译，
		// 后续 localFilterServerQuery 会把原始 ID 当成未知虚拟 ID（并且隐藏库
		// 场景还会再翻译一次），导致容器被误判为没有候选。
		filter, localFilter := a.prepareLocalUserFilter(w, r, query)
		if !localFilter {
			ensureCatalogSortFields(query)
		}
		return a.containerBrowseBuild(w, r, resolved, query, filter, localFilter)()
	}
}

// containerBrowseBuild collects the bounded candidate set of one container (a
// library or any other ParentId) and returns the frozen member list of a browse
// round. The client's page window is never forwarded upstream: the round holds
// the container's candidates and every page is cut from it, so a later scan or a
// newly added item cannot move entries under a reader.
//
// Parental visibility, the local user-state filter, the private-account
// UserData overlay and the virtual-ID rewrite all keep their existing order; a
// partial candidate set stays incomplete instead of becoming an exact total.
func (a *App) containerBrowseBuild(w http.ResponseWriter, r *http.Request, resolved *routeResolution, query url.Values, filter userStateFilter, localFilter bool) catalogBrowseBuild {
	original := r.URL.Query()
	return func() ([]map[string]any, bool, bool) {
		if localFilter && filter.contradictory() {
			return []map[string]any{}, false, true
		}
		if localFilter && filter.positive() {
			// The local positive set already had to name every candidate of this
			// container, so the round freezes exactly what the user may page through.
			results, partial := a.fetchLocalFilterCandidates(r, query, "/Users/%s/Items", resolved.ServerID, filter)
			items := make([]map[string]any, 0, len(results))
			for _, result := range results {
				items = append(items, result.Items...)
			}
			items = a.parentalFilterServerItems(r, resolved.Client, items)
			a.rewriteItems(items, resolved.ServerID, a.clientFacingUserIDFor(r))
			if !a.parentalResponseReady(w, r, nil) {
				return nil, false, false
			}
			partial = partial || incompleteResultsMarked(w)
			kept, recency, err := a.filterCatalogItemsByLocalState(r, items, filter)
			if err != nil {
				a.writeLocalWatchReadError(w, err)
				return nil, false, false
			}
			localItemSort(kept, query, recency)
			return kept, partial, true
		}
		// The shared scanner performs the one translation from the original virtual
		// taxonomy ids, so the container query must still carry the virtual value.
		if genre := firstQueryValue(original, "GenreIds", "genreIds", "genreids"); genre != "" {
			setQueryValue(query, "GenreIds", genre)
		}
		a.requestMergedCandidateSet(query)
		reqCtx := requestContextFrom(r.Context())
		clients := a.containerClients(reqCtx, resolved)
		results, incomplete := a.fetchItemsFromClients(r.Context(), reqCtx, clients, "/Users/%s/Items", query, nil, nil)
		usable := false
		for i := range results {
			if results[i].Err != nil && len(results[i].Items) == 0 {
				continue
			}
			usable = true
			results[i].Items = a.parentalFilterServerItems(r, a.Upstream.ClientByID(results[i].ServerID), results[i].Items)
		}
		if !usable {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to load item candidates"})
			return nil, false, false
		}
		merged := a.mergedItemsPayload(results, a.clientFacingUserIDFor(r))
		if !a.parentalResponseReady(w, r, merged) {
			return nil, false, false
		}
		incomplete = incomplete || incompleteResultsMarked(w)
		items := asItems(merged)
		if localFilter {
			// A pure-negative IsUnplayed filter keeps the directory candidates and
			// removes this user's played aliases; the positive predicates were
			// handled by the ID-driven branch above.
			kept, recency, err := a.filterCatalogItemsByLocalState(r, items, filter)
			if err != nil {
				a.writeLocalWatchReadError(w, err)
				return nil, false, false
			}
			localItemSort(kept, query, recency)
			return kept, incomplete, true
		}
		// The client's order is applied to the frozen members, not to one upstream
		// page: the scan window is not the page window.
		if err := sortCatalogItems(items, query); err != nil {
			writeCatalogSortError(w, err)
			return nil, false, false
		}
		return items, incomplete, true
	}
}

func (a *App) recordShowDisplaySource(item map[string]any, virtualID, serverID string, batch *idWriteBatch) {
	originalID, _ := item["_originalId"].(string)
	a.IDStore.SetDisplaySource(virtualID, serverID, originalID)
	recordImageSourceTags(batch, virtualID, serverID, originalID, item)
	if tag, ok := primaryImageTag(item); ok {
		batch.SetImageSource(virtualID, "Primary", tag, serverID, originalID)
	}
}

type showIdentityGroup struct {
	virtualID string
	members   []dedupFacts
}
type showIdentityGroups map[string][]*showIdentityGroup

// Identity registration includes denied copies; only visible metadata is filtered.
// This preserves the original virtual ID when the first copy is restricted.
func (a *App) registerShowIdentities(rows []map[string]any, serverID string, episodes bool, identities showIdentityGroups, batch *idWriteBatch) map[string]*showIdentityGroup {
	byID := make(map[string]*showIdentityGroup, len(rows))
	for _, item := range rows {
		registerResponseRelations(item, serverID, a.IDStore, batch)
		index, ok := numericInt(item["IndexNumber"])
		id, _ := item["Id"].(string)
		if !ok || id == "" {
			continue
		}
		key := strconv.Itoa(index)
		if episodes {
			season, ok := numericInt(item["ParentIndexNumber"])
			if !ok {
				continue
			}
			key = strconv.Itoa(season) + ":" + key
		}
		var facts dedupFacts
		if episodes {
			facts = dedupFactsOf(item)
		}
		var group *showIdentityGroup
		for _, candidate := range identities[key] {
			if !episodes || episodeGroupAccepts(candidate.members, facts) {
				group = candidate
				break
			}
		}
		if group == nil {
			group = &showIdentityGroup{virtualID: batch.GetOrCreateVirtualID(id, serverID)}
			identities[key] = append(identities[key], group)
		} else {
			batch.AssociateAdditionalInstance(group.virtualID, id, serverID)
		}
		if episodes {
			group.members = append(group.members, facts)
			byID[id] = group
		}
	}
	return byID
}

// Register identity facts before filtering, then build the visible metadata
// view only from allowed concrete copies. Never merge a denied DTO's fields
// and subsequently decide the permissions of the entire identity group.
//
// The first pass is identity-only on purpose: it associates the copies of one
// logical item (so the visible merge and later pages keep a stable virtual id),
// but it must not publish the denied copy as the global display/image route for
// that id. Otherwise a group with no visible copy at all would leave a source
// pointing at an invisible instance behind (review C-14). The visible merge that
// follows writes the display/image sources for what this user is actually served.
func (a *App) parentalVisibleResults(r *http.Request, results []upstreamItemsResult) []upstreamItemsResult {
	session := a.parentalSessionFor(r)
	if !session.restricted() {
		return results
	}
	facts := make([]upstreamItemsResult, len(results))
	count := 0
	for i, result := range results {
		facts[i] = result
		facts[i].Items = cloneCatalogRawItems(result.Items)
		count += len(result.Items)
	}
	a.mergeRoundRobinIdentityFacts(facts, a.clientFacingUserIDFor(r))
	// Prefetch across independent upstreams. Apply decisions to each server's
	// original window so response order stays independent of fetch timing.
	targets := make([]parentalTarget, 0, count)
	for _, result := range results {
		targets = appendParentalServerTargets(targets, a.Upstream.ClientByID(result.ServerID), result.Items)
	}
	a.prefetchParentalTargets(r, session, targets)
	visible := make([]upstreamItemsResult, len(results))
	for i, result := range results {
		end := len(result.Items)
		visible[i] = result
		visible[i].Items = a.applyParentalTargetDecisions(r, session, targets[:end])
		targets = targets[end:]
	}
	return visible
}
