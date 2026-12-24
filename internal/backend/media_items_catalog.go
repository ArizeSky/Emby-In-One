package backend

// Ordinary GET /Items request classification (design E.1).
//
// The endpoint used to be a transparent proxy whenever the request carried no
// batch IDs, no SearchTerm and no random sort. A request without an anchor then
// could not select an upstream once two were online, so it failed with the
// "ambiguous target" 400 while the same browse through the user-scoped root
// endpoint or an explicit ParentId=root worked.
//
// An ordinary listing is now classified before it is answered:
//
//  1. an explicit root placeholder was already stripped and goes to the shared
//     root listing;
//  2. a real virtual ParentId browses that one container, with one upstream
//     request per authorized copy and that copy's own original ParentId;
//  3. a ParentId-free request is the merged whole-catalog browse, served through
//     the same listing/budget/frozen-round machinery as the root scope;
//  4. a batch ID query keeps its closed candidate-set branch;
//  5. SearchTerm and Random keep their existing aggregate branches;
//  6. anything anchored to one item/source/session, or naming a ParentId that is
//     not an authorized virtual container, keeps the historical pass-through
//     contract (including its single-online-server / ambiguous-target answers).
//
// Only class 3 shares the frozen browse key with ParentId=root: the two are the
// same whole-catalog listing. The container branch keys its round by the /Items
// route and the virtual container it browses.

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// itemsCatalogAnchorKeys names the request parameters that commit a generic
// GET /Items to one item, source or session. The merged listing describes a
// whole-catalog candidate set and cannot scope these per upstream, so such a
// request keeps the anchored pass-through contract.
//
// 分类过滤（PersonIds/StudioIds/ArtistIds/AlbumArtistIds/MusicGenreIds）不在此
// 列：它们由共享扫描按服务器翻译后进入有界目录扫描。把它们当作资源锚点会让双服
// 请求退回历史 400 歧义，或把部分作品当成完整集合。
var itemsCatalogAnchorKeys = func() map[string]struct{} {
	keys := make(map[string]struct{}, len(simpleIDFields)+2)
	for key := range simpleIDFields {
		keys[strings.ToLower(key)] = struct{}{}
	}
	for _, key := range []string{"playsessionid", "sessionid"} {
		keys[key] = struct{}{}
	}
	return keys
}()

// itemsCatalogParentID reads the ParentId the client sent, if any. Root and
// historical "0" placeholders have already been removed by the caller.
func itemsCatalogParentID(query url.Values) string {
	return firstQueryValue(query, "ParentId", "parentId", "parentid")
}

// itemsCatalogAnchor returns the first request parameter that anchors the
// listing to one upstream identity, or "" when the request is a plain catalog
// browse. ParentId is classified separately (it may name a virtual container),
// batch media ID keys are the closed-set branch, and taxonomy filters are
// translated per server by the scanner itself.
func itemsCatalogAnchor(query url.Values) string {
	for key := range query {
		name := strings.ToLower(strings.TrimSpace(key))
		if name == "parentid" || isBatchIDQueryKey(name) || isTaxonomyFilterQueryKey(name) {
			continue
		}
		if _, anchored := itemsCatalogAnchorKeys[name]; anchored {
			return key
		}
	}
	return ""
}

// serveOrdinaryItemsListing answers an ordinary GET /Items request (no batch
// IDs, no SearchTerm, no random sort). The class is decided once here so every
// branch either writes its response or deliberately falls through to the
// historical proxy; a frozen round is only ever served by the listing that
// published it.
func (a *App) serveOrdinaryItemsListing(w http.ResponseWriter, r *http.Request, listing catalogRootListing) {
	query := listing.Query
	if parentID := itemsCatalogParentID(query); parentID != "" {
		if a.itemsContainerUsable(r, parentID) {
			a.serveItemsContainerListing(w, r, listing)
			return
		}
		// An unknown or unavailable container keeps the previous contract: the
		// pass-through resolves what it can, and without a known target it keeps
		// the single-server or ambiguity answer of the original implementation.
		a.serveItemsProxyFallback(w, r, listing.RoundID)
		return
	}
	if anchored := itemsCatalogAnchor(query); anchored != "" {
		a.serveItemsProxyFallback(w, r, listing.RoundID)
		return
	}
	// The whole-catalog browse is the root listing, including its candidate
	// scan, shared budget and frozen browse round.
	a.serveCatalogRootListing(w, r, listing)
}

// serveItemsProxyFallback keeps the transparent proxy answer for a /Items
// request the merged scanner must not take over. A round id presented to this
// path cannot be served (the proxy publishes no round), so it is refused
// instead of being silently answered by a live upstream page.
func (a *App) serveItemsProxyFallback(w http.ResponseWriter, r *http.Request, roundID string) {
	if roundID != "" {
		writeCatalogBrowseError(w, catalogBrowseRequired)
		return
	}
	a.handleFallbackProxy(w, r)
}

// itemsContainerUsable reports whether parentID names an authorized virtual
// container this request can browse. An unknown or unauthorized ID keeps the
// historical proxy behaviour instead of becoming an empty catalog answer.
func (a *App) itemsContainerUsable(r *http.Request, parentID string) bool {
	if a.IDStore == nil || a.IDStore.ResolveVirtualID(parentID) == nil {
		return false
	}
	resolved, status := a.resolveRouteForRequest(requestContextFrom(r.Context()), parentID)
	return status == 0 && resolved != nil
}

// serveItemsContainerListing answers GET /Items?ParentId={virtual container}.
// The container's display identity and authorized copies define the frozen
// round, exactly like the user-scoped container listing. The local user-state
// predicate is stripped inside the Build on its own clone, so this listing.Query
// is still the client's semantic query and is used as the round identity.
func (a *App) serveItemsContainerListing(w http.ResponseWriter, r *http.Request, listing catalogRootListing) {
	parentID := itemsCatalogParentID(listing.Query)
	reqCtx := requestContextFrom(r.Context())
	a.serveItemsListing(w, r, catalogBrowseListing{
		Path:        "/Items",
		Query:       listing.Query,
		RoundID:     listing.RoundID,
		Start:       listing.Start,
		Limit:       listing.Limit,
		ViewServers: a.browseContainerViewServers(reqCtx, parentID),
		RelatedIDs:  []string{parentID},
		Build:       a.buildItemsContainerBrowse(w, r, parentID, listing.Query),
	})
}

// stripParentIDValues removes every spelling of ParentId so a per-upstream
// query can install the physical container ID it actually owns.
func stripParentIDValues(query url.Values) {
	for key := range query {
		if strings.EqualFold(key, "ParentId") {
			delete(query, key)
		}
	}
}

// buildItemsContainerBrowse resolves one virtual container and collects its
// candidate set from every authorized copy. Each copy is asked with its own
// original ParentId: a virtual container can exist on several upstreams under
// different physical IDs, and the merged branch must not reuse one copy's ID
// for another copy. The frozen round, the shared catalog budget and the final
// page cut stay the existing listing contract.
func (a *App) buildItemsContainerBrowse(w http.ResponseWriter, r *http.Request, parentID string, requested url.Values) catalogBrowseBuild {
	return func() ([]map[string]any, bool, bool) {
		reqCtx := requestContextFrom(r.Context())
		resolved, status := a.resolveRouteForRequest(reqCtx, parentID)
		if status != 0 || resolved == nil {
			// The container disappeared or became unavailable between
			// classification and the first page. This is not a confirmed empty
			// library, so answer the route-access error rather than a 200 empty
			// result clients would cache (review C-04).
			if status == 0 {
				status = http.StatusNotFound
			}
			a.writeRouteAccessError(w, status)
			return nil, false, false
		}
		instances := a.collectAllowedInstances(reqCtx, resolved)
		if len(instances) == 0 {
			a.writeRouteAccessError(w, http.StatusServiceUnavailable)
			return nil, false, false
		}

		// The client query is prepared once; ParentId is installed per copy below.
		base := cloneValues(requested)
		stripParentIDValues(base)
		filter, localFilter := a.prepareLocalUserFilter(w, r, base)

		var results []upstreamItemsResult
		var incomplete bool
		if localFilter && filter.positive() {
			// A positive local record set already names every candidate; keep the
			// virtual ParentId so the ID-driven collector translates it per server.
			results, incomplete = a.fetchLocalFilterCandidates(r, cloneValues(requested), "/Users/%s/Items", "", filter)
		} else {
			// A plain browse and the pure-negative IsUnplayed filter both need the
			// directory candidate set, so both scan each copy with its own ParentId.
			if localFilter {
				ensureSortFields(base)
			} else {
				ensureCatalogSortFields(base)
				a.requestMergedCandidateSet(base)
			}
			clients := make([]*UpstreamClient, 0, len(instances))
			budget := catalogFetchBudget(reqCtx)
			tasks := make([]upstreamTask, 0, len(instances))
			for i := range instances {
				instance := instances[i]
				clients = append(clients, instance.Client)
				tasks = append(tasks, upstreamTask{
					index:  i,
					client: instance.Client,
					kind:   "/Users/%s/Items",
					fn: func(bgCtx context.Context) upstreamItemsResult {
						query := cloneValues(base)
						setQueryValue(query, "ParentId", instance.OriginalID)
						items, complete, truncated, err := a.fetchMergedItemsFromUpstream(bgCtx, reqCtx, instance.Client, "/Users/%s/Items", query, nil, budget)
						return catalogFetchResult(instance.Client, items, complete, truncated, err)
					},
				})
			}
			results, incomplete = a.runCatalogFetchTasks(r.Context(), reqCtx, clients, tasks, nil)
		}
		if requestAbandoned(r.Context()) {
			return nil, false, false
		}
		if isEpisodeListing(requested) && (!localFilter || !filter.positive()) && incomplete && !slices.ContainsFunc(results, func(result upstreamItemsResult) bool {
			return result.Complete || len(result.Items) > 0
		}) {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to load episode candidates"})
			return nil, false, false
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
			localItemSort(kept, requested, recency)
			return kept, incompleteOut, true
		}
		// The client's order belongs to the frozen members, never to one upstream
		// page: the scan window is not the page window.
		if err := sortCatalogItems(items, requested); err != nil {
			writeCatalogSortError(w, err)
			return nil, false, false
		}
		return items, incompleteOut, true
	}
}

// fetchRootListingCandidates collects the whole-catalog candidate prefix for a
// root-scope listing. On a server where the user hides libraries, only the
// visible libraries are scanned recursively (shared with the counts endpoint);
// otherwise the server keeps its existing single recursive query. The
// historical non-recursive root browse (the library cards themselves) keeps the
// plain per-server query and filters hidden cards afterwards.
func (a *App) fetchRootListingCandidates(ctx context.Context, reqCtx *RequestContext, query url.Values) ([]upstreamItemsResult, bool) {
	clients := a.allowedClients(reqCtx)
	if len(clients) == 0 {
		return nil, false
	}
	hidden := a.hiddenLibrariesFor(reqCtx)
	if len(hidden) == 0 || !catalogQueryRecursive(query) {
		return a.fetchItemsFromClients(ctx, reqCtx, clients, "/Users/%s/Items", query, nil, nil)
	}
	budget := catalogFetchBudget(reqCtx)
	tasks := make([]upstreamTask, 0, len(clients))
	for i, client := range clients {
		c := client
		serverHidden := hidden[c.ID]
		tasks = append(tasks, upstreamTask{
			index:  i,
			client: c,
			kind:   "/Users/%s/Items",
			fn: func(bgCtx context.Context) upstreamItemsResult {
				return a.fetchCatalogScopedCandidatesFromClient(bgCtx, reqCtx, c, query, serverHidden, budget)
			},
		})
	}
	return a.runCatalogFetchTasks(ctx, reqCtx, clients, tasks, nil)
}

// catalogQueryRecursive reports whether the client asked for a recursive
// listing. Only the recursive form includes library content, which is the form
// a hidden library has to be excluded from by enumerating the visible ones.
func catalogQueryRecursive(query url.Values) bool {
	return strings.EqualFold(strings.TrimSpace(queryValue(query, "Recursive")), "true")
}
