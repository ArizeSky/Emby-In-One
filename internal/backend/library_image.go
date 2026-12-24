package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type indexedItem struct {
	Item     map[string]any
	ServerID string
	SortA    int
	SortB    int
}

func (a *App) registerLibraryAndImageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /Library/VirtualFolders", a.withContext(a.requireAuth(a.handleLibraryVirtualFolders)))
	mux.HandleFunc("GET /Library/SelectableRemoteLibraries", a.withContext(a.requireAuth(a.handleLibrarySelectableRemoteLibraries)))
	mux.HandleFunc("GET /Library/MediaFolders", a.withContext(a.requireAuth(a.handleLibraryMediaFolders)))
	mux.HandleFunc("GET /Items/Prefixes", a.withContext(a.requireAuth(a.handleItemsPrefixes)))
	for _, endpoint := range []string{"Genres", "MusicGenres", "Studios", "Persons", "Artists", "Artists/AlbumArtists", "Years", "Tags", "OfficialRatings"} {
		current := endpoint
		mux.HandleFunc("GET /"+current, a.withContext(a.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			a.handleLibraryTaxonomy(w, r, current)
		})))
	}
	mux.HandleFunc("GET /Shows/Upcoming", a.withContext(a.requireAuth(func(w http.ResponseWriter, r *http.Request) { a.handleLibraryTaxonomy(w, r, "Shows/Upcoming") })))
	mux.HandleFunc("GET /Shows/{seriesId}/Seasons", gzipResponse(a.withContext(a.requireAuth(a.handleShowsSeasons))))
	mux.HandleFunc("GET /Shows/{seriesId}/Episodes", gzipResponse(a.withContext(a.requireAuth(a.handleShowsEpisodes))))
	mux.HandleFunc("GET /Search/Hints", gzipResponse(a.withContext(a.requireAuth(a.handleSearchHints))))
	mux.HandleFunc("GET /Items/{itemId}/Images/{imageType}", a.withContext(a.handleItemImage))
	mux.HandleFunc("GET /Items/{itemId}/Images/{imageType}/{imageIndex}", a.withContext(a.handleItemImage))
	mux.HandleFunc("GET /Users/{userId}/Images/{imageType}", a.withContext(a.handleUserImageNotFound))
	mux.HandleFunc("GET /Users/{userId}/Images/{imageType}/{imageIndex}", a.withContext(a.handleUserImageNotFound))
}

func (a *App) handleLibraryVirtualFolders(w http.ResponseWriter, r *http.Request) {
	a.handleLibraryNamedArray(w, r, "/Library/VirtualFolders")
}

func (a *App) handleLibrarySelectableRemoteLibraries(w http.ResponseWriter, r *http.Request) {
	a.handleLibraryNamedArray(w, r, "/Library/SelectableRemoteLibraries")
}

// fanOutRequest derives the fan-out context. In the low profile, queued and
// in-flight catalog fan-out shares the configured global timeout even when the
// client request carries no deadline; the standard profile keeps the request
// context unchanged.
func (a *App) fanOutRequest(r *http.Request) (*http.Request, context.CancelFunc) {
	if a.catalogSlots == nil {
		return r, func() {}
	}
	timeout := time.Duration(a.ConfigStore.Snapshot().Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	return r.WithContext(ctx), cancel
}

// finishLowProfileFanOut reports whether the handler should continue writing a
// response. In the low profile an abandoned request stops silently while an
// expired global budget keeps the collected results and marks them incomplete.
func (a *App) finishLowProfileFanOut(w http.ResponseWriter, r, fanOutR *http.Request) bool {
	if requestAbandoned(r.Context()) {
		return false
	}
	if a.catalogSlots != nil && fanOutR.Context().Err() == context.DeadlineExceeded {
		markIncompleteResultsHeader(w)
	}
	return true
}

func (a *App) handleLibraryNamedArray(w http.ResponseWriter, r *http.Request, upstreamPath string) {
	reqCtx := requestContextFrom(r.Context())
	onlineClients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	fanOutR, cancel := a.fanOutRequest(r)
	defer cancel()
	multiSource := len(onlineClients) > 1
	hidden := a.hiddenLibrariesFor(reqCtx)
	batch := a.IDStore.beginWriteBatch()
	defer func() { _ = batch.commit() }()
	clientUserID := a.clientFacingUserIDFor(r)

	groups := fanOutClients(fanOutR.Context(), a, onlineClients, func(c *UpstreamClient) []map[string]any {
		payload, err := c.RequestJSON(fanOutR.Context(), reqCtx, a.Identity, http.MethodGet, upstreamPath, cloneValues(r.URL.Query()), nil)
		if err != nil {
			return nil
		}
		items := asItems(payload)
		items = filterHiddenLibraryItems(items, c.ID, hidden)
		for _, item := range items {
			rewriteResponseIDsInto(item, c.ID, a.IDStore, cfg.Server.ID, clientUserID, batch)
			if multiSource {
				if name, _ := item["Name"].(string); name != "" {
					item["Name"] = name + " (" + c.Name + ")"
				}
			}
		}
		return items
	})
	if !a.finishLowProfileFanOut(w, r, fanOutR) {
		return
	}
	batch.commit()
	writeJSON(w, http.StatusOK, flattenItems(groups))
}

func (a *App) handleLibraryMediaFolders(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	fanOutR, cancel := a.fanOutRequest(r)
	defer cancel()
	hidden := a.hiddenLibrariesFor(reqCtx)
	batch := a.IDStore.beginWriteBatch()
	defer func() { _ = batch.commit() }()
	clientUserID := a.clientFacingUserIDFor(r)

	groups := fanOutClients(fanOutR.Context(), a, clients, func(c *UpstreamClient) []map[string]any {
		payload, err := c.RequestJSON(fanOutR.Context(), reqCtx, a.Identity, http.MethodGet, "/Library/MediaFolders", cloneValues(r.URL.Query()), nil)
		if err != nil {
			return nil
		}
		items := asItems(payload)
		items = filterHiddenLibraryItems(items, c.ID, hidden)
		for _, item := range items {
			rewriteResponseIDsInto(item, c.ID, a.IDStore, cfg.Server.ID, clientUserID, batch)
		}
		return items
	})
	if !a.finishLowProfileFanOut(w, r, fanOutR) {
		return
	}
	batch.commit()
	results := flattenItems(groups)
	a.writeItemsResponse(w, map[string]any{"Items": toAnySlice(results), "TotalRecordCount": len(results), "StartIndex": 0}, incompleteResultsMarked(w))
}

func (a *App) handleLibraryTaxonomy(w http.ResponseWriter, r *http.Request, endpoint string) {
	reqCtx := requestContextFrom(r.Context())
	if hasBatchIDQuery(r.URL.Query()) && validateBatchIDQuery(r.URL.Query()) != nil {
		invalidBatchIDResponse(w)
		return
	}
	clients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	fanOutR, cancel := a.fanOutRequest(r)
	defer cancel()
	batch := a.IDStore.beginWriteBatch()
	defer func() { _ = batch.commit() }()
	clientUserID := a.clientFacingUserIDFor(r)

	// Upstream window: fetch the prefix covering this page's StartIndex+Limit so
	// merged pagination sees enough candidates without pulling unbounded lists.
	clientQuery := cloneValues(r.URL.Query())
	upstreamQuery := cloneValues(clientQuery)
	deleteQueryValues(upstreamQuery, "StartIndex", "startindex")
	if limit, ok := queryInt(clientQuery, "Limit"); ok && limit > 0 {
		start := 0
		if s, sok := queryInt(clientQuery, "StartIndex"); sok && s > 0 {
			start = s
		}
		if window := start + limit; window < 5000 {
			setQueryValue(upstreamQuery, "Limit", strconv.Itoa(window))
		}
	}

	groups := fanOutClients(fanOutR.Context(), a, clients, func(c *UpstreamClient) []any {
		query := cloneValues(upstreamQuery)
		query.Set("UserId", c.clientUserID())
		// Taxonomies scoped to a library arrive with a *virtual* ParentId. Translate it
		// per upstream and skip servers that do not own that library, otherwise the
		// upstream cannot resolve the id and the genre/studio tab renders empty.
		if pid := firstQueryValue(query, "ParentId", "parentId", "parentid"); pid != "" {
			resolvedParent, status := a.resolveRouteForRequest(reqCtx, pid)
			if status != 0 || resolvedParent.ServerID != c.ID {
				return nil
			}
			query.Set("ParentId", resolvedParent.OriginalID)
			deleteQueryValues(query, "ParentId")
		}
		if hasBatchIDQuery(query) {
			translated := translateBatchIDQueryForServer(query, c.ID, a.IDStore)
			if translated.Err != nil || translated.Empty {
				return nil
			}
			query = translated.Query
		}
		payload, err := c.RequestJSON(fanOutR.Context(), reqCtx, a.Identity, http.MethodGet, "/"+endpoint, query, nil)
		if err != nil {
			return nil
		}
		// Years and OfficialRatings on Emby return scalar arrays; map into DTO-like
		// objects for Years/OfficialRatings only when scalar, keeping object DTOs intact.
		rawItems := taxonomyRawItems(payload)
		items := make([]any, 0, len(rawItems))
		for _, raw := range rawItems {
			switch typed := raw.(type) {
			case map[string]any:
				item := cloneCatalogRawMap(typed)
				rewriteResponseIDsInto(item, c.ID, a.IDStore, cfg.Server.ID, clientUserID, batch)
				items = append(items, item)
			case string:
				if strings.TrimSpace(typed) != "" {
					items = append(items, map[string]any{"Name": typed})
				}
			case float64, int, int64:
				items = append(items, map[string]any{"Name": formatScalarText(typed)})
			}
		}
		return items
	})
	if !a.finishLowProfileFanOut(w, r, fanOutR) {
		return
	}
	batch.commit()
	// Merge and deduplicate across servers before paginating locally: taxonomies
	// dedupe by Name, Shows/Upcoming dedupe by SeriesId/Id or Name+Year.
	merged := make([]any, 0)
	seenKey := make(map[string]bool)
	for _, group := range groups {
		for _, entry := range group {
			key := taxonomyDedupeKey(endpoint, entry)
			if key != "" {
				if seenKey[key] {
					continue
				}
				seenKey[key] = true
			}
			merged = append(merged, entry)
		}
	}
	// Deterministic ordering across servers so StartIndex paging is stable.
	sort.SliceStable(merged, func(i, j int) bool {
		mi, _ := merged[i].(map[string]any)
		mj, _ := merged[j].(map[string]any)
		li, lj := itemText(mi, "Name"), itemText(mj, "Name")
		if endpoint == "Years" {
			return compareCatalogText(li, lj) > 0
		}
		if strings.EqualFold(li, lj) {
			return itemID(mi) < itemID(mj)
		}
		return compareCatalogText(li, lj) < 0
	})
	page := paginateAnyItems(merged, clientQuery)
	a.writeItemsResponse(w, page, incompleteResultsMarked(w))
}

func taxonomyRawItems(payload any) []any {
	switch typed := payload.(type) {
	case []any:
		return typed
	case map[string]any:
		if raw, ok := typed["Items"]; ok {
			return taxonomyRawItems(raw)
		}
		if raw, ok := typed["items"]; ok {
			return taxonomyRawItems(raw)
		}
	}
	return nil
}

func formatScalarText(v any) string {
	switch n := v.(type) {
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	case int:
		return strconv.Itoa(n)
	case int64:
		return strconv.FormatInt(n, 10)
	default:
		return fmt.Sprint(v)
	}
}

func taxonomyDedupeKey(endpoint string, entry any) string {
	m, ok := entry.(map[string]any)
	if !ok {
		return fmt.Sprint(entry)
	}
	if endpoint == "Shows/Upcoming" {
		if id := itemID(m); id != "" {
			return "id:" + id
		}
		return strings.ToLower(itemText(m, "Name")) + "|" + formatScalarText(m["ProductionYear"])
	}
	if name := strings.ToLower(strings.TrimSpace(itemText(m, "Name"))); name != "" {
		return "name:" + name
	}
	if id := itemID(m); id != "" {
		return "id:" + id
	}
	return ""
}

func paginateAnyItems(merged []any, query url.Values) map[string]any {
	total := len(merged)
	start := 0
	if s := queryValue(query, "StartIndex"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			start = v
		}
	}
	if start > len(merged) {
		start = len(merged)
	}
	merged = merged[start:]
	if lim := queryValue(query, "Limit"); lim != "" {
		if v, err := strconv.Atoi(lim); err == nil && v >= 0 && v < len(merged) {
			merged = merged[:v]
		}
	}
	return map[string]any{
		"Items":            merged,
		"TotalRecordCount": total,
		"StartIndex":       start,
	}
}
func (a *App) handleShowsSeasons(w http.ResponseWriter, r *http.Request) {
	a.serveShowBrowse(w, r, a.collectShowSeasons)
}

func (a *App) collectShowSeasons(r *http.Request, resolved *routeResolution) ([]map[string]any, showListAvailability) {
	reqCtx := requestContextFrom(r.Context())
	// Complete the route series' identity before the candidate server set is
	// collected: a copy only provider ids reveal would otherwise be missing from
	// the season merge (design §3.1).
	seriesResolution := a.ensureSeriesRouteIdentity(r.Context(), reqCtx, r.PathValue("seriesId"), requestCatalogBudget(reqCtx))
	if refreshed, status := a.resolveRouteForRequest(reqCtx, r.PathValue("seriesId")); status == 0 {
		resolved = refreshed
	}
	instances := a.collectAllowedInstances(reqCtx, resolved)
	cfg := a.ConfigStore.Snapshot()
	// The whole page is one write unit: the merge loop mints a mapping per
	// season and the output loop rewrites each item, so per-ID commits would put
	// one fsync behind every field of every row. The commit below still happens
	// before the response.
	batch := a.IDStore.beginWriteBatch()
	defer func() { _ = batch.commit() }()
	merged := map[int]*indexedItem{}
	unknown := []indexedItem{}
	identities := map[string]string{}
	pages, availability := a.collectShowPages(r, instances, "Seasons", r.URL.Query())
	for _, page := range pages {
		inst, rows := page.instance, page.rows
		a.registerShowIdentities(rows, inst.ServerID, false, identities, batch)
		rows = a.parentalFilterServerItems(r, inst.Client, rows)
		for _, item := range rows {
			season := cloneCatalogRawMap(item)
			idx, ok := numericInt(season["IndexNumber"])
			if !ok {
				originalID, _ := season["Id"].(string)
				season["_originalId"] = originalID
				if originalID != "" {
					season["Id"] = batch.GetOrCreateVirtualID(originalID, inst.ServerID)
				}
				unknown = append(unknown, indexedItem{Item: season, ServerID: inst.ServerID})
				continue
			}
			if existing, found := merged[idx]; found {
				virtualID, _ := existing.Item["Id"].(string)
				if virtualID == "" {
					if originalID, _ := existing.Item["_originalId"].(string); originalID != "" {
						virtualID = batch.GetOrCreateVirtualID(originalID, existing.ServerID)
					}
				}
				if originalID, _ := season["Id"].(string); virtualID != "" && originalID != "" {
					batch.AssociateAdditionalInstance(virtualID, originalID, inst.ServerID)
				}
				// Check if candidate has better metadata; if so, replace
				if isBetterMetadata(existing.Item, existing.ServerID, season, inst.ServerID, cfg) {
					season["_originalId"], _ = season["Id"].(string)
					season["Id"] = virtualID
					existing.Item = season
					existing.ServerID = inst.ServerID
				}
				continue
			}
			originalID, _ := season["Id"].(string)
			season["_originalId"] = originalID
			season["Id"] = batch.GetOrCreateVirtualID(originalID, inst.ServerID)
			merged[idx] = &indexedItem{Item: season, ServerID: inst.ServerID, SortA: idx}
		}
	}
	keys := make([]int, 0, len(merged))
	for idx := range merged {
		keys = append(keys, idx)
	}
	sort.Ints(keys)
	items := make([]map[string]any, 0, len(keys)+len(unknown))
	for _, idx := range keys {
		item := merged[idx].Item
		preservedID, _ := item["Id"].(string)
		a.recordShowDisplaySource(item, preservedID, merged[idx].ServerID, batch)
		delete(item, "_originalId")
		delete(item, "Id")
		rewriteResponseIDsInto(item, merged[idx].ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r), batch)
		item["Id"] = preservedID
		items = append(items, item)
	}
	for _, entry := range unknown {
		preservedID, _ := entry.Item["Id"].(string)
		a.recordShowDisplaySource(entry.Item, preservedID, entry.ServerID, batch)
		delete(entry.Item, "_originalId")
		delete(entry.Item, "Id")
		rewriteResponseIDsInto(entry.Item, entry.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r), batch)
		entry.Item["Id"] = preservedID
		items = append(items, entry.Item)
	}
	// Unconfirmed parent facts leave the list partial: copies are not guessed
	// together, and the incomplete-results marker says so.
	if !seriesResolution.ParentFactsComplete {
		availability.incomplete = true
	}
	batch.commit()
	return items, availability
}

func (a *App) handleShowsEpisodes(w http.ResponseWriter, r *http.Request) {
	a.serveShowBrowse(w, r, a.collectShowEpisodes)
}

func (a *App) collectShowEpisodes(r *http.Request, resolved *routeResolution) ([]map[string]any, showListAvailability) {
	reqCtx := requestContextFrom(r.Context())
	seriesID := r.PathValue("seriesId")
	query := r.URL.Query()
	budget := requestCatalogBudget(reqCtx)
	// Yamby may send /Shows/{seasonId}/Episodes, with or without SeasonId.
	// Keep the original path for paging and scope the upstream read to this season.
	if parent := a.episodePathParent(r, resolved, budget); parent != "" {
		setQueryValue(query, "SeasonId", seriesID)
		seriesID = a.IDStore.GetOrCreateVirtualID(parent, resolved.ServerID)
	}
	// Complete the route series' identity before the candidate server set is
	// collected: a copy only provider ids reveal would otherwise be missing from
	// the episode merge (design §3.1).
	seriesResolution := a.ensureSeriesRouteIdentity(r.Context(), reqCtx, seriesID, budget)
	resolved, status := a.resolveRouteForRequest(reqCtx, seriesID)
	if status != 0 || resolved == nil {
		return nil, showListAvailability{incomplete: true}
	}
	instances := a.collectAllowedInstances(reqCtx, resolved)
	cfg := a.ConfigStore.Snapshot()
	// Same write unit as the seasons page: one commit for the whole list, issued
	// before the response (see handleShowsSeasons).
	batch := a.IDStore.beginWriteBatch()
	defer func() { _ = batch.commit() }()
	merged := map[string]*indexedItem{}
	var unkeyed []indexedItem
	identities := map[string]string{}
	pages, availability := a.collectShowPages(r, instances, "Episodes", query)
	for _, page := range pages {
		inst, rows := page.instance, page.rows
		a.registerShowIdentities(rows, inst.ServerID, true, identities, batch)
		rows = a.parentalFilterServerItems(r, inst.Client, rows)
		for _, item := range rows {
			episode := cloneCatalogRawMap(item)
			seasonNum, okSeason := numericInt(episode["ParentIndexNumber"])
			episodeNum, okEpisode := numericInt(episode["IndexNumber"])
			if !okSeason || !okEpisode {
				originalID, _ := episode["Id"].(string)
				episode["_originalId"] = originalID
				episode["Id"] = batch.GetOrCreateVirtualID(originalID, inst.ServerID)
				unkeyed = append(unkeyed, indexedItem{Item: episode, ServerID: inst.ServerID})
				continue
			}
			key := strconv.Itoa(seasonNum) + ":" + strconv.Itoa(episodeNum)
			if existing, found := merged[key]; found {
				virtualID, _ := existing.Item["Id"].(string)
				if virtualID == "" {
					if originalID, _ := existing.Item["_originalId"].(string); originalID != "" {
						virtualID = batch.GetOrCreateVirtualID(originalID, existing.ServerID)
					}
				}
				if originalID, _ := episode["Id"].(string); virtualID != "" && originalID != "" {
					batch.AssociateAdditionalInstance(virtualID, originalID, inst.ServerID)
				}
				// Check if candidate has better metadata; if so, replace
				if isBetterMetadata(existing.Item, existing.ServerID, episode, inst.ServerID, cfg) {
					episode["_originalId"], _ = episode["Id"].(string)
					episode["Id"] = virtualID
					existing.Item = episode
					existing.ServerID = inst.ServerID
				}
				continue
			}
			originalID, _ := episode["Id"].(string)
			episode["_originalId"] = originalID
			episode["Id"] = batch.GetOrCreateVirtualID(originalID, inst.ServerID)
			merged[key] = &indexedItem{Item: episode, ServerID: inst.ServerID, SortA: seasonNum, SortB: episodeNum}
		}
	}
	entries := make([]indexedItem, 0, len(merged))
	for _, entry := range merged {
		entries = append(entries, *entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].SortA != entries[j].SortA {
			return entries[i].SortA < entries[j].SortA
		}
		return entries[i].SortB < entries[j].SortB
	})
	items := make([]map[string]any, 0, len(entries)+len(unkeyed))
	for _, entry := range entries {
		preservedID, _ := entry.Item["Id"].(string)
		a.recordShowDisplaySource(entry.Item, preservedID, entry.ServerID, batch)
		delete(entry.Item, "_originalId")
		delete(entry.Item, "Id")
		rewriteResponseIDsInto(entry.Item, entry.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r), batch)
		entry.Item["Id"] = preservedID
		items = append(items, entry.Item)
	}
	for _, entry := range unkeyed {
		preservedID, _ := entry.Item["Id"].(string)
		a.recordShowDisplaySource(entry.Item, preservedID, entry.ServerID, batch)
		delete(entry.Item, "_originalId")
		delete(entry.Item, "Id")
		rewriteResponseIDsInto(entry.Item, entry.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r), batch)
		entry.Item["Id"] = preservedID
		items = append(items, entry.Item)
	}
	// Unconfirmed parent facts leave the list partial: copies are not guessed
	// together, and the incomplete-results marker says so.
	if !seriesResolution.ParentFactsComplete {
		availability.incomplete = true
	}
	batch.commit()
	return items, availability
}

func (a *App) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	fanOutR, cancel := a.fanOutRequest(r)
	defer cancel()

	// A failed client returns nil so its group is simply absent from the merge.
	perClient := fanOutClients(fanOutR.Context(), a, clients, func(c *UpstreamClient) *upstreamItemsResult {
		query := cloneValues(r.URL.Query())
		query.Set("UserId", c.clientUserID())
		payload, err := c.RequestJSON(fanOutR.Context(), reqCtx, a.Identity, http.MethodGet, "/Search/Hints", query, nil)
		if err != nil {
			return nil
		}
		block, ok := payload.(map[string]any)
		if !ok {
			return nil
		}
		items := asItems(map[string]any{"Items": block["SearchHints"]})
		if len(items) == 0 {
			items = asItems(payload)
		}
		return &upstreamItemsResult{ServerID: c.ID, Items: items}
	})

	if !a.finishLowProfileFanOut(w, r, fanOutR) {
		return
	}
	collected := make([]upstreamItemsResult, 0, len(perClient))
	for _, result := range perClient {
		if result != nil {
			collected = append(collected, *result)
		}
	}
	collected = a.parentalVisibleResults(r, collected)
	merged := a.mergeRoundRobinItems(collected, a.clientFacingUserIDFor(r))

	if !a.strictSanitizedUserDataItems(w, r, merged) {
		return
	}
	payload := map[string]any{
		"SearchHints":      toAnySlice(merged),
		"TotalRecordCount": len(merged),
	}
	if a.parentalResponseReady(w, r, payload) {
		a.writeItemsResponse(w, payload, incompleteResultsMarked(w))
	}
}

// imageSourceUsable reports whether a recorded display/image source may still
// serve bytes for this request: the client must exist and be online, the server
// must currently participate in aggregation (a node paused by an administrator
// is never queried, not even anonymously), and an authenticated request must
// hold a server grant for it. Anonymous image requests keep their deliberate
// public reachability (plan §8.8) but still respect the aggregation switch.
func (a *App) imageSourceUsable(reqCtx *RequestContext, authenticated bool, serverID string) bool {
	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() {
		return false
	}
	if !a.isServerAggregationEnabled(serverID) {
		return false
	}
	if authenticated && !a.isServerAllowed(reqCtx, serverID) {
		return false
	}
	return true
}

// Public images are readable anonymously, but only authenticated users may
// receive a handoff URL, which can contain the upstream account's credential.
func (a *App) imageHandoffEnabled(r *http.Request, client *UpstreamClient) bool {
	if a == nil || r == nil || a.ConfigStore == nil || client == nil {
		return false
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return false
	}
	cfg := a.ConfigStore.Snapshot()
	if effectiveProxyImages(cfg.Playback.ProxyImages, client.ConfigSnapshot().ProxyImages) {
		return false
	}
	switch a.playbackModeForRequest(r, client) {
	case "direct", "redirect":
		return true
	default:
		return false
	}
}

func (a *App) handleItemImage(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	// Distinguish "no credentials" from "credentials present but invalid or
	// disabled". Anonymous image requests stay public (existing behaviour), but a
	// request that carried a token which no longer validates must not be silently
	// downgraded to anonymous — that would let a revoked or disabled user keep
	// reading images. See plan §8.8.
	authenticated := reqCtx != nil && reqCtx.ProxyUser != nil
	if reqCtx != nil && reqCtx.ProxyToken != "" && reqCtx.ProxyUser == nil {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	// A proxy-local playlist/collection image is its first visible member's
	// image: the container has no upstream identity, and a cover must not come
	// from a member this user may not see (localContainerImageItemID answers
	// 404 itself when no visible member exists).
	itemID := r.PathValue("itemId")
	if container, ok := a.localMediaContainer(itemID); ok {
		coverID, served := a.localContainerImageItemID(w, r, container)
		if !served {
			return
		}
		itemID = coverID
	}
	var resolved *routeResolution
	if authenticated {
		var routeStatus int
		resolved, routeStatus = a.resolveRouteForRequest(reqCtx, itemID)
		if routeStatus != 0 {
			w.Header().Set("Cache-Control", "no-store")
			if routeStatus == http.StatusNotFound {
				w.WriteHeader(http.StatusNotFound)
			} else {
				a.writeRouteAccessError(w, routeStatus)
			}
			return
		}
	} else {
		resolved = a.resolveRouteID(itemID)
		if resolved == nil {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}
	// the server access check only applies to authenticated requests.
	if authenticated && !a.isServerAllowed(reqCtx, resolved.ServerID) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	imageType := r.PathValue("imageType")
	type imageCandidate struct{ serverID, originalID string }
	var candidates []imageCandidate
	seen := make(map[string]bool)
	appendCandidate := func(serverID, originalID string) {
		if serverID == "" || originalID == "" {
			return
		}
		key := serverID + "\x00" + originalID
		if seen[key] {
			return
		}
		seen[key] = true
		candidates = append(candidates, imageCandidate{serverID: serverID, originalID: originalID})
	}
	tag := queryValue(r.URL.Query(), "tag")
	tagOwner := imageCandidate{}
	hasTagOwner := false
	if tag != "" {
		if src, ok := a.IDStore.ResolveImageSource(itemID, imageType, tag); ok {
			tagOwner = imageCandidate{serverID: src.ServerID, originalID: src.OriginalID}
			hasTagOwner = true
			appendCandidate(src.ServerID, src.OriginalID)
		}
	}
	if src, ok := a.IDStore.ResolveDisplaySource(itemID); ok {
		appendCandidate(src.ServerID, src.OriginalID)
	}
	appendCandidate(resolved.ServerID, resolved.OriginalID)
	for _, src := range resolved.OtherInstances {
		appendCandidate(src.ServerID, src.OriginalID)
	}
	// A single physical copy cannot disagree with a fallback representation, so it
	// owns every tag it advertises. This restores conditional requests for cold or
	// single-copy entries whose persisted hint does not exist yet (review T-3).
	if tag != "" && !hasTagOwner && len(candidates) == 1 {
		tagOwner = candidates[0]
		hasTagOwner = true
	}

	// A HEAD probe stays HEAD on the first hop and on every followed hop.
	method := http.MethodGet
	if r.Method == http.MethodHead {
		method = http.MethodHead
	}
	conditional := imageConditionalHeaders(r)
	var resp *http.Response
	parentalDenied := false
	// recoverableStatus remembers the last 429/5xx or transport failure so the
	// next eligible copy is tried; it is answered only if no copy succeeds.
	recoverableStatus := 0
	var served imageCandidate
	for _, candidate := range candidates {
		if r.Context().Err() != nil {
			return
		}
		client := a.Upstream.ClientByID(candidate.serverID)
		if !a.imageSourceUsable(reqCtx, authenticated, candidate.serverID) || client == nil {
			continue
		}
		if authenticated {
			allowed, confirmed := a.checkInstanceParentalAccess(r, client, candidate.originalID)
			if r.Context().Err() != nil {
				return
			}
			if !confirmed {
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if !allowed {
				parentalDenied = true
				continue
			}
		}
		imagePath := "/Items/" + candidate.originalID + "/Images/" + imageType
		if imageIndex := r.PathValue("imageIndex"); imageIndex != "" {
			imagePath += "/" + imageIndex
		}
		imageQuery := cloneValues(r.URL.Query())
		stripProxyCredentialQuery(imageQuery)
		// Client validators describe one representation: only the copy that
		// owns the requested tag may evaluate them, never a fallback copy.
		var transport http.Header
		if !hasTagOwner || candidate != tagOwner {
			// A tag belongs to its recorded source only. Reusing it on another
			// copy can turn a valid fallback into a stale 404 or validator hit.
			deleteQueryValues(imageQuery, "tag")
		} else {
			setQueryValue(imageQuery, "tag", tag)
			transport = conditional
		}
		// In direct and redirect playback modes an image can use the same
		// upstream handoff as media. Keep conditional requests on the existing
		// EIO path so the tag owner, validators and fallback representation stay
		// bound exactly as before. HEAD also stays on that path and never causes
		// a GET on behalf of a client that only requested response headers.
		if r.Method != http.MethodHead && len(conditional) == 0 && a.imageHandoffEnabled(r, client) {
			if upstreamURL, buildErr := client.BuildURL(imagePath, imageQuery, true, reqCtx); buildErr == nil && validHandoffTarget(r, client, upstreamURL) {
				if location, handoffErr := a.resolveUpstreamHandoffURL(r.Context(), r, client, upstreamURL); handoffErr == nil && validHandoffTarget(r, client, location) {
					w.Header().Set("Cache-Control", "no-store")
					w.Header().Set("Location", location)
					w.WriteHeader(http.StatusFound)
					return
				}
			}
		}
		var err error
		// The image handler follows redirects itself, so it pins one identity for
		// the first hop and every follow: a candidate fallback or a concurrent
		// capture update must not change the client between hops.
		snapshot := client.resolveIdentitySnapshot(reqCtx, a.Identity, nil)
		resp, err = client.StreamMethodWithIdentity(r.Context(), reqCtx, method, imagePath, imageQuery, snapshot, transport)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			resp, recoverableStatus = nil, http.StatusBadGateway
			continue
		}
		if isRedirectStatus(resp.StatusCode) && !client.Config.FollowRedirects {
			resp.Body.Close()
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for hop := 0; isRedirectStatus(resp.StatusCode) && hop < maxStreamRedirectHops; hop++ {
			location := resp.Header.Get("Location")
			if location == "" {
				break
			}
			var base *url.URL
			if resp.Request != nil {
				base = resp.Request.URL
			}
			abs, rerr := resolveRedirectTarget(base, location)
			if rerr != nil || abs == nil {
				break
			}
			followed, ferr := client.fetchRedirectTargetMethod(r.Context(), reqCtx, method, abs.String(), snapshot, transport)
			if ferr != nil {
				resp.Body.Close()
				if errors.Is(ferr, context.Canceled) || errors.Is(ferr, context.DeadlineExceeded) {
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			resp.Body.Close()
			resp = followed
		}
		if isRedirectStatus(resp.StatusCode) {
			resp.Body.Close()
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			resp = nil
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			recoverableStatus = resp.StatusCode
			resp.Body.Close()
			resp = nil
			continue
		}
		served = candidate
		break
	}
	if resp == nil {
		w.Header().Set("Cache-Control", "no-store")
		if recoverableStatus != 0 {
			w.WriteHeader(recoverableStatus)
		} else if parentalDenied {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	defer resp.Body.Close()
	// A 304 is reached only after current source, grant and rating checks.
	// Validators are only ever evaluated by the copy that owns the requested
	// tag, so only that copy's representation may hand them to the client. A
	// fallback copy's ETag/Last-Modified at this URL would later be sent to the
	// recovered owner, which could answer 304 and pin the fallback image.
	fromTagOwner := hasTagOwner && served == tagOwner
	fallbackRepresentation := hasTagOwner && !fromTagOwner
	switch {
	case resp.StatusCode >= 400:
		w.Header().Set("Cache-Control", "no-store")
	case authenticated:
		w.Header().Set("Cache-Control", "private, no-store")
	case fallbackRepresentation:
		w.Header().Set("Cache-Control", "no-store")
	case tag != "" && !hasTagOwner:
		// Multiple copies and no persisted owner: the representation cannot be
		// bound to a validator, so do not ask the browser to revalidate a resource
		// that can never answer 304. The tag itself is immutable; a short public
		// cache is the conservative middle ground (review T-3).
		w.Header().Set("Cache-Control", "public, max-age=60")
	default:
		w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
	}
	forwarded := []string{"Content-Type", "Content-Length", "Content-Range"}
	if fromTagOwner {
		forwarded = append(forwarded, "ETag", "Last-Modified")
	}
	for _, header := range forwarded {
		if value := resp.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// imageConditionalHeaders copies the client's cache validators for the image
// candidate that owns the requested representation.
func imageConditionalHeaders(r *http.Request) http.Header {
	headers := http.Header{}
	for _, name := range []string{"If-None-Match", "If-Modified-Since"} {
		if values := r.Header.Values(name); len(values) > 0 {
			headers[name] = append([]string(nil), values...)
		}
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

func (a *App) handleUserImageNotFound(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotFound)
}

func numericInt(value any) (int, bool) {
	switch typed := value.(type) {
	case float64:
		return int(typed), true
	case float32:
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		if err == nil {
			return int(parsed), true
		}
	case string:
		parsed, err := strconv.Atoi(typed)
		if err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func toAnySlice(items []map[string]any) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}
