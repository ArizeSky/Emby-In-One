package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type indexedItem struct {
	Item     map[string]any
	ServerID string
	SortA    int
	SortB    int
	// siblings are the merged copies whose metadata was not chosen.
	siblings []showCopy
}

type showCopy struct {
	item     map[string]any
	serverID string
}

// addShowCopy merges another copy of the same season or episode. The one with
// the better metadata is displayed; the other is kept for its images.
func (e *indexedItem) addShowCopy(item map[string]any, serverID string, cfg Config) {
	other := showCopy{item, serverID}
	if isBetterMetadata(e.Item, e.ServerID, item, serverID, cfg) {
		other = showCopy{e.Item, e.ServerID}
		e.Item, e.ServerID = item, serverID
	}
	e.siblings = append(e.siblings, other)
}

// borrowMissingImages fills images the displayed copy lacks from its siblings.
// Call it after recordShowDisplaySource, which assigns every image already in
// the item to the displayed copy.
func (e *indexedItem) borrowMissingImages(virtualID string, batch *idWriteBatch) {
	for _, sibling := range e.siblings {
		originalID, _ := sibling.item["_originalId"].(string)
		for _, image := range fillMissingImages(e.Item, sibling.item) {
			batch.SetImageSource(virtualID, image.imageType, image.tag, sibling.serverID, originalID)
		}
	}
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
	mux.HandleFunc("GET /Shows/Upcoming", gzipResponse(a.withContext(a.requireAuth(a.handleShowsUpcoming))))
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

type libraryFanOut struct {
	incomplete atomic.Bool
	windowed   bool
}

func newLibraryFanOut(r *http.Request) *libraryFanOut {
	query := r.URL.Query()
	return &libraryFanOut{windowed: queryKey(query, "Limit") != "" || queryKey(query, "StartIndex") != ""}
}

func (f *libraryFanOut) items(payload any, err error, hints bool) []map[string]any {
	if err != nil {
		f.incomplete.Store(true)
		return nil
	}
	raw, ok := payload.([]any)
	block, object := payload.(map[string]any)
	if object {
		raw, ok = block["Items"].([]any)
		if !ok {
			raw, ok = block["items"].([]any)
		}
		if hints {
			if values, found := block["SearchHints"].([]any); found && (len(values) > 0 || !ok) {
				raw, ok = values, true
			}
		}
	}
	items := asItems(raw)
	if !ok || len(items) != len(raw) || incompleteItemWindow(block, len(items), f.windowed) {
		f.incomplete.Store(true)
	}
	return items
}

// Write the header only after all workers have returned.
func (f *libraryFanOut) finish(w http.ResponseWriter, r, fanOutR *http.Request) bool {
	if requestAbandoned(r.Context()) {
		return false
	}
	if f.incomplete.Load() || fanOutR.Context().Err() == context.DeadlineExceeded {
		markIncompleteResultsHeader(w)
	}
	return true
}

// LibraryOptions can contain path-bearing objects inside nested arrays.
func stripLibraryPaths(node any) {
	switch v := node.(type) {
	case []any:
		for _, child := range v {
			stripLibraryPaths(child)
		}
	case map[string]any:
		for key, child := range v {
			switch strings.ToLower(key) {
			case "path", "locations", "pathinfos", "networkpath":
				delete(v, key)
			default:
				stripLibraryPaths(child)
			}
		}
	}
}

func (a *App) handleLibraryNamedArray(w http.ResponseWriter, r *http.Request, upstreamPath string) {
	reqCtx := requestContextFrom(r.Context())
	defer a.retryForbiddenOnActivity(reqCtx)
	onlineClients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	fan := newLibraryFanOut(r)
	fanOutR, cancel := a.fanOutRequest(r)
	defer cancel()
	multiSource := len(onlineClients) > 1
	hidden := a.hiddenLibrariesFor(reqCtx)
	batch := a.IDStore.beginWriteBatch()
	clientUserID := a.clientFacingUserIDFor(r)

	groups := fanOutClients(fanOutR.Context(), a, onlineClients, func(c *UpstreamClient) []map[string]any {
		payload, err := c.getListJSON(fanOutR.Context(), reqCtx, a.Identity, upstreamPath, cloneValues(r.URL.Query()))
		items := fan.items(payload, err, false)
		items = filterHiddenLibraryItems(items, c.ID, hidden)
		for _, item := range items {
			if isUserRestricted(r) {
				stripLibraryPaths(item)
			}
			rewriteResponseIDsInto(item, c.ID, a.IDStore, cfg.Server.ID, clientUserID, batch)
			a.filterListVersions(r, item)
			if multiSource {
				if name, _ := item["Name"].(string); name != "" {
					item["Name"] = name + " (" + c.Name + ")"
				}
			}
		}
		return items
	})
	if !fan.finish(w, r, fanOutR) {
		return
	}
	if !a.pagePersistenceOK(w, batch.commit()) {
		return
	}
	writeJSON(w, http.StatusOK, flattenItems(groups))
}

func (a *App) handleLibraryMediaFolders(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	defer a.retryForbiddenOnActivity(reqCtx)
	clients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	fan := newLibraryFanOut(r)
	fanOutR, cancel := a.fanOutRequest(r)
	defer cancel()
	hidden := a.hiddenLibrariesFor(reqCtx)
	batch := a.IDStore.beginWriteBatch()
	clientUserID := a.clientFacingUserIDFor(r)

	groups := fanOutClients(fanOutR.Context(), a, clients, func(c *UpstreamClient) []map[string]any {
		payload, err := c.getListJSON(fanOutR.Context(), reqCtx, a.Identity, "/Library/MediaFolders", cloneValues(r.URL.Query()))
		items := fan.items(payload, err, false)
		items = filterHiddenLibraryItems(items, c.ID, hidden)
		for _, item := range items {
			if isUserRestricted(r) {
				stripLibraryPaths(item)
			}
			rewriteResponseIDsInto(item, c.ID, a.IDStore, cfg.Server.ID, clientUserID, batch)
			a.filterListVersions(r, item)
		}
		return items
	})
	if !fan.finish(w, r, fanOutR) {
		return
	}
	if !a.pagePersistenceOK(w, batch.commit()) {
		return
	}
	results := flattenItems(groups)
	a.writeItemsResponse(w, map[string]any{"Items": toAnySlice(results), "TotalRecordCount": len(results), "StartIndex": 0}, incompleteResultsMarked(w))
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
	merged := map[int]*indexedItem{}
	unknown := []indexedItem{}
	identities := map[int]string{}
	pages, availability := a.collectShowPages(r, instances, "Seasons", r.URL.Query())
	for _, page := range pages {
		inst, rows := page.instance, page.rows
		a.registerSeasonIdentities(rows, inst.ServerID, identities, batch)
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
				season["_originalId"], _ = season["Id"].(string)
				season["Id"] = virtualID
				existing.addShowCopy(season, inst.ServerID, cfg)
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
		merged[idx].borrowMissingImages(preservedID, batch)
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
	if seriesResolution.showListIncomplete() {
		availability.incomplete = true
	}
	availability.persistErr = batch.commit()
	return items, availability
}

func (a *App) handleShowsEpisodes(w http.ResponseWriter, r *http.Request) {
	a.serveShowBrowse(w, r, a.collectShowEpisodes)
}

func (a *App) collectShowEpisodesFor(r *http.Request, resolved *routeResolution) ([]map[string]any, showListAvailability) {
	reqCtx := requestContextFrom(r.Context())
	// Complete the route series' identity before the candidate server set is
	// collected: a copy only provider ids reveal would otherwise be missing from
	// the episode merge (design §3.1).
	seriesResolution := a.ensureSeriesRouteIdentity(r.Context(), reqCtx, r.PathValue("seriesId"), requestCatalogBudget(reqCtx))
	if refreshed, status := a.resolveRouteForRequest(reqCtx, r.PathValue("seriesId")); status == 0 {
		resolved = refreshed
	}
	instances := a.collectAllowedInstances(reqCtx, resolved)
	cfg := a.ConfigStore.Snapshot()
	// Repair conflicting mappings before the list batch chooses display sources.
	batch := a.IDStore.beginWriteBatch()
	merged := map[*showIdentityGroup]int{}
	var entries []indexedItem
	var unkeyed []indexedItem
	query := r.URL.Query()
	fields := splitQueryList(strings.Join(query[queryKey(query, "Fields")], ","))
	if !containsString(fields, "ProviderIds") {
		setQueryValue(query, "Fields", strings.Join(append(fields, "ProviderIds"), ","))
	}
	pages, availability := a.collectShowPages(r, instances, "Episodes", query)
	availability.routeIsSeries = seriesResolution.ParentFactsComplete
	availability.incomplete = availability.incomplete || seriesResolution.showListIncomplete()
	byID := a.registerEpisodePages(pages, batch, &availability)
	if availability.persistErr != nil {
		return nil, availability
	}
	for _, page := range pages {
		inst, rows := page.instance, page.rows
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
			originalID := itemID(episode)
			group := byID[AdditionalInstance{originalID, inst.ServerID}]
			if group == nil {
				continue
			}
			// Metadata can come from a differently numbered copy.
			seasonNum, episodeNum = group.coordinate.season, group.coordinate.number
			episode["ParentIndexNumber"], episode["IndexNumber"] = seasonNum, episodeNum
			episode["_originalId"] = originalID
			episode["Id"] = group.virtualID
			if index, found := merged[group]; found {
				entries[index].addShowCopy(episode, inst.ServerID, cfg)
				continue
			}
			merged[group] = len(entries)
			entries = append(entries, indexedItem{Item: episode, ServerID: inst.ServerID, SortA: seasonNum, SortB: episodeNum})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].SortA != entries[j].SortA {
			return entries[i].SortA < entries[j].SortA
		}
		return entries[i].SortB < entries[j].SortB
	})
	items := make([]map[string]any, 0, len(entries)+len(unkeyed))
	emitted := make(map[string]bool, len(entries)+len(unkeyed))
	for _, entry := range append(entries, unkeyed...) {
		preservedID, _ := entry.Item["Id"].(string)
		if emitted[preservedID] {
			availability.incomplete = true
			continue
		}
		emitted[preservedID] = true
		a.recordShowDisplaySource(entry.Item, preservedID, entry.ServerID, batch)
		entry.borrowMissingImages(preservedID, batch)
		delete(entry.Item, "_originalId")
		delete(entry.Item, "Id")
		rewriteResponseIDsInto(entry.Item, entry.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r), batch)
		entry.Item["Id"] = preservedID
		items = append(items, entry.Item)
	}
	availability.persistErr = batch.commit()
	return items, availability
}

func (a *App) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	defer a.retryForbiddenOnActivity(reqCtx)
	clients := a.allowedClients(reqCtx)
	fan := newLibraryFanOut(r)
	fan.incomplete.Store(a.filterResultPartial(reqCtx, r.URL.Query(), requestFilterKey))
	fanOutR, cancel := a.fanOutRequest(r)
	defer cancel()

	// A failed client returns nil so its group is simply absent from the merge.
	perClient := fanOutClients(fanOutR.Context(), a, clients, func(c *UpstreamClient) *upstreamItemsResult {
		query := cloneValues(r.URL.Query())
		query.Set("UserId", c.clientUserID())
		if !translateRequestFilters(query, c.ID, a.IDStore) {
			return nil
		}
		payload, err := c.getListJSON(fanOutR.Context(), reqCtx, a.Identity, "/Search/Hints", query)
		items := fan.items(payload, err, true)
		if items == nil {
			return nil
		}
		return &upstreamItemsResult{ServerID: c.ID, Items: items}
	})

	if !fan.finish(w, r, fanOutR) {
		return
	}
	collected := make([]upstreamItemsResult, 0, len(perClient))
	for _, result := range perClient {
		if result != nil {
			collected = append(collected, *result)
		}
	}
	collected = a.parentalVisibleResults(r, collected)
	batch := a.IDStore.beginWriteBatch()
	merged := a.mergeRoundRobinItemsInto(collected, a.clientFacingUserIDFor(r), mergeOptions{}, batch)
	if !a.pagePersistenceOK(w, batch.commit()) {
		return
	}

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

func (a *App) handleItemImage(w http.ResponseWriter, r *http.Request) {
	if !validImagePath(r) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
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
	tag := r.URL.Query().Get("tag")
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
			imageQuery.Del("tag")
		} else {
			transport = conditional
		}
		if authenticated && r.Method == http.MethodGet && len(conditional) == 0 && a.directImageEligible(r, client) {
			if a.serveDirectImage(w, r, client, itemID, imagePath, imageQuery) {
				return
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
			if status, ok := preparationErrorStatus(err); ok && status == http.StatusBadRequest {
				writePreparationError(w, err)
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
		imageHop := withOutboundStyle(r.Context(), &outboundStyle{kind: outboundImage, issued: true})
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
			followed, ferr := client.fetchRedirectTargetMethod(imageHop, reqCtx, method, abs.String(), snapshot, transport)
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
	forwarded := []string{"Content-Type", "Content-Length", "Content-Range", "Content-Encoding"}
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
