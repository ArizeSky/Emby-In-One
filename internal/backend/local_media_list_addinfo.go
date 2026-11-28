package backend

// The official Emby PlaylistService AddToPlaylistInfo contract (execution package H).
//
// Emby's web client calls
//
//	GET /Playlists/{Id}/AddToPlaylistInfo?Ids={comma delimited}
//
// before adding items to decide whether it must warn about duplicates:
// {ItemCount, ContainsDuplicates}. The web client uses ContainsDuplicates to decide
// whether to show the "already in your playlist" dialog at all, and ItemCount (the
// number of items it asked about) only to pick that dialog's plural wording: it
// shows "This item is already in your playlist." while 1 < ItemCount, and "Some of
// these items are already in your playlist." otherwise. ContainsDuplicates is
// therefore the decision field and is answered per verified alias family below.
//
// Two playlist identities reach this route:
//
//   - a proxy-local playlist (eio_pl_*): membership lives in the local store, so
//     the lookup is answered locally and owner-only;
//   - an upstream playlist (any other virtual ID that resolves): the upstream owns
//     the real playlist and answers its own AddToPlaylistInfo; this proxy only
//     translates the requested item IDs to that server's physical copies and
//     forwards the contract. This keeps the historical upstream playlist surface
//     usable instead of answering 404 for every non-local playlist.
//
// The older reverse form GET /Playlists/AddToPlaylistInfo/{itemId} is a different
// (custom) membership listing and stays in local_media_list_routes.go unchanged.

import (
	"net/http"
	"net/url"
	"strings"
)

// localAddToPlaylistInfoMaxIDs bounds one membership lookup. It is the same order
// as the member-write batch the result will feed, so a request that could be added
// in one batch can also be checked in one batch.
const localAddToPlaylistInfoMaxIDs = localMediaListMaxMembersPerWrite

// handleLocalPlaylistAddToPlaylistInfo answers the official AddToPlaylistInfo
// route. The path is dispatched by handleLocalPlaylistSubresource, which already
// owns the /Playlists/{first}/{second} space (the literal route patterns conflict
// with the reverse compatibility form in net/http's ServeMux).
func (a *App) handleLocalPlaylistAddToPlaylistInfo(w http.ResponseWriter, r *http.Request, playlistID string) {
	ids, status, message := localAddToPlaylistInfoIDs(r.URL.Query())
	if status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	if isLocalMediaListContainerID(playlistID) {
		a.serveLocalPlaylistAddToPlaylistInfo(w, r, reqCtx, playlistID, ids)
		return
	}
	a.serveUpstreamPlaylistAddToPlaylistInfo(w, r, reqCtx, playlistID, ids)
}

// localAddToPlaylistInfoIDs parses the Ids query parameter. Emby sends a comma
// delimited list; clients in the wild also repeat the parameter, so both forms are
// accepted. Missing, empty, blank or oversized lists are client errors (400); an
// empty element inside the list is malformed rather than "no ID".
func localAddToPlaylistInfoIDs(query url.Values) ([]string, int, string) {
	values := localContainerQueryValues(query, "Ids")
	ids := make([]string, 0, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			id := strings.TrimSpace(part)
			if id == "" {
				return nil, http.StatusBadRequest, "Ids is required"
			}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, http.StatusBadRequest, "Ids is required"
	}
	if len(ids) > localAddToPlaylistInfoMaxIDs {
		return nil, http.StatusBadRequest, "Too many Ids"
	}
	return ids, 0, ""
}

// ————— local playlist ————————————————

// serveLocalPlaylistAddToPlaylistInfo answers a proxy-local personal playlist.
// Unknown, deleted and another account's playlists are all 404: a private
// container stays indistinguishable from a missing one. ItemCount is the size of
// the batch the client asked about (it only selects the dialog's plural wording);
// membership is matched by verified alias family, so an item already present under
// another virtual ID still counts as a duplicate.
func (a *App) serveLocalPlaylistAddToPlaylistInfo(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext, playlistID string, ids []string) {
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return
	}
	snapshot, err := a.LocalMediaLists.Get(playlistID)
	if err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	if snapshot.List.Kind != localMediaListKindPlaylist || !a.localContainerVisibleTo(reqCtx, &snapshot.List) {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ItemCount":          len(ids),
		"ContainsDuplicates": a.localPlaylistContainsDuplicates(snapshot, ids),
	})
}

// localPlaylistContainsDuplicates reports whether any requested item is already a
// member of the playlist. Identity is the verified alias family, the same rule the
// collection dedupe and the reverse membership listing use, so an item present
// under another virtual ID still counts. Repeated IDs describe one logical item and
// cannot change the boolean.
func (a *App) localPlaylistContainsDuplicates(snapshot *localMediaListSnapshot, ids []string) bool {
	if snapshot == nil {
		return false
	}
	present := make(map[string]bool, len(snapshot.Entries))
	for _, entry := range snapshot.Entries {
		if family := a.localListAliasFamilyKey(entry.ItemVirtualID); family != "" {
			present[family] = true
		}
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		family := a.localListAliasFamilyKey(id)
		if family == "" {
			family = id
		}
		if seen[family] {
			continue
		}
		seen[family] = true
		if present[family] {
			return true
		}
	}
	return false
}

// ————— upstream playlist compatibility path ————————————————

// serveUpstreamPlaylistAddToPlaylistInfo forwards the official contract to the
// upstream that owns the resolved playlist. Only copies that exist on that server
// can be members of its playlist, so untranslatable IDs are simply not duplicates;
// when none of the requested items exists there the answer is a local empty result
// instead of an upstream request with an empty Ids list.
func (a *App) serveUpstreamPlaylistAddToPlaylistInfo(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext, playlistID string, ids []string) {
	if a.IDStore == nil || a.Upstream == nil {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	resolved, status := a.resolveRouteForRequest(reqCtx, playlistID)
	if status == http.StatusServiceUnavailable {
		a.writeRouteAccessError(w, http.StatusServiceUnavailable)
		return
	}
	if status != 0 || resolved == nil {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return
	}
	translated := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		original, ok := a.playlistItemIDForServer(id, resolved.ServerID)
		if !ok {
			continue
		}
		translated = append(translated, original)
	}
	if len(translated) == 0 {
		// None of the requested items has a copy on the playlist's server, so none
		// can already be a member; the batch size is still the requested count.
		writeJSON(w, http.StatusOK, map[string]any{"ItemCount": len(ids), "ContainsDuplicates": false})
		return
	}
	query := url.Values{}
	query.Set("Ids", strings.Join(translated, ","))
	payload, err := resolved.Client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet,
		"/Playlists/"+resolved.OriginalID+"/AddToPlaylistInfo", query, nil)
	if err != nil {
		a.writeUpstreamPlaylistAddInfoError(w, err)
		return
	}
	body, ok := payload.(map[string]any)
	if !ok {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed"})
		return
	}
	// Only the official fields leave this proxy; an upstream body may also carry
	// account-shaped keys this route never promised.
	itemCount, _ := numericInt(body["ItemCount"])
	containsDuplicates, _ := body["ContainsDuplicates"].(bool)
	writeJSON(w, http.StatusOK, map[string]any{
		"ItemCount":          itemCount,
		"ContainsDuplicates": containsDuplicates,
	})
}

// playlistItemIDForServer translates one client-facing item ID to the physical
// original ID on the playlist's server. Unlike the batch-query helper it never
// passes an unknown ID through: only an item this proxy actually proved to exist
// on that server can be a member of that server's playlist.
func (a *App) playlistItemIDForServer(id, serverID string) (string, bool) {
	resolved := a.IDStore.ResolveVirtualID(id)
	if resolved == nil {
		return "", false
	}
	if resolved.ServerID == serverID {
		return resolved.OriginalID, true
	}
	for _, other := range resolved.OtherInstances {
		if other.ServerID == serverID {
			return other.OriginalID, true
		}
	}
	return "", false
}

// writeUpstreamPlaylistAddInfoError maps the upstream answer. A private or unknown
// upstream playlist stays invisible (404), a malformed upstream Ids request keeps
// its client-error shape, and anything else is an upstream failure.
func (a *App) writeUpstreamPlaylistAddInfoError(w http.ResponseWriter, err error) {
	if response, ok := asUpstreamResponseError(err); ok {
		switch response.StatusCode {
		case http.StatusNotFound:
			a.writeRouteAccessError(w, http.StatusNotFound)
			return
		case http.StatusBadRequest:
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid Ids"})
			return
		case http.StatusUnauthorized, http.StatusForbidden:
			a.writeRouteAccessError(w, http.StatusNotFound)
			return
		}
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed"})
}
