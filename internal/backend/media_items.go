package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var errBatchQueryNoItems = errors.New("batch query has no IDs for this upstream")

// maxRatingFor returns the requesting proxy user's parental ceiling.
// 0 means "no restriction" (also returned for admins and unknown users).
func (a *App) maxRatingFor(r *http.Request) int {
	if a.UserStore == nil {
		return 0
	}
	uid := a.clientFacingUserIDFor(r)
	if uid == "" {
		return 0
	}
	if u := a.UserStore.Get(uid); u != nil {
		return u.MaxParentalRating
	}
	return 0
}

// parentalPolicyFor returns the requesting user's ceiling and block-unrated flag.
// Both are zero/false for admins and unknown users (no restriction).
func (a *App) parentalPolicyFor(r *http.Request) (int, bool) {
	if rc := requestContextFrom(r.Context()); rc != nil && rc.Parental != nil {
		return rc.Parental.maxRating, rc.Parental.blockUnrated
	}
	if a.UserStore == nil {
		return 0, false
	}
	uid := a.clientFacingUserIDFor(r)
	if uid == "" {
		return 0, false
	}
	if u := a.UserStore.Get(uid); u != nil {
		return u.MaxParentalRating, u.BlockUnratedItems
	}
	return 0, false
}

// parentalFilter drops items failing the user's parental policy.
func (a *App) parentalFilter(r *http.Request, items []map[string]any) []map[string]any {
	maxR, blockUnrated := a.parentalPolicyFor(r)
	return filterItemsByPolicy(items, maxR, blockUnrated)
}

// parentalAllow reports whether a single item passes the user's parental policy.
func (a *App) parentalAllow(r *http.Request, item map[string]any) bool {
	maxR, blockUnrated := a.parentalPolicyFor(r)
	return itemAllowedByPolicy(item, maxR, blockUnrated)
}

func (a *App) handleItemsCollection(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	// The browse-round id is our own paging state: consume it here so it can never
	// reach an upstream, and never ignore it on a path that cannot serve a round.
	roundID := takeCatalogBrowseID(query)
	browseStart, browseLimit := catalogBrowseWindow(query)
	// A root ParentId is a local placeholder, not an upstream container: serve it
	// through the same root listing as the user-scoped endpoint (including the
	// same frozen browse round and raw scan key), and never forward the
	// placeholder. A batch query defines its own closed candidate set, so it
	// keeps its existing branch with the placeholder already removed.
	rootParent := stripLocalRootParentID(query)
	if rootParent && !hasBatchIDQuery(query) {
		a.serveCatalogRootListing(w, r, catalogRootListing{
			Query: query, RoundID: roundID, Start: browseStart, Limit: browseLimit,
		})
		return
	}
	// A proxy-local playlist/collection is not an upstream container. Its ParentId
	// is answered from local state before the ordinary classification below, so
	// the local ID is never forwarded upstream or handed to the ID rewriter.
	if parentID := itemsCatalogParentID(query); parentID != "" {
		if container, ok := a.localMediaContainer(parentID); ok {
			a.serveLocalMediaContainerItems(w, r, container, localContainerItemsPath, query, roundID, browseStart, browseLimit)
			return
		}
		// An ID in a local-container namespace can never name an upstream container.
		// A deleted/unknown one is therefore a plain 404, not a pass-through that
		// would send this proxy-owned ID to an upstream.
		if isLocalMediaListContainerID(parentID) {
			a.writeRouteAccessError(w, http.StatusNotFound)
			return
		}
	}
	if catalogHasRandomSort(query) {
		if err := validateCatalogSort(query); err != nil {
			writeCatalogSortError(w, err)
			return
		}
	}
	batchQuery := hasBatchIDQuery(query)
	searchQuery := strings.TrimSpace(queryValue(query, "SearchTerm")) != ""
	if !batchQuery && !searchQuery && !catalogHasRandomSort(query) {
		// An ordinary listing is classified before it is answered: a real
		// virtual ParentId browses that container, a ParentId-free request is the
		// merged whole-catalog browse, and an anchored or unknown target keeps the
		// historical pass-through contract (design E.1).
		a.serveOrdinaryItemsListing(w, r, catalogRootListing{
			Query: query, RoundID: roundID, Start: browseStart, Limit: browseLimit,
		})
		return
	}
	if batchQuery {
		if err := validateBatchIDQuery(query); err != nil {
			invalidBatchIDResponse(w)
			return
		}
	}
	// A filtered episode list still belongs to its season or series. The
	// container scanner translates both ParentId and batch IDs per copy.
	if itemsCatalogParentID(query) != "" && isEpisodeListing(query) {
		a.serveItemsContainerListing(w, r, catalogRootListing{
			Query: query, RoundID: roundID, Start: browseStart, Limit: browseLimit,
		})
		return
	}
	// A batch query has a closed candidate set. SearchTerm uses the bounded catalog
	// scanner instead, so the client page is never forwarded to each upstream.
	//
	// The frozen round identity is the client's original semantic query: the local
	// predicate is stripped from the scan query below (the shared account cannot
	// answer it), but IsPlayed and IsUnplayed are different listings and must not
	// share one round or one implicit paging key.
	identity := cloneValues(query)
	var filter userStateFilter
	var localFilter bool
	if batchQuery {
		filter, localFilter = a.localUserStateIntersect(w, r, query)
	} else {
		filter, localFilter = a.prepareLocalUserFilter(w, r, query)
		a.requestMergedCandidateSet(query)
	}
	if !localFilter {
		if err := validateCatalogSort(r.URL.Query()); err != nil {
			writeCatalogSortError(w, err)
			return
		}
		ensureCatalogSortFields(query)
	}
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	if len(clients) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}

	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}

	// Collection only happens for a new round. A page of an existing round is
	// answered from its frozen members, so a slow or unstable upstream cannot
	// move entries under a reader who is already paging (design §4.1).
	build := func() ([]map[string]any, bool, bool) {
		if localFilter && filter.contradictory() {
			return []map[string]any{}, false, true
		}
		var collected []upstreamItemsResult
		var incomplete bool
		switch {
		case batchQuery && localFilter && filter.positive():
			// A closed ID set still uses the ID-driven positive collector: the
			// local records name the subset this user is filtering for (the
			// historical batch contract is unchanged).
			collected, incomplete = a.fetchLocalFilterCandidates(r, query, "/Items", "", filter)
		case batchQuery:
			// Batch IDs are the complete candidate set, but StartIndex/Limit are still
			// applied once after merging. Do not let an upstream page this set first;
			// a locally-answered filter is applied to the closed set afterwards.
			scanQuery := cloneValues(query)
			prepareUpstreamCatalogRandom(scanQuery)
			setQueryValue(scanQuery, "StartIndex", "0")
			setQueryValue(scanQuery, "Limit", strconv.Itoa(maxBatchIDCount))
			tasks := make([]upstreamTask, len(clients))
			for i, client := range clients {
				c := client
				tasks[i] = upstreamTask{
					index: i,
					fn: func(bgCtx context.Context) upstreamItemsResult {
						translated := translateBatchIDQueryForServer(scanQuery, c.ID, a.IDStore)
						if translated.Err != nil {
							return upstreamItemsResult{Err: translated.Err}
						}
						if translated.Empty {
							return upstreamItemsResult{ServerID: c.ID, Complete: true}
						}
						// 闭合批次里可能同时带分类过滤条件（例如 PersonIds）；它们
						// 与普通查询一样要按服务器翻译，否则虚拟 ID 会原样发上游。
						// 未知虚拟 ID 无法翻译：候选集只能是下界，不能让批次路径把
						// 它当成完整集合。
						if a.taxonomyFilterUnknownID(translated.Query) {
							return upstreamItemsResult{Err: errTaxonomyFilterIDUnknown}
						}
						serverQuery, translatable := a.translateTaxonomyFilterQuery(translated.Query, c.ID)
						if !translatable {
							return upstreamItemsResult{ServerID: c.ID, Complete: true}
						}
						payload, err := c.RequestJSON(bgCtx, reqCtx, a.Identity, http.MethodGet, "/Items", serverQuery, nil)
						if err != nil {
							return upstreamItemsResult{Err: err}
						}
						return upstreamItemsResult{ServerID: c.ID, Items: asItems(payload), Complete: true}
					},
				}
			}
			var report aggregationReport
			collected, report = a.aggregateUpstreamsWithReport(r.Context(), aggregationConfig{
				gracePeriod:   time.Duration(cfg.Timeouts.SearchGracePeriod) * time.Millisecond,
				globalTimeout: globalTimeout,
			}, tasks)
			incomplete = report.Incomplete
		case localFilter && filter.positive():
			// A positive local predicate names its candidates from the local records,
			// so the ID-driven collector bounds the upstream work instead of a full
			// search scan. A pure-negative IsUnplayed filter keeps the directory
			// candidate set and excludes the played aliases afterwards.
			collected, incomplete = a.fetchLocalFilterCandidates(r, query, "/Items", "", filter)
		default:
			collected, incomplete = a.fetchItemsAcrossUpstreams(r.Context(), reqCtx, "/Items", query, nil)
		}
		if requestAbandoned(r.Context()) {
			return nil, false, false
		}
		collected = a.parentalVisibleResults(r, collected)
		// Series identity completion has to happen before any episode signature is
		// computed (design §3.1/§3.4); without it a direct episode search sees the
		// same episode twice.
		seriesResolution := a.ensureEpisodeSeriesIdentities(r.Context(), reqCtx, collected, requestCatalogBudget(reqCtx))
		if !seriesResolution.ParentFactsComplete {
			incomplete = true
		}
		// Keep the restricted pre-pass mappings deferred through the visible
		// merge. The listing writer persists the page after sorting and filtering.
		merged := a.mergedItemsPayloadWithOptions(collected, a.clientFacingUserIDFor(r), mergeOptions{
			deferPersist: a.parentalSessionFor(r).restricted(),
		})
		items := asItems(merged)
		if !a.parentalResponseReady(w, r, merged) {
			return nil, false, false
		}
		incomplete = incomplete || w.Header().Get("X-EIO-Results-Incomplete") == "true"
		if localFilter {
			kept, recency, err := a.filterCatalogItemsByLocalState(r, items, filter)
			if err != nil {
				a.writeLocalWatchReadError(w, err)
				return nil, false, false
			}
			localItemSort(kept, query, recency)
			return kept, incomplete, true
		}
		if err := sortCatalogItems(items, query); err != nil {
			writeCatalogSortError(w, err)
			return nil, false, false
		}
		return items, incomplete, true
	}
	a.serveItemsListing(w, r, catalogBrowseListing{Path: "/Items", Query: query, Identity: identity, RoundID: roundID, Start: browseStart, Limit: browseLimit, Build: build})
}

func isEpisodeListing(query url.Values) bool {
	for key, values := range query {
		if !strings.EqualFold(key, "IncludeItemTypes") {
			continue
		}
		for _, value := range values {
			for _, itemType := range strings.Split(value, ",") {
				if strings.EqualFold(strings.TrimSpace(itemType), "Episode") {
					return true
				}
			}
		}
	}
	return false
}

func (a *App) handleUserItems(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	// Our own paging state: consumed here, never forwarded to an upstream.
	roundID := takeCatalogBrowseID(query)
	browseStart, browseLimit := catalogBrowseWindow(query)
	// The local aggregated root is a proxy-owned placeholder. It must never reach
	// an upstream, and browsing it is the ordinary root listing this endpoint
	// already serves, so remove it before the listing (and its snapshot/round key)
	// is built.
	stripLocalRootParentID(query)
	if catalogHasRandomSort(query) {
		if err := validateCatalogSort(query); err != nil {
			writeCatalogSortError(w, err)
			return
		}
	}
	if hasBatchIDQuery(query) && validateBatchIDQuery(query) != nil {
		invalidBatchIDResponse(w)
		return
	}
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	if parentID != "" && parentID != "0" {
		// Same local-container split as GET /Items: a proxy-local playlist/collection
		// is browsed from local state, never forwarded as an unknown ParentId.
		if container, ok := a.localMediaContainer(parentID); ok {
			a.serveLocalMediaContainerItems(w, r, container, localContainerUserItemsPath, query, roundID, browseStart, browseLimit)
			return
		}
		if isLocalMediaListContainerID(parentID) {
			a.writeRouteAccessError(w, http.StatusNotFound)
			return
		}
		build := a.buildUserContainerBrowse(w, r, parentID, query)
		if isEpisodeListing(query) {
			// Use the same physical parents and episode identities as /Items.
			build = a.buildItemsContainerBrowse(w, r, parentID, query)
		}
		a.serveItemsListing(w, r, catalogBrowseListing{
			Path:        "/Users/{user}/Items",
			Query:       query,
			RoundID:     roundID,
			Start:       browseStart,
			Limit:       browseLimit,
			ViewServers: a.browseContainerViewServers(requestContextFrom(r.Context()), parentID),
			RelatedIDs:  []string{parentID},
			Build:       build,
		})
		return
	}
	a.serveCatalogRootListing(w, r, catalogRootListing{
		Query: query, RoundID: roundID, Start: browseStart, Limit: browseLimit,
	})
}

func (a *App) handleUserItemsLatest(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	// Latest answers with a bare array and never publishes a round, so it cannot
	// serve one either: a presented round id is refused instead of returning a
	// live page, and our own paging state never travels upstream.
	if takeCatalogBrowseID(query) != "" {
		writeCatalogBrowseError(w, catalogBrowseRequired)
		return
	}
	if err := validateCatalogSort(query); err != nil {
		writeCatalogSortError(w, err)
		return
	}
	ensureCatalogSortFields(query)
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	if parentID != "" {
		resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), parentID)
		if routeStatus != 0 || resolved == nil {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		setQueryValue(query, "ParentId", resolved.OriginalID)
		setQueryValue(query, "UserId", resolved.Client.clientUserID())
		setQueryValue(query, "StartIndex", "0")
		window := a.latestCandidateLimit(r)
		setQueryValue(query, "Limit", strconv.Itoa(window))
		prepareUpstreamCatalogRandom(query)
		payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Users/"+resolved.Client.clientUserID()+"/Items/Latest", query, nil)
		if requestAbandoned(r.Context()) {
			return
		}
		if err != nil {
			if a.Logger != nil {
				reason, status := "read-or-decode", 0
				if response, ok := asUpstreamResponseError(err); ok {
					reason, status = "upstream-status", response.StatusCode
				} else if errors.Is(err, errUpstreamRedirectNotFollowed) {
					reason = "redirect-disabled"
				} else if prep, ok := asPreparationError(err); ok {
					reason = prep.Kind
				} else if diagnosticError(err) == "timeout" {
					reason = "timeout"
				}
				a.Logger.Warnf("items_latest trace=%s server=%s status=%d reason=%s window=%d", playbackTraceID(r), resolved.ServerID, status, reason, window)
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed", "kind": "upstream-unavailable"})
			return
		}
		raw := asItems(payload)
		if a.scanCapped(payload, len(raw), window) {
			markIncompleteResultsHeader(w)
		}
		items := a.parentalFilterServerItems(r, resolved.Client, raw)
		randomOrder := catalogHasRandomSort(r.URL.Query())
		if randomOrder {
			// Random order is keyed on virtual IDs, which must exist before sorting.
			a.rewriteItems(items, resolved.ServerID, a.clientFacingUserIDFor(r))
		}
		// Order and page on upstream data first: only the emitted page is
		// rewritten (registering virtual IDs) and overlaid with local state, so a
		// home-screen row no longer maps and sanitizes the whole candidate scan.
		if err := sortLatestItems(items, r.URL.Query()); err != nil {
			writeCatalogSortError(w, err)
			return
		}
		paged := pageItemsArray(items, r.URL.Query())
		pageItems := asItems(paged)
		if !randomOrder {
			a.rewriteItems(pageItems, resolved.ServerID, a.clientFacingUserIDFor(r))
		}
		if !a.strictSanitizedUserDataItems(w, r, pageItems) || !a.parentalResponseReady(w, r, nil) {
			return
		}
		a.sanitizeRestrictedItemMedia(r, pageItems)
		writeJSON(w, http.StatusOK, paged)
		return
	}
	a.requestMergedCandidateSet(query)
	latestGrace := time.Duration(a.ConfigStore.Snapshot().Timeouts.LatestGracePeriod) * time.Millisecond
	results, incomplete := a.fetchItemsAcrossUpstreamsWithGrace(r.Context(), requestContextFrom(r.Context()), "/Users/%s/Items/Latest", query, nil, &latestGrace)
	if requestAbandoned(r.Context()) {
		return
	}
	results = a.parentalVisibleResults(r, results)
	for i := range results {
		results[i].Items = a.parentalFilterServerItems(r, a.Upstream.ClientByID(results[i].ServerID), results[i].Items)
	}
	reqCtx := requestContextFrom(r.Context())
	seriesResolution := a.ensureEpisodeSeriesIdentities(r.Context(), reqCtx, results, requestCatalogBudget(reqCtx))
	if !seriesResolution.ParentFactsComplete {
		incomplete = true
	}
	allItems := a.mergeRoundRobinItemsWithOptions(results, a.clientFacingUserIDFor(r), mergeOptions{deferPersist: true})
	if err := sortLatestItems(allItems, r.URL.Query()); err != nil {
		writeCatalogSortError(w, err)
		return
	}
	if !a.parentalResponseReady(w, r, nil) {
		return
	}
	paged := pageItemsArray(allItems, r.URL.Query())
	if !a.strictSanitizedUserDataItems(w, r, asItems(paged)) {
		return
	}
	a.sanitizeRestrictedItemMedia(r, asItems(paged))
	if incomplete || w.Header().Get("X-EIO-Results-Incomplete") == "true" {
		markIncompleteResultsHeader(w)
	}
	if !a.persistPageOrUnavailable(w, paged) {
		return
	}
	writeJSON(w, http.StatusOK, paged)
}

// latestCandidateLimit bounds the single-library Latest scan. Upstream Latest is
// already newest-first, so with the default order and no local filtering the
// requested page plus headroom is enough; a custom or random order, or parental
// filtering, still needs the full scan. The cross-upstream branch keeps the
// shared snapshot window: its key ignores Limit and Latest cannot be resumed.
func (a *App) latestCandidateLimit(r *http.Request) int {
	query := r.URL.Query()
	if !latestDefaultOrder(query) || a.parentalSessionFor(r).restricted() {
		return a.limits().scan
	}
	start, limit := 0, 20
	if v, err := strconv.Atoi(queryValue(query, "StartIndex")); err == nil && v > 0 {
		start = v
	}
	if v, err := strconv.Atoi(queryValue(query, "Limit")); err == nil && v > 0 {
		limit = v
	}
	return min(max((start+limit)*2, latestMinCandidates), a.limits().scan)
}

const latestMinCandidates = 100

func latestDefaultOrder(query url.Values) bool {
	sortBy := strings.TrimSpace(firstQueryValue(query, "SortBy", "sortBy"))
	if sortBy == "" {
		return true
	}
	order := strings.TrimSpace(firstQueryValue(query, "SortOrder", "sortOrder"))
	return strings.EqualFold(sortBy, "DateCreated") && strings.EqualFold(order, "Descending")
}

func sortLatestItems(items []map[string]any, query url.Values) error {
	if strings.TrimSpace(firstQueryValue(query, "SortBy", "sortBy")) == "" {
		return sortCatalogItems(items, url.Values{"SortBy": {"DateCreated"}, "SortOrder": {"Descending"}})
	}
	return sortCatalogItems(items, query)
}

func pageItemsArray(items []map[string]any, query url.Values) []any {
	pageQuery := cloneValues(query)
	if queryKey(pageQuery, "Limit") == "" {
		setQueryValue(pageQuery, "Limit", "20")
	}
	page := paginateItems(items, pageQuery)
	if result, ok := page["Items"].([]any); ok {
		return result
	}
	return []any{}
}

func (a *App) handleUserItemByID(w http.ResponseWriter, r *http.Request) {
	defer a.logDetailStage(r, "total", time.Now())
	// Local containers are answered before the physical route lookup: their ID is
	// owned by this proxy and has no upstream mapping.
	if container, ok := a.localMediaContainer(r.PathValue("itemId")); ok {
		a.serveLocalMediaContainerDetail(w, r, container)
		return
	}
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), r.PathValue("itemId"))
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	instances := a.collectAllowedInstances(reqCtx, resolved)
	if len(instances) <= 1 {
		query := itemDetailQuery(r, resolved.Client)
		started := time.Now()
		payload, err := resolved.Client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet,
			"/Users/"+resolved.Client.clientUserID()+"/Items/"+resolved.OriginalID, query, nil)
		a.logDetailStage(r, "primary", started)
		a.noteItemDetailResult(resolved.ServerID, resolved.OriginalID, err)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed", "kind": "upstream-unavailable"})
			return
		}
		if item, ok := payload.(map[string]any); ok {
			discoveryIncomplete := a.discoverItemCopies(r, resolved, item)
			refreshed, refreshStatus := a.resolveRouteForRequest(reqCtx, r.PathValue("itemId"))
			if refreshStatus == 0 {
				instances = a.collectAllowedInstances(reqCtx, refreshed)
			}
			if len(instances) > 1 {
				a.handleMergedItemDetail(w, r, instances, &fetchedItemDetail{
					serverID:   resolved.ServerID,
					originalID: resolved.OriginalID,
					data:       item,
					incomplete: discoveryIncomplete,
				})
				return
			}
			if discoveryIncomplete {
				item["EioIncompleteSources"] = true
			}
		}
		cfg := a.ConfigStore.Snapshot()
		annotateItemSources(payload, resolved.Client)
		a.prepareDetailSubtitleURLs(r, payload, resolved.ServerID, resolved.OriginalID)
		if !a.rewriteDetailIDs(w, r, payload, resolved.ServerID, cfg.Server.ID) {
			return
		}
		if item, ok := payload.(map[string]any); ok {
			privacyDetailItem(r, item, r.PathValue("itemId"))
		}
		if !a.strictSanitizedUserData(w, r, r.PathValue("itemId"), payload) {
			return
		}
		// The detail DTO can be sparse (an Episode carries no rating of its
		// own); check the owning instance with parent inheritance instead of
		// trusting the response fields (plan §8.3/§8.5).
		if !a.parentalDetailAllowed(w, r, resolved.Client, resolved.OriginalID) {
			return
		}
		writeJSON(w, http.StatusOK, payload)
		return
	}

	a.handleMergedItemDetail(w, r, instances, nil)
}

func (a *App) handleItemByID(w http.ResponseWriter, r *http.Request) {
	if container, ok := a.localMediaContainer(r.PathValue("itemId")); ok {
		a.serveLocalMediaContainerDetail(w, r, container)
		return
	}
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), r.PathValue("itemId"))
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	query := cloneValues(r.URL.Query())
	deleteQueryValues(query, waitAllSourcesParam)
	// Some Emby servers expose item detail only under the authenticated user.
	// Treat a missing route as a compatibility issue before demoting this copy.
	userID := resolved.Client.clientUserID()
	if userID != "" {
		setQueryValue(query, "UserId", userID)
	}
	path := "/Items/" + url.PathEscape(resolved.OriginalID)
	payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, path, query, nil)
	if resp, ok := asUpstreamResponseError(err); ok && userID != "" && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) {
		payload, err = resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Users/"+url.PathEscape(userID)+path, query, nil)
	}
	a.noteItemDetailResult(resolved.ServerID, resolved.OriginalID, err)
	if err != nil {
		a.writeUpstreamReadFailure(w, r, err)
		return
	}
	cfg := a.ConfigStore.Snapshot()
	a.prepareDetailSubtitleURLs(r, payload, resolved.ServerID, resolved.OriginalID)
	if !a.rewriteDetailIDs(w, r, payload, resolved.ServerID, cfg.Server.ID) {
		return
	}
	if item, ok := payload.(map[string]any); ok {
		privacyDetailItem(r, item, r.PathValue("itemId"))
	}
	if !a.strictSanitizedUserData(w, r, r.PathValue("itemId"), payload) {
		return
	}
	if !a.parentalDetailAllowed(w, r, resolved.Client, resolved.OriginalID) {
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (a *App) handleItemSimilar(w http.ResponseWriter, r *http.Request) {
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), r.PathValue("itemId"))
	if routeStatus != 0 {
		if routeStatus != http.StatusNotFound {
			a.writeRouteAccessError(w, routeStatus)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	query := cloneValues(r.URL.Query())
	setQueryValue(query, "UserId", resolved.Client.clientUserID())
	payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Items/"+resolved.OriginalID+"/Similar", query, nil)
	if err != nil {
		a.writeUpstreamReadFailure(w, r, err)
		return
	}
	cfg := a.ConfigStore.Snapshot()
	// The recommendation list is content: filter it through the unified
	// parental read path before it reaches the client (plan §8.4).
	if m, ok := payload.(map[string]any); ok {
		a.parentalFilterServerPayloadItems(r, resolved.Client, m)
	}
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	if !a.parentalResponseReady(w, r, payload) {
		return
	}
	if !a.strictSanitizedUserDataItems(w, r, asItems(payload)) {
		return
	}
	a.sanitizeRestrictedResponseMedia(r, payload)
	writeJSON(w, http.StatusOK, payload)
}

func (a *App) handleItemThemeMedia(w http.ResponseWriter, r *http.Request) {
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), r.PathValue("itemId"))
	if routeStatus != 0 {
		if routeStatus != http.StatusNotFound {
			a.writeRouteAccessError(w, routeStatus)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ThemeVideosResult":     map[string]any{"Items": []any{}, "TotalRecordCount": 0},
			"ThemeSongsResult":      map[string]any{"Items": []any{}, "TotalRecordCount": 0},
			"SoundtrackSongsResult": map[string]any{"Items": []any{}, "TotalRecordCount": 0},
		})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	query := cloneValues(r.URL.Query())
	setQueryValue(query, "UserId", resolved.Client.clientUserID())
	payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Items/"+resolved.OriginalID+"/ThemeMedia", query, nil)
	if err != nil {
		a.writeUpstreamReadFailure(w, r, err)
		return
	}
	cfg := a.ConfigStore.Snapshot()
	// Theme videos/songs are content items nested under three result keys;
	// every nested list is filtered before the payload is returned (plan §8.4).
	if m, ok := payload.(map[string]any); ok {
		a.parentalFilterServerPayloadItems(r, resolved.Client, m)
	}
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	if !a.parentalResponseReady(w, r, payload) {
		return
	}
	a.sanitizeRestrictedResponseMedia(r, payload)
	writeJSON(w, http.StatusOK, payload)
}

func (a *App) fetchItemsAcrossUpstreams(ctx context.Context, reqCtx *RequestContext, pathTemplate string, query url.Values, body any) ([]upstreamItemsResult, bool) {
	return a.fetchItemsAcrossUpstreamsWithGrace(ctx, reqCtx, pathTemplate, query, body, nil)
}

func (a *App) fetchItemsAcrossUpstreamsWithGrace(ctx context.Context, reqCtx *RequestContext, pathTemplate string, query url.Values, body any, graceOverride *time.Duration) ([]upstreamItemsResult, bool) {
	return a.fetchItemsFromClients(ctx, reqCtx, a.allowedClients(reqCtx), pathTemplate, query, body, graceOverride)
}

// fetchItemsFromClients collects one bounded candidate prefix per client. The
// root listings use it with every allowed server and a container listing with
// only the route's instances, so both share one budget, grace and completeness
// contract instead of two paging behaviours.
func (a *App) fetchItemsFromClients(ctx context.Context, reqCtx *RequestContext, clients []*UpstreamClient, pathTemplate string, query url.Values, body any, graceOverride *time.Duration) ([]upstreamItemsResult, bool) {
	if len(clients) == 0 {
		return nil, false
	}

	// One shared request budget for the whole catalog query (plan §6.2): every
	// page request against every server draws from it, so a large multi-server
	// library cannot fan out into unbounded upstream traffic.
	budget := catalogFetchBudget(reqCtx)

	tasks := make([]upstreamTask, len(clients))
	for i, client := range clients {
		c := client
		tasks[i] = upstreamTask{
			index: i,
			fn: func(bgCtx context.Context) upstreamItemsResult {
				items, complete, truncated, err := a.fetchMergedItemsFromUpstream(bgCtx, reqCtx, c, pathTemplate, query, body, budget)
				return catalogFetchResult(c, items, complete, truncated, err)
			},
		}
	}
	return a.runCatalogFetchTasks(ctx, reqCtx, clients, tasks, graceOverride)
}

// catalogFetchBudget returns the shared per-request upstream budget catalog
// queries draw from (plan §6.2). A parental-restricted request already owns a
// session budget, so its metadata confirmation and the scan compete for one
// total instead of granting the catalog a second allowance.
func catalogFetchBudget(reqCtx *RequestContext) *catalogRequestBudget {
	if reqCtx != nil && reqCtx.Parental != nil && reqCtx.Parental.catalog != nil {
		return reqCtx.Parental.catalog
	}
	return newCatalogRequestBudget()
}

// catalogFetchResult maps one upstream collector's outcome onto the shared
// result shape. A translated filter that names no item on this server is a
// complete empty answer, not a failure; a confirmed prefix survives a later
// scan error but keeps the server incomplete.
func catalogFetchResult(client *UpstreamClient, items []map[string]any, complete, truncated bool, err error) upstreamItemsResult {
	if errors.Is(err, errTaxonomyQueryNotTranslatable) || errors.Is(err, errBatchQueryNoItems) {
		// A translated filter with no IDs for this upstream is a complete
		// empty result, not an upstream failure.
		return upstreamItemsResult{ServerID: client.ID, Complete: true}
	}
	if err != nil && len(items) > 0 {
		// Keep a confirmed prefix if a later scan page failed; the report
		// still marks this server incomplete.
		return upstreamItemsResult{ServerID: client.ID, Items: items, Truncated: true}
	}
	if err != nil {
		return upstreamItemsResult{Err: err, Complete: false}
	}
	return upstreamItemsResult{ServerID: client.ID, Items: items, Complete: complete, Truncated: truncated}
}

// runCatalogFetchTasks executes per-server catalog collectors under the shared
// grace period and global timeout and reports whether the merged candidate set
// is incomplete. Every caller differs only in how one server's task is built,
// so the timing and completeness contract lives here once.
func (a *App) runCatalogFetchTasks(ctx context.Context, reqCtx *RequestContext, clients []*UpstreamClient, tasks []upstreamTask, graceOverride *time.Duration) ([]upstreamItemsResult, bool) {
	if len(tasks) == 0 {
		return nil, false
	}
	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}
	grace := time.Duration(cfg.Timeouts.SearchGracePeriod) * time.Millisecond
	if graceOverride != nil {
		grace = *graceOverride
	}
	if reqCtx != nil && reqCtx.Parental != nil && reqCtx.Parental.restricted() {
		grace = 0
	}
	// A pagedScan upstream answers in several sequential pages; an early grace
	// return would hand back only the fast servers' first page and silently drop
	// the paging server's tail (plan §6.2). Wait for every task (bounded by the
	// global timeout) whenever any participating upstream pages.
	for _, client := range clients {
		if client.Config.PagedScan {
			grace = 0
			break
		}
	}
	results, report := a.aggregateUpstreamsWithReport(ctx, aggregationConfig{
		gracePeriod:   grace,
		globalTimeout: globalTimeout,
	}, tasks)
	if requestAbandoned(ctx) {
		return nil, true
	}
	return results, report.Incomplete
}
