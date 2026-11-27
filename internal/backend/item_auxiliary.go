package backend

// Item auxiliary detail routes (execution package A, §5).
//
// The Emby detail page asks for four bounded lists attached to one item:
// SpecialFeatures, LocalTrailers and Intros under the user's item path, and
// AdditionalParts under the video path. They are not standalone catalog reads:
// the response is content of a fixed item, so the handler first proves the
// account may read that item (including its parental policy), locks the answer
// to one physical instance (the one the client explicitly selected when it sent
// a MediaSourceId), and only then forwards to that same upstream client.
//
// Everything the upstream returns is audited before it reaches the client:
// children that provably belong to another upstream copy are dropped, each
// surviving child is re-checked against the account's parental policy, IDs are
// rewritten to virtual IDs, and the local per-user UserData overlay replaces the
// shared upstream account's watch state. Bare arrays and QueryResult bodies keep
// their documented shapes; empty, not-found, upstream failure and unsupported
// capability are distinct answers.

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// itemAuxiliaryShape is the documented response body type of one auxiliary
// entry.
type itemAuxiliaryShape int

const (
	// itemAuxiliaryBareArray is BaseItemDto[]: the successful body is the array
	// itself, with an empty array for a provable empty result.
	itemAuxiliaryBareArray itemAuxiliaryShape = iota
	// itemAuxiliaryQueryResult is the paged {Items,TotalRecordCount,StartIndex}
	// object used by the per-item intros endpoint.
	itemAuxiliaryQueryResult
)

// itemAuxiliarySpec is the static description of one registered entry.
type itemAuxiliarySpec struct {
	name           string
	requiresUserID bool
	shape          itemAuxiliaryShape
	// upstreamPath builds the upstream request path for the selected client
	// user and the selected physical item. Every entry talks to the same client
	// the item was resolved to.
	upstreamPath func(clientUserID, originalItemID string) string
}

var (
	itemAuxiliarySpecialFeatures = itemAuxiliarySpec{
		name:           "special-features",
		requiresUserID: true,
		shape:          itemAuxiliaryBareArray,
		upstreamPath: func(clientUserID, originalItemID string) string {
			return "/Users/" + clientUserID + "/Items/" + originalItemID + "/SpecialFeatures"
		},
	}
	itemAuxiliaryLocalTrailers = itemAuxiliarySpec{
		name:           "local-trailers",
		requiresUserID: true,
		shape:          itemAuxiliaryBareArray,
		upstreamPath: func(clientUserID, originalItemID string) string {
			return "/Users/" + clientUserID + "/Items/" + originalItemID + "/LocalTrailers"
		},
	}
	itemAuxiliaryIntros = itemAuxiliarySpec{
		name:           "intros",
		requiresUserID: true,
		shape:          itemAuxiliaryQueryResult,
		upstreamPath: func(clientUserID, originalItemID string) string {
			return "/Users/" + clientUserID + "/Items/" + originalItemID + "/Intros"
		},
	}
	itemAuxiliaryAdditionalParts = itemAuxiliarySpec{
		name:           "additional-parts",
		requiresUserID: false,
		shape:          itemAuxiliaryBareArray,
		upstreamPath: func(_, originalItemID string) string {
			return "/Videos/" + originalItemID + "/AdditionalParts"
		},
	}
)

// registerItemAuxiliaryRoutes wires the four literal entries. media.go calls
// this from registerMediaRoutes; the literal final segments are more specific
// than the existing /Videos/{itemId}/{rest...} and item wildcards, so they win
// without changing those handlers.
func (a *App) registerItemAuxiliaryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /Users/{userId}/Items/{itemId}/SpecialFeatures",
		a.withContext(a.requireAuth(a.handleUserItemSpecialFeatures)))
	mux.HandleFunc("GET /Users/{userId}/Items/{itemId}/LocalTrailers",
		a.withContext(a.requireAuth(a.handleUserItemLocalTrailers)))
	mux.HandleFunc("GET /Users/{userId}/Items/{itemId}/Intros",
		a.withContext(a.requireAuth(a.handleUserItemIntros)))
	mux.HandleFunc("GET /Videos/{itemId}/AdditionalParts",
		a.withContext(a.requireAuth(a.handleVideoAdditionalParts)))
}

func (a *App) handleUserItemSpecialFeatures(w http.ResponseWriter, r *http.Request) {
	a.handleItemAuxiliary(w, r, itemAuxiliarySpecialFeatures)
}

func (a *App) handleUserItemLocalTrailers(w http.ResponseWriter, r *http.Request) {
	a.handleItemAuxiliary(w, r, itemAuxiliaryLocalTrailers)
}

func (a *App) handleUserItemIntros(w http.ResponseWriter, r *http.Request) {
	a.handleItemAuxiliary(w, r, itemAuxiliaryIntros)
}

func (a *App) handleVideoAdditionalParts(w http.ResponseWriter, r *http.Request) {
	a.handleItemAuxiliary(w, r, itemAuxiliaryAdditionalParts)
}

// itemAuxiliaryError is one contract answer of the auxiliary handler. Carrying
// it as a value keeps the status/message mapping in one place instead of
// threading writes through the fetch path.
type itemAuxiliaryError struct {
	status  int
	message string
	code    string
}

func (e *itemAuxiliaryError) write(w http.ResponseWriter) {
	payload := map[string]any{"message": e.message}
	if e.code != "" {
		payload["code"] = e.code
	}
	writeJSON(w, e.status, payload)
}

// auxiliarySelection is the physical instance one auxiliary response is fixed
// to: the route resolution, or the explicitly selected version once it has been
// proven to belong to this item.
type auxiliarySelection struct {
	client         *UpstreamClient
	serverID       string
	parentOriginal string
	sourceOriginal string
}

// handleItemAuxiliary is the shared path of the four entries.
func (a *App) handleItemAuxiliary(w http.ResponseWriter, r *http.Request, spec itemAuxiliarySpec) {
	reqCtx := requestContextFrom(r.Context())
	// The {userId} path form must name this request's own account. The Videos
	// form has no path identity; its authorization comes from item access.
	if spec.requiresUserID {
		aliases := sessionCompatUserAliases(reqCtx)
		if !matchesSessionCompatUser(r.PathValue("userId"), aliases) {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
			return
		}
	}
	itemID := r.PathValue("itemId")
	resolved, routeStatus := a.resolveRouteForRequest(reqCtx, itemID)
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	selection := auxiliarySelection{
		client:         resolved.Client,
		serverID:       resolved.ServerID,
		parentOriginal: resolved.OriginalID,
	}
	// An explicit version must belong to this item and is then the instance the
	// answer is locked to; an unresolvable or foreign value is a contradiction,
	// not a hint to ignore.
	if requestedSource := queryValue(r.URL.Query(), "MediaSourceId"); requestedSource != "" {
		selected, selectionErr := a.selectAuxiliarySource(reqCtx, itemID, requestedSource)
		if selectionErr != nil {
			selectionErr.write(w)
			return
		}
		selection = selected
	}
	// The parent item itself must be readable under the account's parental
	// policy before any of its attachments are described (the DTO of a child
	// does not prove the parent's rating).
	if allowed, confirmed := a.checkInstanceParentalAccess(r, selection.client, selection.parentOriginal); !allowed {
		if !confirmed {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Cannot verify content rating"})
			return
		}
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Content restricted by parental rating"})
		return
	}
	query := cloneValues(r.URL.Query())
	setQueryValue(query, "UserId", selection.client.clientUserID())
	if selection.sourceOriginal != "" {
		setQueryValue(query, "MediaSourceId", selection.sourceOriginal)
	}
	// One bounded budget for the whole detail attachment read, like the merged
	// detail path: a stalled upstream must answer as a timeout instead of
	// holding the client's detail page open for the full API timeout.
	requestCtx, cancel := a.auxiliaryRequestContext(r)
	defer cancel()
	payload, err := selection.client.RequestJSON(requestCtx, reqCtx, a.Identity, http.MethodGet,
		spec.upstreamPath(selection.client.clientUserID(), selection.parentOriginal), query, nil)
	if err != nil {
		a.writeAuxiliaryUpstreamError(w, err)
		return
	}
	items, payloadErr := auxiliaryPayloadItems(payload)
	if payloadErr != nil {
		payloadErr.write(w)
		return
	}
	items = a.auditAuxiliaryItems(selection.client, selection.parentOriginal, items)
	// Parental filter before ID rewriting: the filter reads the upstream DTOs
	// (OriginalRating, ParentId navigation) and records unconfirmed decisions on
	// the request's parental session.
	items = a.parentalFilterServerItems(r, selection.client, items)
	// One batch commit for the whole list: the response must not contain IDs a
	// restart could not reproduce.
	items = a.rewriteItems(items, selection.serverID, a.clientFacingUserIDFor(r))
	if !a.strictSanitizedUserDataItems(w, r, items) {
		return
	}
	if !a.parentalResponseReady(w, r, nil) {
		return
	}
	if spec.shape == itemAuxiliaryQueryResult {
		// The intros contract is a paged object; the local list is the whole
		// candidate set, so paging is applied after filtering and rewriting.
		writeJSON(w, http.StatusOK, paginateItems(items, query))
		return
	}
	writeJSON(w, http.StatusOK, toAnySlice(items))
}

// auxiliaryRequestContext applies the configured global operation budget to one
// auxiliary read. A missing/zero budget falls back to the same 15s default the
// other aggregated detail reads use.
func (a *App) auxiliaryRequestContext(r *http.Request) (context.Context, context.CancelFunc) {
	timeout := time.Duration(a.ConfigStore.Snapshot().Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return context.WithTimeout(r.Context(), timeout)
}

// selectAuxiliarySource locks an auxiliary request to the explicitly selected
// version. The value must resolve to a physical resource of this item (through
// the same virtual/original resolution the playback aliases use) and that
// server must be usable by this account; the answer is a contract error, not a
// guess, when the version cannot be placed.
func (a *App) selectAuxiliarySource(reqCtx *RequestContext, itemID, requestedSource string) (auxiliarySelection, *itemAuxiliaryError) {
	var selection auxiliarySelection
	candidate := a.resolveCompatResource(requestedSource)
	if candidate == nil {
		return selection, &itemAuxiliaryError{
			status:  http.StatusBadRequest,
			message: "Selected version is not known to this server",
			code:    "UnknownMediaSource",
		}
	}
	mapped, ok := a.IDStore.ResourceItem(itemID, candidate, "source")
	if !ok {
		return selection, &itemAuxiliaryError{
			status:  http.StatusBadRequest,
			message: "Selected version does not belong to this item",
			code:    "MediaSourceItemMismatch",
		}
	}
	client := a.Upstream.ClientByID(candidate.ServerID)
	if client == nil || !client.IsOnline() {
		return selection, &itemAuxiliaryError{
			status:  http.StatusServiceUnavailable,
			message: "No available replica of the selected version is online",
			code:    "MediaSourceOffline",
		}
	}
	if !a.canUseAggregatedServer(reqCtx, candidate.ServerID) {
		return selection, &itemAuxiliaryError{
			status:  http.StatusForbidden,
			message: "Content not available for this account",
			code:    "ContentNotAvailableForThisAccount",
		}
	}
	return auxiliarySelection{
		client:         client,
		serverID:       candidate.ServerID,
		parentOriginal: mapped,
		sourceOriginal: candidate.OriginalID,
	}, nil
}

// auxiliaryPayloadItems normalizes the upstream body to a list of item objects.
// A bare array and an {Items:[...]} object are both accepted because the four
// endpoints differ in their documented shape; anything else is an upstream
// protocol failure rather than an empty result.
func auxiliaryPayloadItems(payload any) ([]map[string]any, *itemAuxiliaryError) {
	switch typed := payload.(type) {
	case []any:
		return asItems(typed), nil
	case map[string]any:
		if raw, ok := typed["Items"]; ok {
			return asItems(raw), nil
		}
		if raw, ok := typed["items"]; ok {
			return asItems(raw), nil
		}
		if len(typed) == 0 {
			return []map[string]any{}, nil
		}
	}
	return nil, &itemAuxiliaryError{
		status:  http.StatusBadGateway,
		message: "Unexpected auxiliary payload shape from the upstream",
		code:    "UnexpectedAuxiliaryPayload",
	}
}

// auditAuxiliaryItems keeps only well-formed children that can belong to the
// selected instance of the parent item.
//
// The authoritative relation is the fact that we asked the owning upstream: an
// item id that resolves to a different upstream is provably not a child of this
// copy. Items without an id cannot be rendered or rewritten, and the parent
// itself is never one of its own attachments. Duplicates are collapsed but their
// order is preserved.
func (a *App) auditAuxiliaryItems(client *UpstreamClient, parentOriginalID string, items []map[string]any) []map[string]any {
	kept := make([]map[string]any, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		id, _ := item["Id"].(string)
		if id == "" || id == parentOriginalID {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		if !a.auxiliaryItemRelationsBelongToInstance(client, item) {
			continue
		}
		seen[id] = struct{}{}
		kept = append(kept, item)
	}
	return kept
}

// auxiliaryItemRelationsBelongToInstance rejects a child whose parent/series
// relation is already mapped to another upstream server. A relation this proxy
// has never mapped is left alone: it may be an upstream-internal parent that
// simply has not been seen yet, and dropping it would lose real content.
func (a *App) auxiliaryItemRelationsBelongToInstance(client *UpstreamClient, item map[string]any) bool {
	for _, field := range []string{"ParentId", "SeriesId", "SeasonId", "AlbumId"} {
		raw, _ := item[field].(string)
		if raw == "" {
			continue
		}
		resolved := a.IDStore.ResolveByOriginalID(raw)
		if resolved != nil && resolved.ServerID != client.ID {
			return false
		}
	}
	return true
}

// writeAuxiliaryUpstreamError maps an upstream failure of one auxiliary entry.
// A timeout, a transport/5xx failure, a missing item and an upstream that does
// not implement the endpoint are distinct answers: an unknown capability is 501
// rather than a fake empty list, and no upstream URL or credential reaches the
// client.
func (a *App) writeAuxiliaryUpstreamError(w http.ResponseWriter, err error) {
	if writePreparationError(w, err) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) || diagnosticError(err) == "timeout" {
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{"message": "Upstream request timed out"})
		return
	}
	if responseErr, ok := asUpstreamResponseError(err); ok {
		switch responseErr.StatusCode {
		case http.StatusNotFound:
			writeJSON(w, http.StatusNotFound, map[string]any{
				"message": "Auxiliary data was not found on the upstream",
				"code":    "AuxiliaryNotFound",
			})
			return
		case http.StatusMethodNotAllowed, http.StatusNotImplemented:
			writeJSON(w, http.StatusNotImplemented, map[string]any{
				"message": "The upstream does not provide this auxiliary capability",
				"code":    "AuxiliaryCapabilityUnsupported",
			})
			return
		}
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed"})
}
