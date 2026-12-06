package backend

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// localResumeRecordScanLimit bounds local history enrichment independently of
// aggregate catalog scanning and NextUp's per-series fan-out.
const localResumeRecordScanLimit = 5000

func (a *App) handleUserItemsResume(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	// Non-admin users: serve resume from local WatchStore. Without it there is
	// no per-user history to answer from; the shared upstream account's list
	// (its items, order and media fields) must never stand in for it.
	if reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
		if a.WatchStore == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"message": "Local watch history is unavailable"})
			return
		}
		a.handleLocalResume(w, r, reqCtx)
		return
	}
	query := cloneValues(r.URL.Query())
	if err := validateCatalogSort(query); err != nil {
		writeCatalogSortError(w, err)
		return
	}
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	if parentID != "" && parentID != "0" && !strings.EqualFold(parentID, "root") {
		scope := a.newResumeContainerScope(r, reqCtx, parentID)
		if scope == nil {
			writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return
		}
		clients := a.allowedClients(reqCtx)
		originalIDs := map[string]struct{}{}
		for _, originalID := range scope.instances {
			originalIDs[originalID] = struct{}{}
		}
		cfg := a.ConfigStore.Snapshot()
		globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
		if globalTimeout <= 0 {
			globalTimeout = 15 * time.Second
		}
		tasks := make([]upstreamTask, 0, len(scope.instances))
		for index, client := range clients {
			c := client
			originalID, ok := scope.instances[c.ID]
			if !ok {
				continue
			}
			tasks = append(tasks, upstreamTask{
				index: index,
				fn: func(bgCtx context.Context) upstreamItemsResult {
					instQuery := cloneValues(query)
					setQueryValue(instQuery, "ParentId", originalID)
					items, complete, truncated, err := a.fetchMergedItemsFromUpstream(bgCtx, reqCtx, c, "/Users/%s/Items/Resume", instQuery, nil, scope.budget)
					if err != nil && len(items) == 0 {
						return upstreamItemsResult{Err: err}
					}
					if scope.kind == "Series" || scope.kind == "" {
						items = filterSeriesItems(items, originalIDs)
					}
					return upstreamItemsResult{ServerID: c.ID, Items: items, Complete: complete && err == nil, Truncated: truncated || err != nil}
				},
			})
		}
		grace := time.Duration(cfg.Timeouts.SearchGracePeriod) * time.Millisecond
		for _, client := range clients {
			if client.Config.PagedScan {
				grace = 0
				break
			}
		}
		results, report := a.aggregateUpstreamsWithReport(r.Context(), aggregationConfig{gracePeriod: grace, globalTimeout: globalTimeout}, tasks)
		incomplete := report.Incomplete
		// Resume is another merged list exit: without the parent-series facts an
		// already-alias-merged family would not dedupe its episodes here even
		// though /Items, NextUp and Counts do (review C-01).
		seriesResolution := a.ensureEpisodeSeriesIdentities(r.Context(), reqCtx, results, requestCatalogBudget(reqCtx))
		if !seriesResolution.ParentFactsComplete {
			incomplete = true
		}
		a.writeMergedParentalResponse(w, r, results, incomplete)
		return
	}
	results, incomplete := a.fetchItemsAcrossUpstreams(r.Context(), reqCtx, "/Users/%s/Items/Resume", query, nil)
	seriesResolution := a.ensureEpisodeSeriesIdentities(r.Context(), reqCtx, results, requestCatalogBudget(reqCtx))
	if !seriesResolution.ParentFactsComplete {
		incomplete = true
	}
	a.writeMergedParentalResponse(w, r, results, incomplete)
}

// handleLocalResume serves bounded WatchStore candidate pages with enriched metadata.
// Container scope and client pagination are applied before writing the response.
func (a *App) handleLocalResume(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext) {
	query := cloneValues(r.URL.Query())
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	var scope *resumeContainerScope
	if parentID != "" && parentID != "0" && !strings.EqualFold(parentID, "root") {
		scope = a.newResumeContainerScope(r, reqCtx, parentID)
		if scope == nil {
			writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return
		}
	}
	if err := validateCatalogSort(query); err != nil {
		writeCatalogSortError(w, err)
		return
	}

	startIndex := 0
	if start, ok := queryInt(query, "StartIndex"); ok && start > 0 {
		startIndex = start
	}
	limit := 20
	if requested, ok := queryInt(query, "Limit"); ok && requested > 0 {
		limit = requested
	}
	// The scan is bounded by localResumeRecordScanLimit; clamp the client window
	// to that bound before adding so startIndex+limit cannot overflow or request
	// work the scan can never satisfy.
	if startIndex > localResumeRecordScanLimit {
		startIndex = localResumeRecordScanLimit
	}
	if limit > localResumeRecordScanLimit {
		limit = localResumeRecordScanLimit
	}
	if limit <= 0 {
		limit = 1
	}
	pageQuery := cloneValues(r.URL.Query())
	if _, ok := queryInt(pageQuery, "Limit"); !ok || queryValue(query, "Limit") == "0" {
		setQueryValue(pageQuery, "Limit", strconv.Itoa(limit))
	}
	desiredEnd := startIndex + limit
	// A requested global order cannot be computed from a recent-playback prefix.
	fullOrder := len(splitQueryList(firstQueryValue(query, "SortBy", "sortBy"))) > 0
	const batchSize = 100
	var enriched []map[string]any
	incomplete := false
	groups := watchIdentityGroups{store: a.IDStore}
	seenItems, seenSeries := map[string]bool{}, map[string]bool{}
	sources := map[string]resumeItemSource{}
	for offset := 0; offset < localResumeRecordScanLimit; offset += batchSize {
		if r.Context().Err() != nil {
			incomplete = true
			break
		}
		page, err := a.WatchStore.GetResumeCandidatePage(reqCtx.ProxyUser.UserID, batchSize, offset)
		if err != nil {
			if a.Logger != nil {
				a.Logger.Warnf("WatchStore resume page read error: %s", redactURLInError(err))
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to read resume history"})
			return
		}
		if len(page) == 0 {
			break
		}
		// A hidden item is answered before it can claim a seenItems/seenSeries
		// slot: hiding one episode must not hide the next legitimate episode of
		// the same series from Continue Watching (design E.2).
		hidden, hideErr := a.localResumeHiddenRows(reqCtx.ProxyUser.UserID, page)
		if hideErr != nil {
			if a.Logger != nil {
				a.Logger.Warnf("WatchStore resume hide read error: %s", redactURLInError(hideErr))
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to read resume history"})
			return
		}
		var candidates []WatchProgress
		for i := range page {
			if hidden[i] {
				continue
			}
			if scope != nil && scope.kind == "Series" && groups.key(page[i].SeriesVirtualID) != groups.key(parentID) {
				continue
			}
			key := groups.key(page[i].VirtualItemID)
			if seenItems[key] || seenSeries[groups.seriesKey(page[i])] {
				continue
			}
			state, err := a.localUserState(reqCtx.ProxyUser.UserID, privacyItem{virtualID: page[i].VirtualItemID, aliases: a.privacyAliases(page[i].VirtualItemID)})
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to read resume history"})
				return
			}
			if state != nil && state.Played {
				continue
			}
			if _, _, ok := a.resolveWatchItemServer(reqCtx, &page[i]); !ok {
				continue
			}
			candidates = append(candidates, page[i])
			seenItems[key] = true
		}
		recordedCopies := make(map[string]watchMetadataKey, len(candidates))
		for _, candidate := range candidates {
			recordedCopies[candidate.VirtualItemID] = watchMetadataKey{candidate.ServerID, candidate.OriginalItemID}
		}
		batchItems := a.enrichWatchItems(r, reqCtx, candidates)
		progressByID := make(map[string]WatchProgress, len(candidates))
		for _, candidate := range candidates {
			progressByID[candidate.VirtualItemID] = candidate
		}
		for _, item := range batchItems {
			progress, exists := progressByID[itemID(item)]
			if !exists {
				// ID rewriting may select a previously published alias.
				for _, candidate := range candidates {
					if groups.key(candidate.VirtualItemID) == groups.key(itemID(item)) {
						progress, exists = candidate, true
						break
					}
				}
			}
			if !exists || seenSeries[groups.seriesKey(progress)] {
				continue
			}
			if scope != nil {
				matched, uncertain := a.resumeItemInScope(r, reqCtx, scope, progress, item)
				if uncertain {
					incomplete = true
				}
				if !matched {
					continue
				}
			}
			seenSeries[groups.seriesKey(progress)] = true
			enriched = append(enriched, item)
			sources[itemID(item)] = resumeItemSource{
				progress: progress,
				sameCopy: recordedCopies[progress.VirtualItemID] == watchMetadataKey{progress.ServerID, progress.OriginalItemID},
			}
		}
		if !fullOrder && desiredEnd > 0 && len(enriched) >= desiredEnd {
			if len(page) == batchSize {
				// A full WatchStore page can have a tail that was not scanned;
				// report only the confirmed count as a lower bound.
				incomplete = true
			}
			break
		}
		if len(page) < batchSize {
			break
		}
		if offset+batchSize >= localResumeRecordScanLimit && len(page) == batchSize {
			incomplete = true
		}
	}
	if scope != nil && scope.incomplete {
		incomplete = true
	}
	// The enriched DTOs still carry the shared upstream account's UserData and
	// the upstream media layout. A requested global order may sort on watch
	// state, so it must see the local values; otherwise only the returned page
	// is rebuilt, which bounds the extra local reads.
	if fullOrder && !a.sanitizeLocalResumeItems(w, r, enriched, sources) {
		return
	}
	if err := sortCatalogItems(enriched, query); err != nil {
		writeCatalogSortError(w, err)
		return
	}
	payload := paginateItems(enriched, pageQuery)
	if !fullOrder && !a.sanitizeLocalResumeItems(w, r, asItems(payload), sources) {
		return
	}
	if incomplete {
		markIncompleteResults(w, payload)
	}
	a.writeParentalItemsResponse(w, r, payload)
}

// resumeItemSource ties one Resume DTO to the progress row that selected it.
// sameCopy reports that the metadata came from the very copy the row was
// recorded against, so that copy's RunTimeTicks describes the row's position.
type resumeItemSource struct {
	progress WatchProgress
	sameCopy bool
}

// sanitizeLocalResumeItems rebuilds every UserData block from the viewer's own
// records and removes upstream paths and media URLs. A failed local read
// answers 502 instead of shipping the shared state.
func (a *App) sanitizeLocalResumeItems(w http.ResponseWriter, r *http.Request, items []map[string]any, sources map[string]resumeItemSource) bool {
	if !a.strictSanitizedUserDataItems(w, r, items) {
		return false
	}
	privacyListItemMedia(r, items)
	for _, item := range items {
		applyLegacyResumePercentage(item, sources[itemID(item)])
	}
	return true
}

// applyLegacyResumePercentage fills PlayedPercentage for a progress row that
// predates runtime recording. The item's runtime is only trusted when the
// metadata came from the copy the row was recorded on and the rebuilt position
// is that row's own position; any other case keeps the rebuilt value.
func applyLegacyResumePercentage(item map[string]any, source resumeItemSource) {
	if !source.sameCopy || source.progress.RuntimeTicks > 0 {
		return
	}
	ud, _ := item["UserData"].(map[string]any)
	if ud == nil {
		return
	}
	position, _ := ud["PlaybackPositionTicks"].(int64)
	played, _ := ud["Played"].(bool)
	if played || position <= 0 || position != source.progress.PositionTicks {
		return
	}
	runtime := int64(0)
	switch typed := item["RunTimeTicks"].(type) {
	case float64:
		runtime = int64(typed)
	case int64:
		runtime = typed
	}
	if runtime > 0 {
		ud["PlayedPercentage"] = durationPercentage(position, runtime, false)
	}
}

// localResumeHiddenRows reports which of one WatchStore resume page's candidates
// the viewer explicitly hid from resume. It reads the whole page in one batch and
// resolves each candidate through its alias family: an alias added after the hide
// write still finds the decision, and a promoted primary copy keeps it. A read
// failure is reported, never treated as "nothing is hidden": that would show
// entries the viewer removed from Continue Watching.
func (a *App) localResumeHiddenRows(userID string, rows []WatchProgress) ([]bool, error) {
	hidden := make([]bool, len(rows))
	if a.WatchStore == nil || len(rows) == 0 {
		return hidden, nil
	}
	aliases := make([][]string, len(rows))
	ids := make([]string, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for i := range rows {
		family := append([]string{rows[i].VirtualItemID}, a.privacyAliases(rows[i].VirtualItemID)...)
		aliases[i] = family
		for _, id := range family {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	preferences, err := a.WatchStore.GetItemPreferences(userID, ids)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		preference := mergeItemPreferences(aliases[i], preferences)
		hidden[i] = preference.known() && preference.HideFromResume
	}
	return hidden, nil
}

// enrichWatchItems fetches fresh metadata from upstream for a list of WatchProgress items,
// groups by server, batch-fetches via GET /Items?Ids=..., overlays local UserData.
// The overlay only serves ordering inside the handler; the response is rebuilt
// by sanitizeLocalResumeItems before it is written.
// When a recorded server is offline, items are remapped to an online OtherInstance via IDStore.
func (a *App) enrichWatchItems(r *http.Request, reqCtx *RequestContext, items []WatchProgress) []map[string]any {
	cfg := a.ConfigStore.Snapshot()

	// Group by server ID, remapping offline servers to online alternatives
	groups := map[string][]string{}
	for i := range items {
		serverID, originalID, ok := a.resolveWatchItemServer(reqCtx, &items[i])
		if !ok {
			continue // all instances offline
		}
		items[i].ServerID = serverID
		items[i].OriginalItemID = originalID
		groups[serverID] = append(groups[serverID], originalID)
	}

	fetched := a.fetchWatchMetadata(r, reqCtx, groups)

	// Build result in original order, overlay local UserData
	var result []map[string]any
	// One commit for the whole resume page instead of one per rewritten item.
	batch := a.IDStore.beginWriteBatch()
	for _, wp := range items {
		metadata, ok := fetched[watchMetadataKey{wp.ServerID, wp.OriginalItemID}]
		if !ok {
			continue
		}
		item := deepCloneMap(metadata)
		// Rewrite upstream IDs to virtual
		rewriteResponseIDsInto(item, wp.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r), batch)
		// Overlay local UserData
		ud, _ := item["UserData"].(map[string]any)
		if ud == nil {
			ud = map[string]any{}
		}
		ud["PlaybackPositionTicks"] = wp.PositionTicks
		ud["Played"] = wp.Played
		ud["IsFavorite"] = wp.IsFavorite
		item["UserData"] = ud
		result = append(result, item)
	}
	// Commit before the caller can send this page: the IDs in it stay durable
	// even though the rows were written once for the whole list.
	batch.commit()
	return result
}

// resolveWatchItemServer returns the serverID and originalItemID to use for
// fetching metadata. A recorded server that is offline or has aggregation
// paused is skipped, and the item is remapped to an enabled, online, permitted
// copy via IDStore.
func (a *App) resolveWatchItemServer(reqCtx *RequestContext, wp *WatchProgress) (serverID string, originalItemID string, ok bool) {
	client := a.Upstream.ClientByID(wp.ServerID)
	if client != nil && client.IsOnline() && a.canUseAggregatedServer(reqCtx, wp.ServerID) {
		return wp.ServerID, wp.OriginalItemID, true
	}
	resolved := a.IDStore.ResolveVirtualID(wp.VirtualItemID)
	if resolved == nil {
		return "", "", false
	}
	// Try IDStore primary (may differ from wp.ServerID if mapping was updated)
	if resolved.ServerID != wp.ServerID {
		alt := a.Upstream.ClientByID(resolved.ServerID)
		if alt != nil && alt.IsOnline() && a.canUseAggregatedServer(reqCtx, resolved.ServerID) {
			return resolved.ServerID, resolved.OriginalID, true
		}
	}
	// Try OtherInstances
	for _, other := range resolved.OtherInstances {
		alt := a.Upstream.ClientByID(other.ServerID)
		if alt != nil && alt.IsOnline() && a.canUseAggregatedServer(reqCtx, other.ServerID) {
			return other.ServerID, other.OriginalID, true
		}
	}
	return "", "", false
}

// joinComma joins strings with commas.
func joinComma(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	result := ss[0]
	for _, s := range ss[1:] {
		result += "," + s
	}
	return result
}

// queryInt extracts an integer from a url.Values query parameter.
func queryInt(values url.Values, key string) (int, bool) {
	s := strings.TrimSpace(queryValue(values, key))
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}
