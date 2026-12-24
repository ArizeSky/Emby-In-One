package backend

// Routes for proxy-local media lists (execution package H).
//
// Personal playlists follow the official Emby PlaylistService surface and are
// visible to their owner only. The read of a container's members is answered by
// local_media_list_browse.go; this file owns creation/mutation/removal and the
// AddToPlaylistInfo membership lookup. Administrator-managed shared collections
// live in local_media_collection_routes.go.
//
// Every write validates the members against the requester's current grants
// *before* the SQLite transaction, then commits against the list revision it
// validated. The transaction never calls IDStore, so no network or identity read
// happens while the database write lock is held.

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

// registerLocalMediaListRoutes wires the local Playlist surface. The GET
// two-segment pattern is a dispatcher instead of two literal patterns because
// "GET /Playlists/{id}/Items", "GET /Playlists/{id}/AddToPlaylistInfo" and
// "GET /Playlists/AddToPlaylistInfo/{itemId}" overlap on
// /Playlists/AddToPlaylistInfo/Items (and the literal forms conflict in net/http's
// ServeMux), so one wildcard handler resolves all three forms.
func (a *App) registerLocalMediaListRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /Playlists", a.withContext(a.requireAuth(a.handleLocalPlaylistCreate)))
	mux.HandleFunc("GET /Playlists/{id}", a.withContext(a.requireAuth(a.handleLocalPlaylistDetail)))
	mux.HandleFunc("DELETE /Playlists/{id}", a.withContext(a.requireAuth(a.handleLocalPlaylistDelete)))
	mux.HandleFunc("GET /Playlists/{first}/{second}", a.withContext(a.requireAuth(a.handleLocalPlaylistSubresource)))
	mux.HandleFunc("POST /Playlists/{id}/Items", a.withContext(a.requireAuth(a.handleLocalPlaylistAddItems)))
	mux.HandleFunc("DELETE /Playlists/{id}/Items", a.withContext(a.requireAuth(a.handleLocalPlaylistRemoveItems)))
	// The post-delete alias some clients use for a body-free DELETE.
	mux.HandleFunc("POST /Playlists/{id}/Items/Delete", a.withContext(a.requireAuth(a.handleLocalPlaylistRemoveItems)))
	mux.HandleFunc("POST /Playlists/{id}/Items/{entryId}/Move", a.withContext(a.requireAuth(a.handleLocalPlaylistMoveItem)))
	mux.HandleFunc("POST /Playlists/{id}/Items/{entryId}/Move/{newIndex}", a.withContext(a.requireAuth(a.handleLocalPlaylistMoveItem)))
	// The item-route deletion form: a local container must be deleted through this
	// proxy, not forwarded to an upstream as an unknown item id. Every non-local
	// item keeps the historical pass-through delete contract.
	mux.HandleFunc("DELETE /Items/{itemId}", a.withContext(a.requireAuth(a.handleLocalContainerItemDelete)))
	// Administrator-managed shared collections live in their own file but are
	// registered here, because routes.go wires this surface as one unit.
	a.registerLocalMediaCollectionRoutes(mux)
}

// ————— shared request helpers ————————————————

// localMediaListQueryIDs reads a comma-delimited ID list from the query. Keys
// are tried in order, which is how the post-delete alias accepts the same
// arguments as the DELETE form.
func localMediaListQueryIDs(query url.Values, keys ...string) []string {
	for _, key := range keys {
		raw := firstQueryValue(query, key)
		if raw == "" {
			continue
		}
		parts := strings.Split(raw, ",")
		ids := make([]string, 0, len(parts))
		for _, part := range parts {
			if id := strings.TrimSpace(part); id != "" {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			return ids
		}
	}
	return nil
}

// localListMemberAuthorized checks the account grant for at least one current
// copy of an item. It deliberately ignores the temporary online flag: an
// authorized item on an offline server is still valid membership data, and the
// member read stage reports the offline copy as an incomplete result.
func (a *App) localListMemberAuthorized(reqCtx *RequestContext, resolved *ResolvedID) bool {
	if a.IDStore == nil || resolved == nil {
		return false
	}
	instances := make([]AdditionalInstance, 0, len(resolved.OtherInstances)+1)
	instances = append(instances, AdditionalInstance{OriginalID: resolved.OriginalID, ServerID: resolved.ServerID})
	instances = append(instances, resolved.OtherInstances...)
	for _, instance := range instances {
		if a.canUseAggregatedServer(reqCtx, instance.ServerID) {
			return true
		}
	}
	return false
}

// validateLocalListMemberIDs is the pre-transaction permission check for a batch
// of member IDs. It refuses the whole batch on the first invalid member: a
// partially applied batch would make the client's subsequent view of the list
// depend on which entries happened to be valid. Forbidden and unknown members are
// reported distinctly; nesting a local container is always a client error.
func (a *App) validateLocalListMemberIDs(r *http.Request, rawIDs []string) ([]string, int, string) {
	if len(rawIDs) > localMediaListMaxMembersPerWrite {
		return nil, http.StatusBadRequest, "Too many members in one request"
	}
	if a.IDStore == nil {
		return nil, http.StatusServiceUnavailable, "Local playlists and collections are unavailable"
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return nil, http.StatusUnauthorized, "Authentication required"
	}
	validated := make([]string, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, http.StatusBadRequest, "Invalid item id"
		}
		// A local container may not be a member of another local container: the
		// member resolution path would recurse into a second local listing and
		// every read would fan out again.
		if a.localMediaContainerKnown(id) {
			return nil, http.StatusBadRequest, "Local playlists and collections cannot be nested"
		}
		resolved := a.IDStore.ResolveVirtualID(id)
		if resolved == nil {
			return nil, http.StatusBadRequest, "Unknown item id: " + id
		}
		if !a.localListMemberAuthorized(reqCtx, resolved) {
			return nil, http.StatusForbidden, "Access denied for item id: " + id
		}
		validated = append(validated, id)
	}
	return validated, 0, ""
}

// localMediaContainerKnown reports whether id names an existing local container.
func (a *App) localMediaContainerKnown(id string) bool {
	if a == nil || a.LocalMediaLists == nil || !isLocalMediaListContainerID(id) {
		return false
	}
	_, ok := a.LocalMediaLists.Container(id)
	return ok
}

// dedupeLocalCollectionMembers folds a requested batch into the collection's
// current member set by verified alias family: two virtual IDs of the same media
// item are one logical member. Identity is only ever the verified family, never a
// bare original-ID collision.
func (a *App) dedupeLocalCollectionMembers(existing []localMediaListEntry, requested []string) []string {
	present := make(map[string]bool, len(existing)+len(requested))
	for _, entry := range existing {
		if key := a.localListAliasFamilyKey(entry.ItemVirtualID); key != "" {
			present[key] = true
		}
	}
	filtered := make([]string, 0, len(requested))
	for _, id := range requested {
		key := a.localListAliasFamilyKey(id)
		if key == "" {
			key = id
		}
		if present[key] {
			continue
		}
		present[key] = true
		filtered = append(filtered, id)
	}
	return filtered
}

// localPlaylistSnapshotForRequest reads an owner-only playlist snapshot and has
// already written the error response on failure. Unknown and other-user IDs are
// both reported as 404 so a private container stays indistinguishable.
func (a *App) localPlaylistSnapshotForRequest(w http.ResponseWriter, r *http.Request, listID string) (*localMediaListSnapshot, bool) {
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return nil, false
	}
	snapshot, err := a.LocalMediaLists.Get(listID)
	if err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return nil, false
	}
	reqCtx := requestContextFrom(r.Context())
	if snapshot.List.Kind != localMediaListKindPlaylist || !a.localContainerVisibleTo(reqCtx, &snapshot.List) {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return nil, false
	}
	return snapshot, true
}

// localContainerKindForRoute resolves a container path ID of one expected kind.
func (a *App) localContainerKindForRoute(w http.ResponseWriter, id, kind string) (*localMediaList, bool) {
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return nil, false
	}
	container, ok := a.LocalMediaLists.Container(id)
	if !ok || container.Kind != kind {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return nil, false
	}
	return container, true
}

func localMediaListDateCreated(createdAtMillis int64) string {
	if createdAtMillis <= 0 {
		return ""
	}
	return time.UnixMilli(createdAtMillis).UTC().Format(embyDateTimeLayout)
}

// ————— playlist routes ————————————————

func (a *App) handleLocalPlaylistCreate(w http.ResponseWriter, r *http.Request) {
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		a.writeRouteAccessError(w, http.StatusUnauthorized)
		return
	}
	query := r.URL.Query()
	rawIDs := localMediaListQueryIDs(query, "Ids", "ids")
	validated, status, message := a.validateLocalListMemberIDs(r, rawIDs)
	if status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	list, err := a.LocalMediaLists.Create(localMediaListKindPlaylist, reqCtx.ProxyUser.UserID,
		firstQueryValue(query, "Name", "name"),
		firstQueryValue(query, "MediaType", "mediaType"),
		validated)
	if err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Id":             list.ID,
		"Name":           list.Name,
		"ItemAddedCount": len(validated),
	})
}

func (a *App) handleLocalPlaylistDetail(w http.ResponseWriter, r *http.Request) {
	container, ok := a.localContainerKindForRoute(w, r.PathValue("id"), localMediaListKindPlaylist)
	if !ok {
		return
	}
	a.serveLocalMediaContainerDetail(w, r, container)
}

// handleLocalPlaylistSubresource dispatches the two 3-segment GET read forms:
// {id}/Items (the official member listing), {id}/AddToPlaylistInfo (the official
// duplicate-warning lookup) and AddToPlaylistInfo/{itemId} (the reverse
// member-list compatibility form).
func (a *App) handleLocalPlaylistSubresource(w http.ResponseWriter, r *http.Request) {
	first := r.PathValue("first")
	second := r.PathValue("second")
	if strings.EqualFold(first, "AddToPlaylistInfo") {
		a.handleLocalPlaylistsAddToPlaylistInfo(w, r, second)
		return
	}
	if strings.EqualFold(second, "AddToPlaylistInfo") {
		a.handleLocalPlaylistAddToPlaylistInfo(w, r, first)
		return
	}
	if strings.EqualFold(second, "Items") {
		a.handleLocalPlaylistItems(w, r, first)
		return
	}
	a.writeRouteAccessError(w, http.StatusNotFound)
}

func (a *App) handleLocalPlaylistItems(w http.ResponseWriter, r *http.Request, listID string) {
	container, ok := a.localContainerKindForRoute(w, listID, localMediaListKindPlaylist)
	if !ok {
		return
	}
	query := cloneValues(r.URL.Query())
	// Our own paging state: consumed here and never forwarded upstream.
	roundID := takeCatalogBrowseID(query)
	start, limit := catalogBrowseWindow(query)
	a.serveLocalMediaContainerItems(w, r, container, "/Playlists/"+container.ID+"/Items", query, roundID, start, limit)
}

func (a *App) handleLocalPlaylistAddItems(w http.ResponseWriter, r *http.Request) {
	finishRebuildOperation := a.IDStore.beginRebuildOperation()
	defer finishRebuildOperation()
	snapshot, ok := a.localPlaylistSnapshotForRequest(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	rawIDs := localMediaListQueryIDs(r.URL.Query(), "Ids", "ids")
	if len(rawIDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Ids is required"})
		return
	}
	validated, status, message := a.validateLocalListMemberIDs(r, rawIDs)
	if status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	added, err := a.LocalMediaLists.AddEntries(snapshot.List.ID, localMediaListKindPlaylist,
		reqCtx.ProxyUser.UserID, snapshot.List.Revision, validated)
	if err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Id":             snapshot.List.ID,
		"ItemAddedCount": added,
	})
}

func (a *App) handleLocalPlaylistRemoveItems(w http.ResponseWriter, r *http.Request) {
	snapshot, ok := a.localPlaylistSnapshotForRequest(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	entryIDs := localMediaListQueryIDs(r.URL.Query(), "EntryIds", "entryIds", "Ids", "ids")
	if len(entryIDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "EntryIds is required"})
		return
	}
	if _, err := a.LocalMediaLists.RemoveEntries(snapshot.List.ID, localMediaListKindPlaylist,
		reqCtx.ProxyUser.UserID, snapshot.List.Revision, entryIDs); err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleLocalPlaylistMoveItem(w http.ResponseWriter, r *http.Request) {
	snapshot, ok := a.localPlaylistSnapshotForRequest(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	newIndexRaw := strings.TrimSpace(r.PathValue("newIndex"))
	if newIndexRaw == "" {
		newIndexRaw = firstQueryValue(r.URL.Query(), "NewIndex", "newIndex")
	}
	newIndex, err := parseIntStrict(newIndexRaw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid new index"})
		return
	}
	if err := a.LocalMediaLists.MoveEntry(snapshot.List.ID, localMediaListKindPlaylist,
		reqCtx.ProxyUser.UserID, snapshot.List.Revision, r.PathValue("entryId"), newIndex); err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleLocalContainerItemDelete answers DELETE /Items/{itemId}: a local
// playlist/collection disappears through the same permission rules as its
// dedicated delete route, while an ordinary upstream item keeps the historical
// pass-through delete contract.
func (a *App) handleLocalContainerItemDelete(w http.ResponseWriter, r *http.Request) {
	itemID := r.PathValue("itemId")
	container, ok := a.localMediaContainer(itemID)
	if !ok {
		// An ID in a local namespace that no longer resolves is invisible rather
		// than an upstream item; anything else keeps the pass-through behaviour.
		if isLocalMediaListContainerID(itemID) {
			a.writeRouteAccessError(w, http.StatusNotFound)
			return
		}
		a.handleFallbackProxy(w, r)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	if container.Kind == localMediaListKindCollection {
		// Collections are administrator-managed; a regular account sees the
		// container on reads but may not delete it.
		if reqCtx.ProxyUser.Role != "admin" {
			a.writeRouteAccessError(w, http.StatusForbidden)
			return
		}
		if err := a.LocalMediaLists.Delete(container.ID, localMediaListKindCollection, ""); err != nil {
			a.writeLocalMediaListStoreError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.localContainerVisibleTo(reqCtx, container) {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	if err := a.LocalMediaLists.Delete(container.ID, localMediaListKindPlaylist, reqCtx.ProxyUser.UserID); err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleLocalPlaylistDelete(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		a.writeRouteAccessError(w, http.StatusUnauthorized)
		return
	}
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return
	}
	if err := a.LocalMediaLists.Delete(r.PathValue("id"), localMediaListKindPlaylist, reqCtx.ProxyUser.UserID); err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleLocalPlaylistsAddToPlaylistInfo answers "which of my playlists already
// contain this item" for the add-to-playlist UI. Membership is matched by verified
// alias family, so an item that arrived under an older alias still counts.
func (a *App) handleLocalPlaylistsAddToPlaylistInfo(w http.ResponseWriter, r *http.Request, itemID string) {
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		a.writeRouteAccessError(w, http.StatusUnauthorized)
		return
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" || a.IDStore == nil || a.IDStore.ResolveVirtualID(itemID) == nil {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	targetFamily := a.localListAliasFamilyKey(itemID)
	snapshots, err := a.LocalMediaLists.ListsByOwner(reqCtx.ProxyUser.UserID, localMediaListKindPlaylist)
	if err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	cfg := a.ConfigStore.Snapshot()
	items := make([]any, 0, len(snapshots))
	for _, snapshot := range snapshots {
		matchedEntryID := ""
		for _, entry := range snapshot.Entries {
			family := a.localListAliasFamilyKey(entry.ItemVirtualID)
			if family != "" && family == targetFamily {
				matchedEntryID = entry.ID
				break
			}
		}
		if matchedEntryID == "" {
			continue
		}
		dto := map[string]any{
			"Id":                 snapshot.List.ID,
			"Name":               snapshot.List.Name,
			"Type":               "Playlist",
			"ServerId":           cfg.Server.ID,
			"IsFolder":           true,
			"ChildCount":         len(snapshot.Entries),
			"RecursiveItemCount": len(snapshot.Entries),
			"PlaylistItemId":     matchedEntryID,
		}
		if snapshot.List.MediaType != "" {
			dto["MediaType"] = snapshot.List.MediaType
		}
		if created := localMediaListDateCreated(snapshot.List.CreatedAt); created != "" {
			dto["DateCreated"] = created
		}
		items = append(items, dto)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Items":            items,
		"TotalRecordCount": len(items),
		"StartIndex":       0,
	})
}

// parseIntStrict parses an integer path/query value without accepting trailing
// garbage; a move index must be exactly one number.
func parseIntStrict(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	value := 0
	if raw == "" {
		return 0, ErrLocalMediaListInvalid
	}
	for _, char := range raw {
		if char < '0' || char > '9' {
			return 0, ErrLocalMediaListInvalid
		}
		value = value*10 + int(char-'0')
		if value > 1<<30 {
			return 0, ErrLocalMediaListInvalid
		}
	}
	return value, nil
}
