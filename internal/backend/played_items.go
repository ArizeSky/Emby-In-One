package backend

// Emby played-state routes (plan §B1).
//
// The watched state of one media item lives twice: on the aggregated upstream
// account and in the local WatchStore that answers this viewer's own UserData.
// POST/DELETE /Users/{userId}/PlayedItems/{itemId} (and the legacy POST .../Delete
// unplayed form) therefore have exactly one order:
//
//  1. validate the local identity and select the physical instance;
//  2. verify the visible episode set when the target is a container (a partial set
//     must not be written);
//  3. forward the exact upstream played/unplayed write to that instance;
//  4. persist the accepted decision locally exactly once (the single shared
//     persistence point in container_playback_set.go);
//  5. answer the viewer's resulting UserItemDataDto, never an empty placeholder.
//
// An upstream that clearly does not implement the PlayedItems route is the only
// case that falls back to the existing per-item UserData write entry, and only for
// the already-resolved replica. The local persistence still runs once, after the
// effective write was accepted.

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// errPlayedItemStateUnconfirmed marks an accepted played write whose resulting
// state could not be read back reliably. The handler answers a retryable error
// instead of an empty DTO that would claim a state nobody confirmed.
var errPlayedItemStateUnconfirmed = errors.New("played item state could not be confirmed")

// handlePlayedItem answers the played-state compatibility routes:
//
//	POST   /Users/{userId}/PlayedItems/{itemId}         (mark played)
//	DELETE /Users/{userId}/PlayedItems/{itemId}         (mark unplayed)
//	POST   /Users/{userId}/PlayedItems/{itemId}/Delete  (legacy unplayed form)
func (a *App) handlePlayedItem(w http.ResponseWriter, r *http.Request) {
	finishRebuildOperation := a.IDStore.beginRebuildOperation()
	defer finishRebuildOperation()
	query := r.URL.Query()
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid played item payload"})
		return
	}
	if status, message := a.checkSessionCompatUser(r, query, body); status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	played := r.Method != http.MethodDelete && !strings.HasSuffix(r.URL.Path, "/Delete")
	var datePlayed time.Time
	if played {
		if raw := queryValue(query, "DatePlayed"); raw != "" {
			parsed, err := parsePlayedItemDate(raw)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"message": "DatePlayed must use the yyyyMMddHHmmss format"})
				return
			}
			datePlayed = parsed
		}
	}
	virtualItemID := r.PathValue("itemId")
	reqCtx := requestContextFrom(r.Context())
	resolved, routeStatus := a.resolveRouteForRequest(reqCtx, virtualItemID)
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	// The physical instance is fixed before anything is written: a denied or
	// unconfirmable rating must not reach the upstream or the local store.
	allowed, confirmed := a.checkInstanceParentalAccess(r, resolved.Client, resolved.OriginalID)
	if !allowed {
		if !confirmed {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Cannot verify content rating"})
		} else {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Content restricted by parental rating"})
		}
		return
	}
	local := a.WatchStore != nil && reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin"
	var set containerPlaybackSet
	if local {
		verified, ok := a.verifyContainerPlayed(w, r, reqCtx, reqCtx.ProxyUser.UserID, virtualItemID)
		if !ok {
			return
		}
		set = verified
	}
	upstreamDTO, err := a.forwardPlayedItem(r, resolved, played)
	if err != nil {
		a.writeUserdataForwardError(w, err)
		return
	}
	if local && !a.applyContainerPlayed(w, reqCtx.ProxyUser.UserID, virtualItemID, played, set, datePlayed) {
		return
	}
	dto, err := a.playedItemResponseDTO(r, resolved, played, upstreamDTO)
	if err != nil {
		if errors.Is(err, errPlayedItemStateUnconfirmed) {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"message":   "the played state could not be confirmed; retry the request",
				"kind":      "watch-container-write-failed",
				"retryable": true,
			})
			return
		}
		a.writeUserdataForwardError(w, err)
		return
	}
	a.writePlayedItemDTO(w, r, resolved, virtualItemID, dto)
}

// forwardPlayedItem sends the played/unplayed write to the selected replica and
// returns the DTO the upstream sent, if any.
//
// The new path is used first. Only an explicit "route missing" answer (404/405)
// falls back to the per-item UserData write entry this project has always used;
// every other refusal keeps its own status. The fallback is limited to the
// replica that was already resolved and authorized above, so it cannot select a
// different copy.
func (a *App) forwardPlayedItem(r *http.Request, resolved *routeResolution, played bool) (any, error) {
	client := resolved.Client
	method := http.MethodPost
	if !played {
		method = http.MethodDelete
	}
	path := "/Users/" + client.clientUserID() + "/PlayedItems/" + resolved.OriginalID
	_, payload, err := a.forwardJSONOrNoContent(r, client, method, path, nil, nil)
	if err != nil {
		uhe, isHTTP := asUpstreamHTTPError(err)
		if !isHTTP || (uhe.StatusCode != http.StatusNotFound && uhe.StatusCode != http.StatusMethodNotAllowed) {
			return nil, err
		}
		// This upstream does not expose the PlayedItems route. The same replica's
		// UserData write entry carries the same decision.
		fallbackPath := "/Users/" + client.clientUserID() + "/Items/" + resolved.OriginalID + "/UserData"
		_, payload, err = a.forwardJSONOrNoContent(r, client, http.MethodPost, fallbackPath, nil, map[string]any{"Played": played})
		if err != nil {
			return nil, err
		}
	}
	if payload == nil {
		return nil, nil
	}
	if dto, ok := payload.(map[string]any); ok {
		return dto, nil
	}
	// A non-object success body carries no play state this proxy can trust; the
	// caller reads the item's UserData back from the same replica instead.
	return nil, nil
}

// playedItemResponseDTO builds the UserItemDataDto the route answers with.
//
// The upstream DTO is used when the accepted write sent one. When the upstream
// accepted the write without a body, the state is read back from the same
// replica's per-item UserData and overlaid for this viewer. Nothing is invented:
// a failed or unusable read-back returns an error, and the handler answers the
// existing read/write error instead of an empty DTO.
func (a *App) playedItemResponseDTO(r *http.Request, resolved *routeResolution, played bool, upstreamDTO any) (map[string]any, error) {
	if dto, ok := upstreamDTO.(map[string]any); ok {
		return normalizePlayedItemDTO(dto, resolved.OriginalID, played), nil
	}
	payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity,
		http.MethodGet, "/Users/"+resolved.Client.clientUserID()+"/Items/"+resolved.OriginalID,
		url.Values{"Fields": []string{"UserData"}}, nil)
	if err != nil {
		return nil, err
	}
	item, ok := payload.(map[string]any)
	if !ok {
		return nil, errPlayedItemStateUnconfirmed
	}
	block, ok := item["UserData"].(map[string]any)
	if !ok {
		return nil, errPlayedItemStateUnconfirmed
	}
	dto := make(map[string]any, len(block)+2)
	for key, value := range block {
		dto[key] = value
	}
	return normalizePlayedItemDTO(dto, resolved.OriginalID, played), nil
}

// normalizePlayedItemDTO makes a standalone UserItemDataDto name the item the
// write addressed and carry the decision the upstream just accepted. Both fields
// are the upstream-side identity/state; the proxy-facing IDs are rewritten and
// the viewer's overlay is applied afterwards.
func normalizePlayedItemDTO(dto map[string]any, originalItemID string, played bool) map[string]any {
	if _, ok := dto["ItemId"]; !ok && originalItemID != "" {
		dto["ItemId"] = originalItemID
	}
	if _, ok := dto["Played"]; !ok {
		dto["Played"] = played
	}
	// A UserItemDataDto carries the whole state shape; an upstream may answer a
	// reduced body. Filling the two absent flags keeps this a recognizable
	// standalone UserData block for the local overlay (a bare {"Played":true}
	// would be walked as an item and never overlaid) and matches the Emby DTO.
	if _, ok := dto["PlaybackPositionTicks"]; !ok {
		dto["PlaybackPositionTicks"] = int64(0)
	}
	if _, ok := dto["IsFavorite"]; !ok {
		dto["IsFavorite"] = false
	}
	return dto
}

// writePlayedItemDTO answers the 200 UserItemDataDto.
//
// The upstream IDs are rewritten to proxy-facing ones first, then the local
// overlay replaces the UserData block with this viewer's own state
// (sanitizeResponseUserDataScoped), and the requested identity is pinned last. The
// rewrite must come before the overlay: the overlay installs the proxy-facing
// ItemId in the block, and running the shared rewriter afterwards would send that
// virtual ID through GetOrCreateVirtualID again, minting an unrelated ID and a
// junk mapping. The pinned identity keeps the standalone DTO naming the item and
// user the route addressed.
func (a *App) writePlayedItemDTO(w http.ResponseWriter, r *http.Request, resolved *routeResolution, virtualItemID string, dto map[string]any) {
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(dto, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	// A full UserItemDataDto is overlaid in place. A reduced upstream body does
	// not carry enough fields for the overlay to recognize it as user data, so it
	// is wrapped in the item shape first: a restricted viewer must still get its
	// own state instead of the shared account's body.
	if !isUserDataBlock(dto) && a.responsePrivacyMode(r) != privacyPassThrough {
		wrapped := map[string]any{"UserData": dto}
		if err := a.sanitizeResponseUserDataScoped(r, virtualItemID, wrapped); err != nil {
			a.writeLocalWatchReadError(w, err)
			return
		}
		block, _ := wrapped["UserData"].(map[string]any)
		if block != nil {
			dto = block
		}
	} else if err := a.sanitizeResponseUserDataScoped(r, virtualItemID, dto); err != nil {
		a.writeLocalWatchReadError(w, err)
		return
	}
	if virtualItemID != "" {
		dto["ItemId"] = virtualItemID
	}
	if _, ok := dto["UserId"]; ok {
		if userID := a.clientFacingUserIDFor(r); userID != "" {
			dto["UserId"] = userID
		}
	}
	writeJSON(w, http.StatusOK, dto)
}

// parsePlayedItemDate parses Emby's optional DatePlayed query value
// (yyyyMMddHHmmss). It is user data, interpreted as UTC: the local store keeps it
// in last_played, while the played_revision ordering clock still comes from the
// database write, so the date never reorders events.
func parsePlayedItemDate(value string) (time.Time, error) {
	return time.Parse("20060102150405", strings.TrimSpace(value))
}
