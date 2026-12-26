package backend

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (a *App) handleLibraryTaxonomy(w http.ResponseWriter, r *http.Request, endpoint string) {
	// These lists used to reach the fallback proxy, where a restricted user got
	// an explicit refusal. They keep it instead of filtering silently.
	if taxonomyListRestrictedDenied(endpoint) && a.parentalSessionFor(r).restricted() {
		writeParentalRouteNotSupported(w)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if hasBatchIDQuery(r.URL.Query()) && validateBatchIDQuery(r.URL.Query()) != nil {
		invalidBatchIDResponse(w)
		return
	}
	defer a.retryForbiddenOnActivity(reqCtx)
	clients := a.allowedClients(reqCtx)
	query := r.URL.Query()
	start, limit := catalogBrowseWindow(query)
	capRows := a.limits().scan
	window := capRows
	if limit > 0 && start < capRows && limit < capRows-start {
		window = start + limit
	}
	restricted := a.parentalSessionFor(r).restricted()
	kind := taxonomyListKind(endpoint)
	// Years are ordered locally by numeric year, so a single server needs the
	// whole set too, not just the client window.
	needAll := kind.entityType == "Year" && strings.TrimSpace(queryValue(query, "SortBy")) == ""
	// A regular user's user-state sort is hidden from the upstream and answered
	// from local records, so its window is not the requested one either.
	userStateOrder := isRegularProxyUser(r) && catalogHasUserStateSort(query)
	needAll = needAll || userStateOrder
	fan := newLibraryFanOut(r)
	filterPartial := a.filterResultPartial(reqCtx, query, requestFilterKey)
	fanOutR, cancel := a.fanOutRequest(r)
	defer cancel()

	fetch := func(c *UpstreamClient, q url.Values, size int) taxonomyPrefix {
		q.Set("Limit", strconv.Itoa(size))
		setQueryValue(q, "EnableTotalRecordCount", "true")
		payload, err := c.getListJSON(fanOutR.Context(), reqCtx, a.Identity, "/"+endpoint, q)
		check := &libraryFanOut{windowed: true}
		items := check.items(payload, err, false)
		total, known := totalRecordCount(payload)
		block, _ := payload.(map[string]any)
		offset, _ := numericInt(block["StartIndex"])
		valid := !check.incomplete.Load() && known && offset == 0 && len(items) == min(total, size)
		if !valid || len(items) >= capRows {
			fan.incomplete.Store(true)
		}
		return taxonomyPrefix{q, items[:min(len(items), size)], total, valid}
	}
	prefixes := fanOutClients(fanOutR.Context(), a, clients, func(c *UpstreamClient) taxonomyPrefix {
		query := cloneValues(query)
		deleteQueryValues(query, "StartIndex", "Limit")
		query.Set("StartIndex", "0")
		addCatalogSortFields(query, url.Values{"SortBy": {"SortName"}})
		if isRegularProxyUser(r) {
			prepareUpstreamCatalogUserStateSort(query)
		}
		query.Set("UserId", c.clientUserID())
		// Taxonomies scoped to a library arrive with a *virtual* ParentId. Translate it
		// per upstream and skip servers that do not own that library, otherwise the
		// upstream cannot resolve the id and the genre/studio tab renders empty.
		if pid := firstQueryValue(query, "ParentId", "parentId", "parentid"); pid != "" {
			resolvedParent, status := a.resolveRouteForRequest(reqCtx, pid)
			if status != 0 {
				fan.incomplete.Store(true)
				return taxonomyPrefix{}
			}
			if resolvedParent.ServerID != c.ID {
				return taxonomyPrefix{}
			}
			query.Set("ParentId", resolvedParent.OriginalID)
			query.Del("parentId")
			query.Del("parentid")
		}
		if hasBatchIDQuery(query) {
			translated := translateBatchIDQueryForServer(query, c.ID, a.IDStore)
			if translated.Err != nil {
				fan.incomplete.Store(true)
				return taxonomyPrefix{}
			}
			if translated.Empty {
				return taxonomyPrefix{}
			}
			query = translated.Query
		}
		if !translateRequestFilters(query, c.ID, a.IDStore) {
			return taxonomyPrefix{}
		}
		return fetch(c, query, window)
	})
	groups, singleTotal, lowerBound := a.completeTaxonomyPrefixes(fanOutR.Context(), clients, prefixes, restricted, fan, fetch, needAll)
	if requestAbandoned(r.Context()) {
		return
	}
	// Mark this after the refill, which stops early on an incomplete result.
	if filterPartial {
		fan.incomplete.Store(true)
	}
	batch := a.IDStore.beginWriteBatch()
	participants := 0
	for _, prefix := range prefixes {
		if prefix.query != nil {
			participants++
		}
	}
	ordered := a.taxonomyListGroups(r, kind, clients, groups, batch, query, fan, participants > 1 || userStateOrder)
	visible := ordered
	if restricted {
		visible = a.proveTaxonomyList(fanOutR, kind, ordered, window, fan)
	}
	if singleTotal >= 0 && len(ordered) != window {
		fan.incomplete.Store(true)
	}
	if !fan.finish(w, r, fanOutR) {
		return
	}
	from := min(start, len(visible))
	end := len(visible)
	if limit > 0 {
		end = from + min(limit, end-from)
	} else if queryValue(query, "Limit") == "0" {
		end = from
	}
	page := a.taxonomyListPage(r, visible[from:end], batch)
	if !a.pagePersistenceOK(w, batch.commit()) || !a.strictSanitizedUserDataItems(w, r, page) {
		return
	}
	out := map[string]any{"Items": toAnySlice(page), "StartIndex": start}
	partial := incompleteResultsMarked(w)
	if !partial {
		out["TotalRecordCount"] = max(singleTotal, len(visible))
	} else if !restricted {
		out["TotalRecordCount"] = max(lowerBound, len(visible))
	}
	a.writeItemsResponse(w, out, partial)
}

type taxonomyPrefix struct {
	query url.Values
	items []map[string]any
	total int
	valid bool
}

// A single participating server can count its own unseen rows. With multiple
// servers, exact counts require deduplicating the unseen suffixes as well.
func (a *App) completeTaxonomyPrefixes(ctx context.Context, clients []*UpstreamClient, prefixes []taxonomyPrefix, restricted bool, fan *libraryFanOut, fetch func(*UpstreamClient, url.Values, int) taxonomyPrefix, needAll bool) ([][]map[string]any, int, int) {
	const maxRefill = 1000
	groups := make([][]map[string]any, len(prefixes))
	participants, largest := 0, 0
	var missing []*UpstreamClient
	index := make(map[*UpstreamClient]int)
	for i, prefix := range prefixes {
		if prefix.query == nil {
			continue
		}
		participants++
		groups[i] = prefix.items
		largest = max(largest, prefix.total)
		if prefix.total > len(prefix.items) {
			missing = append(missing, clients[i])
			index[clients[i]] = i
		}
	}
	if len(missing) == 0 || fan.incomplete.Load() {
		return groups, -1, largest
	}
	if restricted || ctx.Err() != nil {
		fan.incomplete.Store(true)
		return groups, -1, largest
	}
	if participants == 1 && !needAll {
		return groups, largest, largest
	}
	if largest > min(maxRefill, a.limits().scan) {
		fan.incomplete.Store(true)
		return groups, -1, largest
	}
	full := fanOutClients(ctx, a, missing, func(c *UpstreamClient) taxonomyPrefix {
		prefix := prefixes[index[c]]
		return fetch(c, prefix.query, prefix.total)
	})
	for j, page := range full {
		i := index[missing[j]]
		if !page.valid || page.total != prefixes[i].total {
			fan.incomplete.Store(true)
			continue
		}
		groups[i] = page.items
	}
	return groups, -1, largest
}

func taxonomyListKind(endpoint string) taxonomyDetailKind {
	if kind, ok := taxonomyListOnlyKinds[endpoint]; ok {
		return kind
	}
	for _, route := range taxonomyDetailRoutes {
		if route.pattern == endpoint+"/{name}" {
			return route.kind
		}
	}
	return taxonomyDetailKind{}
}

// List-only kinds have no name-addressed detail route. They only carry the
// grouping contract used by the list handler.
var taxonomyListOnlyKinds = map[string]taxonomyDetailKind{
	"Years":           {route: "Years", entityType: "Year", upstreamTypes: []string{"Year"}, upstreamNamePath: "/Years/"},
	"Tags":            {route: "Tags", entityType: "Tag", upstreamTypes: []string{"Tag"}, upstreamNamePath: "/Tags/"},
	"OfficialRatings": {route: "OfficialRatings", entityType: "OfficialRating", upstreamTypes: []string{"OfficialRating"}, upstreamNamePath: "/OfficialRatings/"},
}

// taxonomyListRestrictedDenied reports list routes that refuse a restricted
// user outright, preserving the refusal the fallback proxy gave them before
// they had dedicated handlers.
func taxonomyListRestrictedDenied(endpoint string) bool {
	switch endpoint {
	case "Years", "Tags", "OfficialRatings":
		return true
	}
	return false
}

// taxonomyKindMergesByName reports entity kinds whose identity across servers
// is the display name itself.
func taxonomyKindMergesByName(kind taxonomyDetailKind) bool {
	switch kind.entityType {
	case "Genre", "MusicGenre", "Studio", "Year", "Tag", "OfficialRating":
		return true
	}
	return false
}

// taxonomyYearSortValue extracts the numeric year of one /Years row.
func taxonomyYearSortValue(dto map[string]any) (int, bool) {
	for _, key := range []string{"ProductionYear", "Year"} {
		if value, ok := numericInt(dto[key]); ok && value != 0 {
			return value, true
		}
	}
	value, err := strconv.Atoi(strings.TrimSpace(itemText(dto, "Name")))
	if err != nil {
		return 0, false
	}
	return value, true
}

// Lists can contain thousands of candidates. Index identity evidence so
// grouping does not need pairwise comparisons. Same-name people and artists
// remain distinct unless their providers or existing aliases prove a match.
func (a *App) taxonomyListGroups(r *http.Request, kind taxonomyDetailKind, clients []*UpstreamClient, rows [][]map[string]any, batch *idWriteBatch, query url.Values, fan *libraryFanOut, mergeOrder bool) [][]*taxonomyDetailCandidate {
	var candidates []*taxonomyDetailCandidate
	for i, items := range rows {
		for _, dto := range items {
			id := itemID(dto)
			// Emby's official ratings carry only a name, which is their identity.
			if id == "" && (!taxonomyKindMergesByName(kind) || strings.TrimSpace(itemText(dto, "Name")) == "") {
				fan.incomplete.Store(true)
				continue
			}
			candidates = append(candidates, &taxonomyDetailCandidate{ServerID: clients[i].ID, OriginalID: id, Name: itemText(dto, "Name"), DTO: dto})
		}
	}
	groups := partitionTaxonomyCandidates(candidates, func(union func(int, int)) {
		owners := map[string]int{}
		for i, c := range candidates {
			keys := taxonomyDetailProviderKeys(kind, c.DTO)
			if c.OriginalID != "" {
				id := batch.GetOrCreateVirtualID(c.OriginalID, c.ServerID)
				for _, alias := range a.IDStore.AliasVirtualIDs(id) {
					keys = append(keys, "id:"+alias)
				}
			}
			if name := strings.TrimSpace(c.Name); name != "" && taxonomyKindMergesByName(kind) {
				keys = append(keys, "name:"+strings.ToLower(name))
			}
			for _, key := range keys {
				if owner, ok := owners[key]; ok {
					union(owner, i)
				} else {
					owners[key] = i
				}
			}
		}
	})
	// Years default to numeric order even for a single server.
	if kind.entityType == "Year" && strings.TrimSpace(queryValue(query, "SortBy")) == "" {
		sort.SliceStable(groups, func(i, j int) bool {
			left, leftOK := taxonomyYearSortValue(groups[i][0].DTO)
			right, rightOK := taxonomyYearSortValue(groups[j][0].DTO)
			if leftOK != rightOK {
				return leftOK
			}
			if left != right {
				return left < right
			}
			return compareCatalogText(groups[i][0].Name, groups[j][0].Name) < 0
		})
		return groups
	}
	// Growing prefixes are only stable in the order chosen by their server.
	if !mergeOrder {
		return groups
	}
	// Use the same order and virtual-ID tie breaker as ordinary catalog pages.
	keys := make([]map[string]any, 0, len(groups))
	byID := make(map[string][]*taxonomyDetailCandidate, len(groups))
	for _, group := range groups {
		first := group[0]
		id := "name:" + strings.ToLower(strings.TrimSpace(first.Name))
		if first.OriginalID != "" {
			id = batch.GetOrCreateVirtualID(first.OriginalID, first.ServerID)
		}
		key := maps.Clone(first.DTO)
		key["Id"] = id
		byID[id] = group
		keys = append(keys, key)
	}
	order := cloneValues(query)
	if queryValue(order, "SortBy") == "" {
		setQueryValue(order, "SortBy", "SortName")
	}
	if err := a.sortCatalogItemsForRequest(r, keys, order); err != nil {
		_ = sortCatalogItems(keys, url.Values{"SortBy": {"SortName"}})
	}
	for i, key := range keys {
		groups[i] = byID[itemID(key)]
	}
	return groups
}

// A serial proof preserves page order and shares one HTTP budget across
// entity scans and rating metadata. The row cap also bounds cache-only work.
func (a *App) proveTaxonomyList(r *http.Request, kind taxonomyDetailKind, groups [][]*taxonomyDetailCandidate, window int, fan *libraryFanOut) [][]*taxonomyDetailCandidate {
	const proofLimit = 32
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	rc := *requestContextFrom(ctx)
	session := a.parentalSessionFor(r)
	rc.Parental = a.newParentalReadSession(session.maxRating, session.blockUnrated)
	rc.Parental.catalog.remaining = proofLimit
	r = r.WithContext(context.WithValue(ctx, requestContextKey{}, &rc))
	kept := make([][]*taxonomyDetailCandidate, 0, min(window, proofLimit))
	attempts := 0
	for _, group := range groups {
		if len(kept) >= window || attempts >= proofLimit || ctx.Err() != nil || kind.worksFilter == "" {
			fan.incomplete.Store(true)
			break
		}
		var proven []*taxonomyDetailCandidate
		for _, c := range group {
			if attempts >= proofLimit || ctx.Err() != nil || rc.Parental.catalog.wasDenied() {
				fan.incomplete.Store(true)
				break
			}
			attempts++
			switch a.proveTaxonomyInstanceVisible(r, kind, AdditionalInstance{ServerID: c.ServerID, OriginalID: c.OriginalID}) {
			case taxonomyVisibilityProven:
				proven = append(proven, c)
			case taxonomyVisibilityUnconfirmed:
				fan.incomplete.Store(true)
			}
		}
		if len(proven) > 0 {
			kept = append(kept, proven)
		}
	}
	if ctx.Err() != nil || rc.Parental.catalog.wasDenied() {
		fan.incomplete.Store(true)
	}
	return kept
}

func (a *App) taxonomyListPage(r *http.Request, groups [][]*taxonomyDetailCandidate, batch *idWriteBatch) []map[string]any {
	cfg := a.ConfigStore.Snapshot()
	uid := a.clientFacingUserIDFor(r)
	page := make([]map[string]any, 0, len(groups))
	for _, group := range groups {
		display := a.taxonomyDetailDisplayCandidate(cfg, group)
		dto := display.DTO
		rewriteResponseIDsInto(dto, display.ServerID, a.IDStore, cfg.Server.ID, uid, batch)
		id := itemID(dto)
		for _, c := range group {
			if c != display && id != "" && c.OriginalID != "" {
				batch.AssociateAdditionalInstance(id, c.OriginalID, c.ServerID)
			}
		}
		page = append(page, dto)
	}
	return page
}
