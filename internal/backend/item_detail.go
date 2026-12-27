package backend

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// serveLocalMediaContainerDetail answers the detail route of a proxy-local
// playlist/collection. It must run before any physical item lookup: a local
// container ID belongs to this proxy and must never be resolved as (or rewritten
// into) an upstream item identity.
//
// The counts are the requesting user's visible member count, never the raw row
// count: the same container may hold items this account's grants or parental
// policy hide. The cover image tags come from the first member this user may
// actually see, so advertising a cover cannot disclose a hidden member.
func (a *App) serveLocalMediaContainerDetail(w http.ResponseWriter, r *http.Request, container *localMediaList) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || !a.localContainerVisibleTo(reqCtx, container) {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return
	}
	snapshot, err := a.LocalMediaLists.Get(container.ID)
	if err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	if snapshot.List.Kind != container.Kind {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	members, incomplete := a.visibleLocalContainerMembers(r, snapshot, snapshot.List.Kind == localMediaListKindCollection)
	cfg := a.ConfigStore.Snapshot()
	dto := map[string]any{
		"Id":                 snapshot.List.ID,
		"Name":               snapshot.List.Name,
		"Type":               localContainerItemType(snapshot.List.Kind),
		"ServerId":           cfg.Server.ID,
		"IsFolder":           true,
		"ChildCount":         len(members),
		"RecursiveItemCount": len(members),
		"UserData": map[string]any{
			"PlaybackPositionTicks": int64(0),
			"PlayCount":             int64(0),
			"IsFavorite":            false,
			"Played":                false,
			"PlayedPercentage":      int64(0),
		},
	}
	if created := localMediaListDateCreated(snapshot.List.CreatedAt); created != "" {
		dto["DateCreated"] = created
	}
	cover := map[string]any(nil)
	if len(members) > 0 {
		cover = a.addLocalContainerCoverTags(r, dto, members[0].VirtualID)
	}
	// A playlist created through the official client often carries no MediaType of
	// its own; Emby derives it from the items, so the cover member is used as the
	// same fact here and the card/detail agree on it.
	if snapshot.List.Kind == localMediaListKindPlaylist {
		if mediaType := localContainerPlaylistMediaType(snapshot.List.MediaType, cover); mediaType != "" {
			dto["MediaType"] = mediaType
		}
	}
	// The container's own watch state is local (normally absent): the same strict
	// privacy rebuild every other detail response uses applies here too.
	if !a.strictSanitizedUserData(w, r, snapshot.List.ID, dto) {
		return
	}
	if incomplete {
		markIncompleteResults(w, dto)
	}
	writeJSON(w, http.StatusOK, dto)
}

// localContainerPlaylistMediaType resolves the official Playlist.MediaType: the
// stored creation value wins, then the cover member's own media type/type. Emby's
// playlist DTOs carry "Video"/"Audio" and the official client creates playlists
// without sending a MediaType, so most playlists need the derived value.
func localContainerPlaylistMediaType(stored string, cover map[string]any) string {
	if stored != "" {
		return stored
	}
	if cover == nil {
		return ""
	}
	if mediaType, _ := cover["MediaType"].(string); mediaType != "" {
		return mediaType
	}
	switch itemText(cover, "Type") {
	case "Audio", "MusicAlbum":
		return "Audio"
	case "Movie", "Episode", "Video", "MusicVideo", "Trailer", "TvChannel", "Program":
		return "Video"
	}
	return ""
}

// localContainerItemType is the Emby BaseItemDto type of a local container.
func localContainerItemType(kind string) string {
	if kind == localMediaListKindCollection {
		return "BoxSet"
	}
	return "Playlist"
}

// addLocalContainerCoverTags copies the cover/image facts of the container's
// first visible member onto the container DTO and returns that member's detail, or
// nil when the read failed. A failed read only omits the tags; the client can still
// request the cover URL, which resolves the same member.
func (a *App) addLocalContainerCoverTags(r *http.Request, dto map[string]any, coverVirtualID string) map[string]any {
	reqCtx := requestContextFrom(r.Context())
	resolved, status := a.resolveRouteForRequest(reqCtx, coverVirtualID)
	if status != 0 || resolved == nil {
		return nil
	}
	query := url.Values{}
	query.Set("UserId", resolved.Client.clientUserID())
	payload, err := resolved.Client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet,
		"/Users/"+resolved.Client.clientUserID()+"/Items/"+resolved.OriginalID, query, nil)
	if err != nil {
		return nil
	}
	item, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range []string{"ImageTags", "BackdropImageTags", "PrimaryImageAspectRatio"} {
		if value, exists := item[key]; exists && value != nil {
			dto[key] = value
		}
	}
	return item
}

func (a *App) logDetailStage(r *http.Request, stage string, started time.Time) {
	if a.Logger != nil {
		a.Logger.Debugf("item_detail trace=%s stage=%s elapsed_ms=%d", playbackTraceID(r), stage, time.Since(started).Milliseconds())
	}
}

const waitAllSourcesParam = "EioWaitAllSources"

func itemDetailQuery(r *http.Request, client *UpstreamClient) url.Values {
	query := r.URL.Query()
	deleteQueryValues(query, waitAllSourcesParam)
	setQueryValue(query, "UserId", client.clientUserID())
	return query
}

type fetchedItemDetail struct {
	confirmedCopies      int
	inventoryMembers     []dedupFacts
	serverID, originalID string
	data                 map[string]any
	incomplete           bool
}

func (a *App) handleMergedItemDetail(w http.ResponseWriter, r *http.Request, instances []seriesInstance, primary *fetchedItemDetail) {
	defer a.logDetailStage(r, "merge", time.Now())
	// A local container never reaches the merged path (its route is intercepted
	// before resolution); keep the guard so the invariant survives future route
	// changes instead of trying to merge a proxy-local container as an item.
	if container, ok := a.localMediaContainer(r.PathValue("itemId")); ok {
		a.serveLocalMediaContainerDetail(w, r, container)
		return
	}
	var base map[string]any
	var baseServerID string
	allMediaSources := []map[string]any{}

	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}
	bgCtx, bgCancel := context.WithTimeout(r.Context(), globalTimeout)

	type instanceResult struct {
		index         int
		serverID      string
		data          map[string]any
		mediaSources  []map[string]any
		allowed       bool
		confirmed     bool
		persistFailed bool
	}
	resultCh := make(chan *instanceResult, len(instances))
	ordered := make([]*instanceResult, len(instances))
	var workers sync.WaitGroup
	defer func() { bgCancel(); workers.Wait() }()

	for index, inst := range instances {
		workers.Add(1)
		go func(index int, si seriesInstance) {
			defer workers.Done()
			// Per-instance parental gate BEFORE this copy contributes anything
			// to the response (plan §8.5): a denied instance's metadata and
			// MediaSources must not leak through an allowed sibling, and an
			// unconfirmable rating must not be released as unrated.
			allowed, confirmed := a.checkInstanceParentalAccess(r.WithContext(bgCtx), si.Client, si.OriginalID)
			if !allowed {
				resultCh <- &instanceResult{serverID: si.ServerID, allowed: false, confirmed: confirmed}
				return
			}
			var data map[string]any
			if primary != nil && primary.serverID == si.ServerID && primary.originalID == si.OriginalID {
				data = primary.data
			} else {
				payload, err := si.Client.RequestJSON(bgCtx, requestContextFrom(r.Context()), a.Identity, http.MethodGet,
					"/Users/"+si.Client.clientUserID()+"/Items/"+si.OriginalID, itemDetailQuery(r, si.Client), nil)
				a.noteItemDetailResult(si.ServerID, si.OriginalID, err)
				data, _ = payload.(map[string]any)
				if err != nil || data == nil {
					resultCh <- nil
					return
				}
			}
			if a.parentalSessionFor(r).restricted() {
				a.filterPlaybackVersions(r.WithContext(bgCtx), si.Client, si.OriginalID, "", data)
			}
			// One commit for this copy's relations and source IDs, before they are
			// handed to the response.
			batch := a.IDStore.beginWriteBatch()
			registerResponseRelations(data, si.ServerID, a.IDStore, batch)
			var mediaSources []map[string]any
			for _, raw := range asItems(map[string]any{"Items": data["MediaSources"]}) {
				ms := cloneCatalogRawMap(raw)
				if originalID, _ := ms["Id"].(string); originalID != "" {
					virtualSource := a.IDStore.virtualSourceID(originalID, si.OriginalID, si.ServerID, batch)
					ms["Id"] = virtualSource
					token := ""
					if rc := requestContextFrom(r.Context()); rc != nil {
						token = rc.ProxyToken
					}
					rewriteMediaSourceSubtitles(ms, si.OriginalID, r.PathValue("itemId"), originalID, virtualSource, token)
				}
				if client := a.Upstream.ClientByID(si.ServerID); client != nil {
					annotateMediaSource(ms, client)
				}
				mediaSources = append(mediaSources, ms)
			}
			if err := batch.commit(); err != nil {
				// The virtual source IDs and relations in this copy only exist in
				// memory after a failed commit; never hand them to the response.
				resultCh <- &instanceResult{index: index, serverID: si.ServerID, allowed: true, confirmed: true, persistFailed: true}
				return
			}
			resultCh <- &instanceResult{index: index, serverID: si.ServerID, data: data, mediaSources: mediaSources, allowed: true, confirmed: true}
		}(index, inst)
	}

	received := 0
	failed := 0
	persistFailed := 0
	denied := 0
	unconfirmed := 0

	var grace *time.Timer
	var graceC <-chan time.Time
	waitAll := queryValue(r.URL.Query(), waitAllSourcesParam) == "1"
	limit := len(instances)
	for received < limit {
		select {
		case res := <-resultCh:
			received++
			if res == nil {
				failed++
				continue
			}
			if res.persistFailed {
				persistFailed++
				failed++
				continue
			}
			if !res.allowed {
				if res.confirmed {
					denied++
				} else {
					unconfirmed++
				}
				continue
			}
			ordered[res.index] = res
			if grace == nil && !waitAll && cfg.Timeouts.MetadataGracePeriod > 0 && len(res.mediaSources) > 0 {
				grace = time.NewTimer(time.Duration(cfg.Timeouts.MetadataGracePeriod) * time.Millisecond)
				graceC = grace.C
			}
		case <-graceC:
			// If results were already queued when the timer fired, retain them.
			limit = received + len(resultCh)
			graceC = nil
		case <-bgCtx.Done():
			goto metadataDone
		}
	}
metadataDone:
	if grace != nil {
		grace.Stop()
	}
	bgCancel()
	// Keep version order stable across varying response times, including two
	// copies on the same server. Track indices always belong to their version.
	var aliases *idWriteBatch
	var baseIndex int
	accepted := make([]*instanceResult, 0, len(ordered))
	for _, res := range ordered {
		if res == nil {
			continue
		}
		if primary != nil && res.index >= primary.confirmedCopies {
			facts := dedupFactsOf(res.data)
			if !episodeGroupAccepts(primary.inventoryMembers, facts) {
				continue
			}
			primary.inventoryMembers = append(primary.inventoryMembers, facts)
			if aliases == nil {
				aliases = a.IDStore.beginWriteBatch()
			}
			if !aliases.AssociateAdditionalInstance(r.PathValue("itemId"), instances[res.index].OriginalID, res.serverID) {
				continue
			}
		}
		if base == nil || isBetterMetadata(base, baseServerID, res.data, res.serverID, cfg) {
			base, baseServerID, baseIndex = cloneCatalogRawMap(res.data), res.serverID, res.index
		}
		accepted = append(accepted, res)
		allMediaSources = append(allMediaSources, res.mediaSources...)
	}
	if aliases != nil && aliases.commit() != nil {
		writeDetailPersistenceFailure(w)
		return
	}
	if base == nil {
		// Local identity persistence failed and no copy could be returned.
		if persistFailed > 0 {
			writeDetailPersistenceFailure(w)
			return
		}
		// Every instance was either denied by policy or could not be checked.
		// A definite deny is a 403; only unconfirmable/unreachable metadata is
		// a 502 (plan §8.5).
		if denied == len(instances) && received == len(instances) {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Content restricted by parental rating"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed"})
		return
	}
	// The copy with the best text may lack a logo or another image that a sibling
	// has. Every accepted copy already passed this viewer's access checks.
	images := a.IDStore.beginWriteBatch()
	for _, res := range accepted {
		if res.index != baseIndex {
			for _, image := range fillMissingImages(base, res.data) {
				images.SetImageSource(r.PathValue("itemId"), image.imageType, image.tag, res.serverID, instances[res.index].OriginalID)
			}
		}
	}
	if err := images.commit(); err != nil && a.Logger != nil {
		// The hints are in memory already; losing them on disk only costs a retry.
		a.Logger.Warnf("item detail image sources not persisted: %v", err)
	}
	// Restrict a non-admin viewer's MediaSources: the file path and upstream
	// direct URLs are intentionally separate from the container/track data
	// the client needs to issue its own PlaybackInfo call.
	mediaSources := make([]any, 0, len(allMediaSources))
	for _, mediaSource := range privacyDetailMediaSources(r, allMediaSources, r.PathValue("itemId")) {
		mediaSources = append(mediaSources, mediaSource)
	}
	// delete-and-restore: prevent rewriteResponseIDs from double-wrapping
	// already-virtualised MediaSource IDs and creating orphan mappings
	delete(base, "MediaSources")
	if !a.rewriteDetailIDs(w, r, base, baseServerID, cfg.Server.ID) {
		return
	}
	base["Id"] = r.PathValue("itemId")
	base["MediaSources"] = mediaSources
	// The merged base still carries the winning copy's own upstream Path.
	privacyDetailItem(r, base, r.PathValue("itemId"))
	// 中文：资料链接由客户端展示但本代理不抓取，仍要按展示用途单独校验后再输出。
	// Display-only profile links are rendered by the client but never fetched by
	// this proxy: they still pass the public-profile response decision, so only a
	// clean public http(s) address on a non-private origin survives.
	a.sanitizeClientPublicProfileLinks(r, a.Upstream.ClientByID(baseServerID), base)
	base["EioIncompleteSources"] = (primary != nil && primary.incomplete) || received < len(instances) || failed > 0 || unconfirmed > 0
	// 与其他出口一致的严格契约：本地读取失败必须 502，不得退回共享态。
	if !a.strictSanitizedUserData(w, r, r.PathValue("itemId"), base) {
		return
	}
	// Each contributing instance was already checked with inheritance. Checking
	// the sparse response DTO again would discard that confirmed parent rating.
	writeJSON(w, http.StatusOK, base)
}

func writeDetailPersistenceFailure(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{"message": "Item identity could not be saved", "retryable": true})
}

func (a *App) rewriteDetailIDs(w http.ResponseWriter, r *http.Request, payload any, server, proxy string) bool {
	batch := a.IDStore.beginWriteBatch()
	rewriteResponseIDsInto(payload, server, a.IDStore, proxy, a.clientFacingUserIDFor(r), batch)
	if batch.commit() != nil {
		writeDetailPersistenceFailure(w)
		return false
	}
	return true
}
