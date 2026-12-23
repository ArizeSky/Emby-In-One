package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The local aggregated root and the aggregate item counts are the two catalog
// compatibility endpoints that answer for more than one upstream at once. They
// live together because they share one contract: both describe the whole
// aggregated catalog of one user, so both must reuse the directory scanner's
// budget, visibility, parental and deduplication rules instead of inventing a
// second scanner.
const (
	// catalogRootItemID is the fixed local ID of the aggregated root. Every
	// library the request may read is a child of this node, so the ID is stable
	// and whichever endpoint asks for the root gets the same answer.
	catalogRootItemID = "root"
	// catalogRootItemType is the Emby item type of a directory node.
	catalogRootItemType = "Folder"
	// catalogRootFallbackName is the name used when the configured server name
	// is empty. It never overrides the configured name.
	catalogRootFallbackName = "Emby-In-One"
	// catalogRootPlaceholderZero is Emby's historical "the root" ParentId.
	catalogRootPlaceholderZero = "0"
)

// catalogRootItem returns the minimal Emby BaseItemDto for the local aggregated
// root. It is built locally and never passed through the response rewriter: the
// root is not a virtual upstream item, so it has no physical copy to map and
// its ID must stay stable across requests.
func (a *App) catalogRootItem() map[string]any {
	cfg := a.ConfigStore.Snapshot()
	name := strings.TrimSpace(cfg.Server.Name)
	if name == "" {
		name = catalogRootFallbackName
	}
	return map[string]any{
		"Id":            catalogRootItemID,
		"Name":          name,
		"SortName":      name,
		"ServerId":      cfg.Server.ID,
		"Type":          catalogRootItemType,
		"IsFolder":      true,
		"IsPlaceHolder": false,
		"UserData":      map[string]any{},
	}
}

// handleCatalogRoot answers every spelling of the aggregated root item.
func (a *App) handleCatalogRoot(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.catalogRootItem())
}

// isLocalRootParentID reports whether parent names the local aggregated root
// instead of an upstream container. "0" is Emby's historical root placeholder.
func isLocalRootParentID(parent string) bool {
	trimmed := strings.TrimSpace(parent)
	if trimmed == "" {
		return false
	}
	return trimmed == catalogRootPlaceholderZero || strings.EqualFold(trimmed, catalogRootItemID)
}

// stripLocalRootParentID removes the local root placeholder from a client query
// so it can never reach an upstream and so both endpoints produce the same
// snapshot/round key for the same root listing. It reports whether a placeholder
// was present.
func stripLocalRootParentID(query url.Values) bool {
	removed := false
	for key, values := range query {
		if !strings.EqualFold(key, "ParentId") {
			continue
		}
		kept := make([]string, 0, len(values))
		for _, value := range values {
			if isLocalRootParentID(value) {
				removed = true
				continue
			}
			kept = append(kept, value)
		}
		if len(kept) == 0 {
			delete(query, key)
			continue
		}
		query[key] = kept
	}
	return removed
}

// catalogRootListing is one root directory request. Every entry point
// (/Items?ParentId=root and /Users/{user}/Items) is served through it, so both
// share the same listing rules, frozen browse round and candidate scan. Query is
// the client's request with the proxy-owned placeholders removed; the serving
// function captures its own round-identity copy before rewriting it for the scan.
type catalogRootListing struct {
	Query   url.Values
	RoundID string
	Start   int
	Limit   int
}

// serveCatalogRootListing answers a root directory listing. The local root
// placeholder has already been removed from the query; the listing itself is the
// ordinary merged root listing (libraries at the first level, recursive content
// when the client asks for it).
func (a *App) serveCatalogRootListing(w http.ResponseWriter, r *http.Request, listing catalogRootListing) {
	query := listing.Query
	// The round identity is the client's original semantic query. A locally
	// answered user-state predicate is part of it, but prepareLocalUserFilter
	// strips that predicate from the query handed to the upstreams: without this
	// separate capture IsPlayed and IsUnplayed would produce the same scan query
	// and therefore wrongly share one frozen round (and one implicit paging key).
	identity := cloneValues(query)
	reqCtx := requestContextFrom(r.Context())
	if catalogHasRandomSort(query) {
		if err := validateCatalogSort(query); err != nil {
			writeCatalogSortError(w, err)
			return
		}
	}
	filter, localFilter := a.prepareLocalUserFilter(w, r, query)
	if !localFilter {
		if err := validateCatalogSort(query); err != nil {
			writeCatalogSortError(w, err)
			return
		}
		ensureCatalogSortFields(query)
		a.requestMergedCandidateSet(query)
	}
	// Root-level listings include the library views themselves; some clients
	// browse the root through this endpoint instead of /Users/{id}/Views, so
	// hidden libraries must be dropped here too. Content items are never touched
	// by dropHiddenLibraryViews: the counts endpoint below is the one that has to
	// prove media rows of a hidden library are excluded.
	build := func() ([]map[string]any, bool, bool) {
		if localFilter && filter.contradictory() {
			// IsPlayed and IsUnplayed can never both hold: answer the proven empty
			// set without spending a single upstream request.
			return []map[string]any{}, false, true
		}
		var results []upstreamItemsResult
		var incomplete bool
		if localFilter && filter.positive() {
			results, incomplete = a.fetchLocalFilterCandidates(r, query, "/Users/%s/Items", "", filter)
		} else {
			// A plain browse and the pure-negative IsUnplayed filter both need the
			// visible directory candidate set; fetchRootListingCandidates scans a
			// server with hidden libraries through its visible libraries only.
			results, incomplete = a.fetchRootListingCandidates(r.Context(), reqCtx, query)
		}
		if requestAbandoned(r.Context()) {
			return nil, false, false
		}
		// The collectors can only ask the online clients, but an authorized
		// server that is currently unavailable still owns media in this root
		// scope. Its absence makes the candidate set a lower bound, so a new
		// round must carry the existing incomplete contract instead of
		// publishing the online subset (or an empty set) as a complete answer.
		// A frozen round is unaffected: continuation pages are served from the
		// stored members with the stored incompleteness flag.
		//
		// 带分类过滤的普通 Items 查询只可能由拥有该分类实体的服务器贡献行：这里
		// 用映射精确统计「掉线的实体拥有者」，不把无关服务器的离线算成缺行。
		missingOwner := a.catalogUnavailableScopeServers(reqCtx)
		if filterOwners := a.taxonomyFilterMissingOwners(reqCtx, query); filterOwners >= 0 {
			missingOwner = filterOwners
		}
		if missingOwner > 0 {
			incomplete = true
		}
		if hidden := a.hiddenLibrariesFor(reqCtx); len(hidden) > 0 {
			dropHiddenLibraryViews(results, hidden)
		}
		merged, items, incompleteOut, ok := a.finalizeCatalogRootCandidates(r, results, incomplete, false)
		if !ok || !a.parentalResponseReady(w, r, merged) {
			return nil, false, false
		}
		incompleteOut = incompleteOut || incompleteResultsMarked(w) || payloadMarksIncomplete(merged)
		if localFilter {
			kept, recency, err := a.filterCatalogItemsByLocalState(r, items, filter)
			if err != nil {
				a.writeLocalWatchReadError(w, err)
				return nil, false, false
			}
			localItemSort(kept, query, recency)
			return kept, incompleteOut, true
		}
		// 本地列表/合集没有上游物理容器，只能在这里并入候选集：卡片随本轮快照一起冻结，
		// 续页和总数沿用既有目录合同，不会因为之后新建容器而增长。
		if containers, containersIncomplete := a.localContainerDiscoveryItems(r, query); len(containers) > 0 {
			items = append(items, containers...)
			incompleteOut = incompleteOut || containersIncomplete
		}
		if incompleteOut {
			a.warnTruncatedMerge(len(items))
		}
		if err := sortCatalogItems(items, query); err != nil {
			writeCatalogSortError(w, err)
			return nil, false, false
		}
		return items, incompleteOut, true
	}
	a.serveItemsListing(w, r, catalogBrowseListing{
		Path:     "/Users/{user}/Items",
		Query:    query,
		Identity: identity,
		RoundID:  listing.RoundID,
		Start:    listing.Start,
		Limit:    listing.Limit,
		Build:    build,
	})
}

// catalogUnavailableScopeServers counts the aggregation-enabled upstreams this
// request is authorized to read but that are currently unavailable. The round
// identity and policy digest deliberately ignore the temporary online flag, but a
// brand-new round can only collect from the online clients: the missing servers
// still own media in this scope, so the candidate set is a lower bound. Frozen
// rounds must not use this count — a round built while every server was readable
// keeps serving its stored result through an outage.
func (a *App) catalogUnavailableScopeServers(reqCtx *RequestContext) int {
	online := make(map[string]struct{})
	for _, client := range a.allowedClients(reqCtx) {
		online[client.ID] = struct{}{}
	}
	missing := 0
	for _, serverID := range a.browsePolicyServers(reqCtx) {
		if _, ok := online[serverID]; !ok {
			missing++
		}
	}
	return missing
}

// finalizeCatalogRootCandidates runs the shared tail of every root-scope
// collection: parental visibility, series identity completion, merge/
// deduplication and the virtual-ID rewrite. It never writes a response; callers
// map the returned incompleteness (a listing promotes unconfirmed items
// through parentalResponseReady, counts turns them into an incomplete error).
func (a *App) finalizeCatalogRootCandidates(r *http.Request, results []upstreamItemsResult, incomplete bool, dropNavigation bool) (map[string]any, []map[string]any, bool, bool) {
	if requestAbandoned(r.Context()) {
		return nil, nil, true, false
	}
	reqCtx := requestContextFrom(r.Context())
	results = a.parentalVisibleResults(r, results)
	// The series identity resolution has to finish before any episode signature
	// is computed; without it a direct episode listing sees copies as separate.
	seriesResolution := a.ensureEpisodeSeriesIdentities(r.Context(), reqCtx, results, requestCatalogBudget(reqCtx))
	if !seriesResolution.ParentFactsComplete {
		incomplete = true
	}
	merged := a.mergedItemsPayloadWithOptions(results, a.clientFacingUserIDFor(r), mergeOptions{deferPersist: true})
	items := asItems(merged)
	if dropNavigation {
		items = dropCatalogRootNavigationItems(items)
	}
	return merged, items, incomplete, true
}

// dropCatalogRootNavigationItems removes the library root nodes from a count
// candidate set. A count counts content, not the directory the content lives in;
// removing them also keeps the number identical whether the set was collected by
// one recursive root query or by one query per visible library.
func dropCatalogRootNavigationItems(items []map[string]any) []map[string]any {
	kept := items[:0]
	for _, item := range items {
		if isLibraryViewType(itemText(item, "Type")) {
			continue
		}
		kept = append(kept, item)
	}
	return kept
}

func payloadMarksIncomplete(payload map[string]any) bool {
	marked, _ := payload["EioIncompleteResults"].(bool)
	return marked
}

// ---------------------------------------------------------------------------
// GET /Items/Counts
// ---------------------------------------------------------------------------

// catalogCountFields maps the Emby item types the aggregated scanner can count
// to their ItemCounts field. Types the aggregation cannot scope (Artist/
// Program) are deliberately absent: a zero would claim an exact count of a
// category this endpoint never queried.
var catalogCountFields = map[string]string{
	"Movie":      "MovieCount",
	"Series":     "SeriesCount",
	"Episode":    "EpisodeCount",
	"BoxSet":     "BoxSetCount",
	"MusicVideo": "MusicVideoCount",
	"Trailer":    "TrailerCount",
	"Audio":      "SongCount",
	"Song":       "SongCount",
	"MusicAlbum": "AlbumCount",
	"Book":       "BookCount",
}

// handleCatalogItemsCounts serves GET /Items/Counts.
//
// The counts are computed from the complete deduplicated root candidate set, not
// from a page: the whole user-visible scope is scanned once under the shared
// catalog budget, parental visibility and deduplication are applied, and only a
// proven-complete set is turned into numbers. Anything that could make the set a
// lower bound (an in-scope upstream offline, an unreadable hidden-library scope,
// a truncated scan, an exhausted budget, an unconfirmable rating or local state)
// answers 503 with the incomplete marker instead of publishing an inexact total.
func (a *App) handleCatalogItemsCounts(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "Authentication required"})
		return
	}
	raw := r.URL.Query()
	if rawUser := queryValue(raw, "UserId"); rawUser != "" && rawUser != a.clientFacingUserIDFor(r) && rawUser != reqCtx.LegacyProxyUserID {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	favorite, favoriteSet, err := catalogCountsFavoriteFilter(raw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid IsFavorite value"})
		return
	}
	query := url.Values{}
	setQueryValue(query, "Recursive", "true")
	localFavoriteFilter := false
	if favoriteSet {
		switch {
		case isRegularProxyUser(r):
			// A regular user's favorites are the local records; the shared account's
			// filter would answer with someone else's state, so it is never used.
			if a.WatchStore == nil {
				writeCatalogCountsIncomplete(w, "local-state-unreadable")
				return
			}
			localFavoriteFilter = true
		case favorite:
			// The administrator reads the shared upstream account directly, so the
			// upstream filter keeps its existing meaning for that identity.
			setQueryValue(query, "Filters", "IsFavorite")
		default:
			// "IsFavorite=false" on the shared account would need its complement,
			// which the upstream filter language cannot express. Neither a zero nor
			// a pass-through answer is honest here.
			writeJSON(w, http.StatusNotImplemented, map[string]any{
				"kind":      "catalog-counts-favorite-complement",
				"message":   "IsFavorite=false is only computable for a regular user's local favorites",
				"retryable": false,
			})
			return
		}
	}

	defer a.retryForbiddenOnActivity(reqCtx)
	clients, missing := a.catalogCountScopeClients(reqCtx)
	if missing > 0 {
		writeCatalogCountsIncomplete(w, "upstream-offline")
		return
	}
	if len(clients) == 0 {
		// No upstream is in scope at all: every count is a proven zero.
		writeJSON(w, http.StatusOK, catalogItemCounts(nil))
		return
	}
	results, incomplete := a.fetchCatalogCountCandidates(r.Context(), reqCtx, clients, query)
	if requestAbandoned(r.Context()) {
		return
	}
	if incomplete {
		writeCatalogCountsIncomplete(w, "candidate-set-partial")
		return
	}
	merged, items, incomplete, ok := a.finalizeCatalogRootCandidates(r, results, incomplete, true)
	if !ok {
		return
	}
	if payloadMarksIncomplete(merged) {
		incomplete = true
	}
	if _, unconfirmed := a.parentalReadCounts(r); unconfirmed > 0 {
		incomplete = true
	}
	if incomplete {
		writeCatalogCountsIncomplete(w, "visibility-unconfirmed")
		return
	}
	if localFavoriteFilter {
		items, err = a.filterCatalogCountFavorites(r, items, favorite)
		if err != nil {
			writeCatalogCountsIncomplete(w, "local-state-unreadable")
			return
		}
	}
	writeJSON(w, http.StatusOK, catalogItemCounts(items))
}

// catalogCountScopeClients returns the online upstreams in the request's
// aggregation scope, plus how many in-scope servers are unavailable. The online
// list alone is not enough: a configured, granted server that is currently
// offline still owns media, so its absence makes any total a lower bound.
func (a *App) catalogCountScopeClients(reqCtx *RequestContext) ([]*UpstreamClient, int) {
	cfg := a.ConfigStore.Snapshot()
	clients := make([]*UpstreamClient, 0, len(cfg.Upstream))
	missing := 0
	for _, upstream := range cfg.Upstream {
		if !a.canUseAggregatedServer(reqCtx, upstream.ID) {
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

// fetchCatalogCountCandidates collects the complete raw candidate set of every
// server in scope. It deliberately has no search grace period: a count needs
// every server, so a slow server is either waited for or reported as incomplete.
func (a *App) fetchCatalogCountCandidates(ctx context.Context, reqCtx *RequestContext, clients []*UpstreamClient, query url.Values) ([]upstreamItemsResult, bool) {
	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}
	budget := requestCatalogBudget(reqCtx)
	hidden := a.hiddenLibrariesFor(reqCtx)
	tasks := make([]upstreamTask, len(clients))
	for i, client := range clients {
		c := client
		serverHidden := hidden[c.ID]
		tasks[i] = upstreamTask{
			index: i,
			fn: func(bgCtx context.Context) upstreamItemsResult {
				return a.fetchCatalogScopedCandidatesFromClient(bgCtx, reqCtx, c, query, serverHidden, budget)
			},
		}
	}
	results, report := a.aggregateUpstreamsWithReport(ctx, aggregationConfig{globalTimeout: globalTimeout}, tasks)
	if requestAbandoned(ctx) {
		return nil, true
	}
	return results, report.Incomplete
}

// fetchCatalogScopedCandidatesFromClient collects one server's complete
// user-visible raw candidate set for a whole-catalog query. It is shared by the
// exact counts endpoint and the merged root listing, so both prove the same
// thing: when the user hides libraries on that server, only the visible
// libraries are queried recursively, and media rows of a hidden library can
// never enter the candidate set.
func (a *App) fetchCatalogScopedCandidatesFromClient(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values, hidden map[string]struct{}, budget *catalogRequestBudget) upstreamItemsResult {
	if client == nil {
		return upstreamItemsResult{Err: errors.New("catalog: upstream client is unavailable")}
	}
	if len(hidden) == 0 {
		items, complete, truncated, err := a.fetchMergedItemsFromUpstream(ctx, reqCtx, client, "/Users/%s/Items", query, nil, budget)
		return catalogFetchResult(client, items, complete, truncated, err)
	}
	visible, err := a.catalogVisibleLibraries(ctx, reqCtx, client, hidden)
	if err != nil {
		return upstreamItemsResult{ServerID: client.ID, Err: err}
	}
	items := make([]map[string]any, 0)
	for _, libraryID := range visible {
		libraryQuery := cloneValues(query)
		setQueryValue(libraryQuery, "ParentId", libraryID)
		libraryItems, complete, truncated, fetchErr := a.fetchMergedItemsFromUpstream(ctx, reqCtx, client, "/Users/%s/Items", libraryQuery, nil, budget)
		items = append(items, libraryItems...)
		if errors.Is(fetchErr, errTaxonomyQueryNotTranslatable) || errors.Is(fetchErr, errBatchQueryNoItems) {
			// The translated filter names nothing this library can contain (or
			// nothing on this server at all). That is a complete empty answer for
			// this library; the filter must never be dropped to scan the library
			// unscoped.
			continue
		}
		if fetchErr != nil || !complete || truncated {
			return upstreamItemsResult{ServerID: client.ID, Items: items, Truncated: true}
		}
	}
	return upstreamItemsResult{ServerID: client.ID, Items: items, Complete: true}
}

// catalogVisibleLibraries reads the server's library list and returns the ones
// this user has not hidden, sorted so the scan order is deterministic. The list
// read reuses the app's short-lived library cache; it is only needed when
// something is hidden, and it is the only way to prove which media rows belong
// to a hidden library.
func (a *App) catalogVisibleLibraries(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, hidden map[string]struct{}) ([]string, error) {
	libraries, err := a.fetchUpstreamLibraries(ctx, reqCtx, client, false)
	if err != nil {
		return nil, err
	}
	visible := make([]string, 0, len(libraries))
	for _, library := range libraries {
		id, _ := library["id"].(string)
		if id == "" {
			continue
		}
		if _, isHidden := hidden[id]; isHidden {
			continue
		}
		visible = append(visible, id)
	}
	sort.Strings(visible)
	return visible, nil
}

// catalogCountsFavoriteFilter parses the optional IsFavorite parameter. A
// missing or empty value means "no favorite filter", exactly like the directory
// query treats an absent filter.
func catalogCountsFavoriteFilter(values url.Values) (value bool, present bool, err error) {
	key := queryKey(values, "IsFavorite")
	if key == "" {
		return false, false, nil
	}
	raw := strings.TrimSpace(values.Get(key))
	if raw == "" {
		return false, false, nil
	}
	parsed, parseErr := strconv.ParseBool(raw)
	if parseErr != nil {
		return false, true, parseErr
	}
	return parsed, true, nil
}

// filterCatalogCountFavorites keeps (or removes) the candidates the local user
// favorited. The complement is computed from the complete candidate set, which
// is why the caller may only reach this point with a proven-complete set.
func (a *App) filterCatalogCountFavorites(r *http.Request, items []map[string]any, wantFavorite bool) ([]map[string]any, error) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return nil, errors.New("counts: missing request identity")
	}
	matched, err := a.localFilterStateRows(reqCtx.ProxyUser.UserID, userStateFilter{favorite: true})
	if err != nil {
		return nil, err
	}
	kept := make([]map[string]any, 0, len(items))
	for _, item := range items {
		_, isFavorite := matched[itemID(item)]
		if isFavorite == wantFavorite {
			kept = append(kept, item)
		}
	}
	return kept, nil
}

// parentalReadCounts returns how many items the request's parental read session
// allowed and how many it could not confirm. Unconfirmed items were dropped from
// every list the request built, so an unconfirmed total cannot be exact.
func (a *App) parentalReadCounts(r *http.Request) (allowed, unconfirmed int) {
	s := a.parentalSessionFor(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowed, s.unconfirmed
}

// catalogItemCounts turns a proven-complete deduplicated candidate set into the
// Emby ItemCounts shape. Every mapped field is emitted, including a proven zero;
// unmapped categories are omitted rather than reported as zero.
func catalogItemCounts(items []map[string]any) map[string]any {
	counts := map[string]any{
		"ItemCount":       len(items),
		"MovieCount":      0,
		"SeriesCount":     0,
		"EpisodeCount":    0,
		"BoxSetCount":     0,
		"MusicVideoCount": 0,
		"TrailerCount":    0,
		"SongCount":       0,
		"AlbumCount":      0,
		"BookCount":       0,
	}
	for _, item := range items {
		field, ok := catalogCountFields[itemText(item, "Type")]
		if !ok {
			continue
		}
		count, _ := counts[field].(int)
		counts[field] = count + 1
	}
	return counts
}

// writeCatalogCountsIncomplete reports a count set that could not be proven
// complete. The reason names the internal stage, never an upstream error body or
// credentials; the response is retryable because a later equivalent request may
// finish the scan.
func writeCatalogCountsIncomplete(w http.ResponseWriter, reason string) {
	w.Header().Set("X-EIO-Results-Incomplete", "true")
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"kind":                 "catalog-counts-incomplete",
		"message":              "统计结果无法完整确认，请稍后重试",
		"reason":               reason,
		"retryable":            true,
		"EioIncompleteResults": true,
	})
}
