package backend

// Local container browsing: the read side of proxy-local playlists and
// collections.
//
// A local container has no physical upstream counterpart, so a directory/items
// read is answered in four steps:
//
//  1. take one consistent snapshot of the list row, its members and its revision;
//  2. resolve every member's current grant, availability and parental decision,
//     then drop what this user may not see and deduplicate collection aliases;
//  3. freeze that visible member set as a browse round bound to the list revision,
//     so a client paging through it never sees members move under it;
//  4. hydrate only the requested page from each member's current copy, marking the
//     response incomplete when a member exists but cannot be read right now.
//
// The container ID itself never reaches an upstream: validation, paging, cache
// rounds and detail reads are all local.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// localContainerHydrateConcurrency bounds how many member detail reads one page
// issues at a time. A page is small, and a single slow upstream must not hold the
// whole response for the sum of every member's timeout.
const localContainerHydrateConcurrency = 4

// Canonical round paths for the ID-in-query forms. The container-scoped routes
// pass their real path (it names the container), so two containers of one user can
// never share an implicit round.
const (
	localContainerItemsPath     = "/Items"
	localContainerUserItemsPath = "/Users/{user}/Items"
)

// localContainerMember is one member the requesting user may currently see.
// EntryID is the PlaylistItemId; VirtualID is the identity all existing item
// routes already resolve and authorize. ServerID/OriginalID name the physical copy
// the freeze-time visibility decision was made against, so a continuation page can
// tell "still the validated copy" from "a new copy took over after failover".
type localContainerMember struct {
	EntryID    string
	VirtualID  string
	ServerID   string
	OriginalID string
}

// localContainerVisibleTo reports whether reqCtx may read the container at all.
// Personal playlists are owner-only; shared collections are readable by every
// authenticated local account and filtered member by member.
func (a *App) localContainerVisibleTo(reqCtx *RequestContext, container *localMediaList) bool {
	if container == nil || reqCtx == nil || reqCtx.ProxyUser == nil {
		return false
	}
	if container.Kind == localMediaListKindCollection {
		return true
	}
	return container.OwnerID != "" && container.OwnerID == reqCtx.ProxyUser.UserID
}

// localListAliasFamilyKey is the stable identity of one logical media item: the
// sorted verified alias family. Collections use it to deduplicate members that
// arrived as two virtual IDs of the same item; an unaliased ID is its own key.
func (a *App) localListAliasFamilyKey(virtualID string) string {
	virtualID = strings.TrimSpace(virtualID)
	if virtualID == "" {
		return ""
	}
	if a.IDStore == nil {
		return virtualID
	}
	aliases := a.IDStore.AliasVirtualIDs(virtualID)
	if len(aliases) == 0 {
		return virtualID
	}
	sorted := append([]string(nil), aliases...)
	sort.Strings(sorted)
	return strings.Join(sorted, "\x00")
}

// visibleLocalContainerMembers resolves the current visibility of every member.
// The returned incomplete flag means "an existing member could not be confirmed
// visible right now" (its only copies are offline, or a parental decision could
// not be read); the response then carries the existing incomplete-results marker
// and its count stays a lower bound.
func (a *App) visibleLocalContainerMembers(r *http.Request, snapshot *localMediaListSnapshot, dedupe bool) ([]localContainerMember, bool) {
	if snapshot == nil {
		return nil, false
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return nil, false
	}
	members := make([]localContainerMember, 0, len(snapshot.Entries))
	seenFamilies := make(map[string]bool, len(snapshot.Entries))
	incomplete := false
	for _, entry := range snapshot.Entries {
		virtualID := strings.TrimSpace(entry.ItemVirtualID)
		if virtualID == "" {
			continue
		}
		resolved, status := a.resolveRouteForRequest(reqCtx, virtualID)
		if status != 0 || resolved == nil {
			// A member on a server this account lost access to is simply absent;
			// only "the only copies are temporarily offline" makes the page a
			// confirmed partial result. Unknown IDs (a removed upstream whose
			// cleanup has not converged yet) are absent rather than counted.
			if status == http.StatusServiceUnavailable {
				incomplete = true
			}
			continue
		}
		allowed, confirmed := a.checkInstanceParentalAccess(r, resolved.Client, resolved.OriginalID)
		if !allowed {
			if !confirmed {
				incomplete = true
			}
			continue
		}
		if dedupe {
			key := a.localListAliasFamilyKey(virtualID)
			if key != "" && seenFamilies[key] {
				continue
			}
			if key != "" {
				seenFamilies[key] = true
			}
		}
		members = append(members, localContainerMember{
			EntryID:    entry.ID,
			VirtualID:  virtualID,
			ServerID:   resolved.ServerID,
			OriginalID: resolved.OriginalID,
		})
	}
	return members, incomplete
}

// localContainerStub is the frozen member record a round stores: the virtual ID,
// the occurrence ID and the physical copy the freeze-time decision was made
// against. The upstream copy is re-resolved when the page is hydrated, so a later
// failover is picked up without changing membership; the stored copy identity is
// what tells the hydrate stage whether that failover actually changed the copy.
func localContainerStub(member localContainerMember, kind string) map[string]any {
	stub := map[string]any{"Id": member.VirtualID}
	if kind == localMediaListKindPlaylist && member.EntryID != "" {
		stub["PlaylistItemId"] = member.EntryID
	}
	// The physical copy the freeze decision was made against. These keys never
	// reach the client: the page hydration builds every visible DTO from the
	// upstream payload (or from localContainerStubItem, which copies only the
	// public fields), so they are internal round state only.
	if member.ServerID != "" && member.OriginalID != "" {
		stub["EioFreezeServerId"] = member.ServerID
		stub["EioFreezeItemId"] = member.OriginalID
	}
	return stub
}

// localContainerBrowseRequest binds a browse round to the request identity, the
// current policy/content view and the container revision. A membership change
// changes the revision and therefore invalidates every round frozen before it.
func (a *App) localContainerBrowseRequest(reqCtx *RequestContext, path string, query url.Values, snapshot *localMediaListSnapshot) catalogBrowseRequest {
	request := a.catalogBrowseRequest(reqCtx, path, query, nil)
	if snapshot != nil {
		request.View = request.View + "|local-list:" + snapshot.List.ID + ":" + strconv.FormatInt(snapshot.List.Revision, 10)
	}
	return request
}

// serveLocalMediaContainerItems answers one page of a local container:
// GET /Playlists/{id}/Items, GET /Items?ParentId={container},
// GET /Users/{userId}/Items?ParentId={container}.
func (a *App) serveLocalMediaContainerItems(w http.ResponseWriter, r *http.Request, container *localMediaList, path string, query url.Values, roundID string, start, limit int) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return
	}
	// Read the authoritative row again: the caller may have seen a cached
	// container, and the list may have been deleted or re-owned in between.
	snapshot, err := a.LocalMediaLists.Get(container.ID)
	if err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	if snapshot.List.Kind != container.Kind || !a.localContainerVisibleTo(reqCtx, &snapshot.List) {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	request := a.localContainerBrowseRequest(reqCtx, path, query, snapshot)

	if roundID != "" {
		view, status := a.catalogBrowse.Lookup(roundID, request, start, limit)
		if status != catalogBrowseOK {
			writeCatalogBrowseError(w, status)
			return
		}
		a.writeLocalContainerPage(w, r, snapshot.List, view)
		return
	}
	// A non-zero offset continues the active implicit round, exactly like the
	// catalog listings; without one the members moved and the client must
	// restart from the first page instead of receiving a fresh window.
	if start > 0 {
		view, status := a.catalogBrowse.LookupImplicit(request, start, limit)
		if status != catalogBrowseOK {
			writeCatalogBrowseError(w, status)
			return
		}
		a.writeLocalContainerPage(w, r, snapshot.List, view)
		return
	}

	// Local containers follow the same new-round contract as catalog listings:
	// equivalent concurrent first pages merge into one build, builds are capped
	// and a bounded wait answers the retryable busy refusal instead of an
	// unbounded queue (review C-03 local-list remainder).
	buildKey := catalogBrowseBuildKey(request)
	flight, complete, leader, refused := a.catalogBrowse.beginBuild(r.Context(), buildKey)
	if refused {
		a.writeCatalogBrowseBusy(w, "slot-refused")
		return
	}
	if !leader {
		position, built := a.catalogBrowse.awaitBuild(r.Context(), flight)
		if !built {
			a.writeCatalogBrowseBusy(w, "follower-failed")
			return
		}
		view, status := a.catalogBrowse.Lookup(position, request, start, limit)
		if status != catalogBrowseOK {
			writeCatalogBrowseError(w, status)
			return
		}
		a.writeLocalContainerPage(w, r, snapshot.List, view)
		return
	}
	defer complete("")
	var round *catalogBrowseSnapshot
	for attempt := 0; attempt < 2; attempt++ {
		request.recordBuildAliasGeneration()
		members, incomplete := a.visibleLocalContainerMembers(r, snapshot, snapshot.List.Kind == localMediaListKindCollection)
		stubs := make([]map[string]any, 0, len(members))
		for _, member := range members {
			stubs = append(stubs, localContainerStub(member, snapshot.List.Kind))
		}
		round, err = a.catalogBrowse.Put(request, stubs, incomplete, "")
		if err != errCatalogBrowseBuildChanged || r.Context().Err() != nil {
			break
		}
	}
	if err != nil {
		complete("")
		if err == errCatalogBrowseBuildChanged {
			a.writeCatalogBrowseBusy(w, "build-changed")
			return
		}
		if a.Logger != nil && a.noticeThrottle.allow("local-list-browse-capacity") {
			a.Logger.Warnf("local-list-browse-capacity: no frozen round could be stored; clients will retry (stats: %+v)", a.catalogBrowse.Stats())
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"kind":            "local-media-list-browse-capacity",
			"message":         "当前列表无法建立固定浏览轮次，请稍后重试",
			"retryable":       true,
			"restartRequired": false,
		})
		return
	}
	complete(round.id)
	view, status := a.catalogBrowse.Lookup(round.id, request, start, limit)
	if status != catalogBrowseOK {
		writeCatalogBrowseError(w, status)
		return
	}
	a.writeLocalContainerPage(w, r, snapshot.List, view)
}

// writeLocalContainerPage hydrates the frozen page, rebuilds the requesting
// user's local state and writes the QueryResult.
func (a *App) writeLocalContainerPage(w http.ResponseWriter, r *http.Request, list localMediaList, view catalogBrowseView) {
	items, hydrateIncomplete := a.hydrateLocalContainerPage(r, list.Kind, view.Items)
	if err := a.sanitizeResponseUserDataItems(r, items); err != nil {
		a.writeLocalWatchReadError(w, err)
		return
	}
	a.sanitizeRestrictedItemMedia(r, items)
	if !a.persistPageOrUnavailable(w, items) {
		return
	}
	view.Items = items
	payload := writeCatalogBrowsePage(w, view)
	if hydrateIncomplete && !view.Incomplete {
		markIncompleteResults(w, payload)
	}
	writeJSON(w, http.StatusOK, payload)
}

// localContainerStubItem is the fallback DTO for a member whose current copy
// cannot answer a detail read: the identity stays playable and the page keeps its
// positions, and the response is marked partial instead of pretending the item
// is gone.
func localContainerStubItem(stub map[string]any, kind, proxyServerID string) map[string]any {
	item := map[string]any{}
	if id, _ := stub["Id"].(string); id != "" {
		item["Id"] = id
	}
	if kind == localMediaListKindPlaylist {
		if entryID, _ := stub["PlaylistItemId"].(string); entryID != "" {
			item["PlaylistItemId"] = entryID
		}
	}
	if proxyServerID != "" {
		item["ServerId"] = proxyServerID
	}
	return item
}

// hydrateLocalContainerPage turns the frozen stubs of one page into item DTOs
// from their current copies. Details are fetched concurrently under the existing
// global request timeout; a failed member becomes its stub plus an incomplete
// marker rather than vanishing from the page and shifting the count.
//
// A frozen round stores the member identity plus the physical copy whose visibility
// was validated when the round was built. A continuation page resolves the member
// again; when a different copy took over (the validated one went offline, an alias
// changed, ...), that new copy is re-checked with the same access and parental
// helpers before its DTO is released: a round frozen while an allowed copy was
// online must not hand out a restricted copy that failed over. A member whose
// selected copy fails the check is omitted and the page is marked incomplete,
// because the frozen total was counted with the old copy and is now a lower bound
// (the existing filter/incomplete contract).
func (a *App) hydrateLocalContainerPage(r *http.Request, kind string, stubs []map[string]any) ([]map[string]any, bool) {
	items := make([]map[string]any, len(stubs))
	if len(stubs) == 0 {
		return items, false
	}
	reqCtx := requestContextFrom(r.Context())
	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), globalTimeout)
	defer cancel()

	incomplete := make([]bool, len(stubs))
	dropped := make([]bool, len(stubs))
	for index := range stubs {
		items[index] = localContainerStubItem(stubs[index], kind, cfg.Server.ID)
	}
	var waitGroup sync.WaitGroup
	sem := make(chan struct{}, localContainerHydrateConcurrency)
	for index := range stubs {
		stub := stubs[index]
		virtualID, _ := stub["Id"].(string)
		entryID, _ := stub["PlaylistItemId"].(string)
		if virtualID == "" {
			continue
		}
		freezeServerID, _ := stub["EioFreezeServerId"].(string)
		freezeItemID, _ := stub["EioFreezeItemId"].(string)
		waitGroup.Add(1)
		go func(index int, virtualID, entryID, freezeServerID, freezeItemID string) {
			defer waitGroup.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				incomplete[index] = true
				return
			}
			if ctx.Err() != nil {
				incomplete[index] = true
				return
			}
			resolved, status := a.resolveRouteForRequest(reqCtx, virtualID)
			if status != 0 || resolved == nil {
				incomplete[index] = true
				return
			}
			// 冻结轮次只记录成员身份与当时校验过的物理副本；续页重新解析后如果换到了
			// 另一份副本（掉线切换、别名变化），必须用同一套访问/家长 helper 复核新副本。
			// 同一份已校验副本不再重复校验：轮次的 policy/view 摘要已经保证权限与查看
			// 身份没有变化。复核不通过时剔除该成员并标 incomplete（冻结总数按旧副本计
			// 算，现在是下界），不把受限副本的 DTO 泄漏给客户端。
			if freezeServerID == "" || freezeItemID == "" ||
				freezeServerID != resolved.ServerID || freezeItemID != resolved.OriginalID {
				if allowed, _ := a.checkInstanceParentalAccess(r.WithContext(ctx), resolved.Client, resolved.OriginalID); !allowed {
					dropped[index] = true
					incomplete[index] = true
					return
				}
			}
			payload, err := resolved.Client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet,
				"/Users/"+resolved.Client.clientUserID()+"/Items/"+resolved.OriginalID,
				localContainerMemberDetailQuery(r, resolved.Client), nil)
			if err != nil {
				incomplete[index] = true
				return
			}
			item, ok := payload.(map[string]any)
			if !ok {
				incomplete[index] = true
				return
			}
			item = cloneCatalogRawMap(item)
			rewriteResponseIDs(item, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
			item["Id"] = virtualID
			if kind == localMediaListKindPlaylist {
				if entryID != "" {
					item["PlaylistItemId"] = entryID
				}
			} else {
				delete(item, "PlaylistItemId")
			}
			items[index] = item
		}(index, virtualID, entryID, freezeServerID, freezeItemID)
	}
	waitGroup.Wait()
	partial := false
	kept := make([]map[string]any, 0, len(items))
	for index := range items {
		if incomplete[index] {
			partial = true
		}
		if dropped[index] {
			continue
		}
		kept = append(kept, items[index])
	}
	return kept, partial
}

// localContainerMemberDetailQuery is the upstream read used to hydrate one
// member: the requesting client's field/image choices are forwarded, the account
// identity is the upstream login, and the local UserData overlay rebuilds the
// personal block afterwards.
func localContainerMemberDetailQuery(r *http.Request, client *UpstreamClient) url.Values {
	query := url.Values{}
	query.Set("UserId", client.clientUserID())
	source := r.URL.Query()
	for _, key := range []string{"Fields", "EnableImages", "EnableUserData", "ImageTypeLimit", "EnableImageTypes"} {
		if value := firstQueryValue(source, key); value != "" {
			setQueryValue(query, key, value)
		}
	}
	if queryValue(query, "EnableUserData") == "" {
		query.Set("EnableUserData", "true")
	}
	return query
}

// localContainerImageItemID maps a container image request to the member whose
// image is the container cover: the first member this user may see. A cover must
// never be read from another user's private member or from an item this user's
// parental policy hides. It writes the not-found response itself.
func (a *App) localContainerImageItemID(w http.ResponseWriter, r *http.Request, container *localMediaList) (string, bool) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || a.LocalMediaLists == nil || !a.localContainerVisibleTo(reqCtx, container) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		return "", false
	}
	snapshot, err := a.LocalMediaLists.Get(container.ID)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		return "", false
	}
	members, _ := a.visibleLocalContainerMembers(r, snapshot, snapshot.List.Kind == localMediaListKindCollection)
	if len(members) == 0 {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		return "", false
	}
	return members[0].VirtualID, true
}

// writeLocalMediaListsUnavailable is the stable 503 for a failed store init.
func writeLocalMediaListsUnavailable(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"message": "Local playlists and collections are unavailable",
	})
}

// writeLocalMediaListStoreError maps a store error onto the wire contract:
// private containers are indistinguishable from unknown ones (404), a stale
// revision is the documented retryable 409, and an unexpected SQLite failure is a
// local server error rather than a client error.
func (a *App) writeLocalMediaListStoreError(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		return
	case errors.Is(err, ErrLocalMediaListUnavailable):
		writeLocalMediaListsUnavailable(w)
	case errors.Is(err, ErrLocalMediaListNotFound):
		a.writeRouteAccessError(w, http.StatusNotFound)
	case errors.Is(err, ErrLocalMediaListConflict):
		writeJSON(w, http.StatusConflict, map[string]any{
			"kind":            "local-media-list-revision-conflict",
			"message":         "列表已被修改，请刷新后重试",
			"retryable":       true,
			"restartRequired": false,
		})
	case errors.Is(err, ErrLocalMediaListInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"kind":    "local-media-list-invalid",
			"message": "列表请求无效",
		})
	default:
		if a.Logger != nil {
			a.Logger.Warnf("local media lists: store operation failed: %v", redactURLInError(err))
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"message": "Local playlists and collections are unavailable",
		})
	}
}
