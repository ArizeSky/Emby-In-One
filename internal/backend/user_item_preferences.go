package backend

// user_item_preferences.go answers the per-viewer item preference writes that
// belong to the local user, not to the shared upstream account (design E.2).
//
// HideFromResume is one explicit decision on one media item: it must apply to
// the whole verified alias family, must be readable again even when the item has
// no progress row, and must never trigger a progress or played event. A regular
// user's decision is therefore stored only in the local user_item_preferences
// table; writing the shared account's state would change every viewer's Continue
// Watching row. Administrators read the shared account directly, so for them the
// write keeps the existing upstream mode on the selected item instance.
//
// The official contract is
//
//	POST /Users/{userId}/Items/{itemId}/HideFromResume?Hide=true|false
//	→ 200 UserItemDataDto
//
// The Hide value is a strict boolean. Some clients send it in the JSON body
// instead of the query, so both carriers are accepted; a request that repeats
// the value with a different answer, omits it, or sends a non-boolean is a 400
// instead of a guessed decision.

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

var (
	errHideFromResumeMissing  = errors.New("Hide is required and must be a boolean")
	errHideFromResumeInvalid  = errors.New("Hide must be a boolean")
	errHideFromResumeConflict = errors.New("Hide values in the query and body disagree")
)

// handleHideFromResume answers POST /Users/{userId}/Items/{itemId}/HideFromResume.
func (a *App) handleHideFromResume(w http.ResponseWriter, r *http.Request) {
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
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid hide payload"})
		return
	}
	if status, message := a.checkSessionCompatUser(r, query, body); status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	hide, valueErr := strictHideFromResumeValue(query, body)
	if valueErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": valueErr.Error()})
		return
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
	// unconfirmable rating must not reach the local store or the upstream.
	allowed, confirmed := a.checkInstanceParentalAccess(r, resolved.Client, resolved.OriginalID)
	if !allowed {
		if !confirmed {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Cannot verify content rating"})
		} else {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Content restricted by parental rating"})
		}
		return
	}
	if reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role == "admin" {
		a.forwardHideFromResume(w, r, resolved, hide)
		return
	}
	if a.WatchStore == nil || reqCtx == nil || reqCtx.ProxyUser == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"message": "Local user state is unavailable"})
		return
	}
	userID := reqCtx.ProxyUser.UserID
	if err := a.WatchStore.SetHideFromResume(userID, virtualItemID, hide); err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("WatchStore SetHideFromResume error: %s", redactURLInError(err))
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"message":   "the resume preference could not be stored; retry the request",
			"kind":      "watch-item-preference-write-failed",
			"retryable": true,
		})
		return
	}
	// The answer is the committed state of the same user, never an empty
	// placeholder and never the shared account's DTO.
	a.writeLocalItemDataDTO(w, r, virtualItemID)
}

// strictHideFromResumeValue reads the strict boolean Hide value from the query
// and the JSON body. Both carriers are optional individually (clients differ),
// but at least one must name a boolean and, when both do, they must agree.
func strictHideFromResumeValue(query url.Values, body map[string]any) (bool, error) {
	queryBool, queryPresent, err := queryHideValue(query)
	if err != nil {
		return false, err
	}
	bodyRaw, bodyPresent := hideFromResumeBodyField(body)
	bodyBool := false
	if bodyPresent {
		parsed, ok := bodyRaw.(bool)
		if !ok {
			return false, errHideFromResumeInvalid
		}
		bodyBool = parsed
	}
	switch {
	case queryPresent && bodyPresent && queryBool != bodyBool:
		return false, errHideFromResumeConflict
	case queryPresent:
		return queryBool, nil
	case bodyPresent:
		return bodyBool, nil
	default:
		return false, errHideFromResumeMissing
	}
}

// queryHideValue parses the query-carried Hide value. Repeated values must all
// agree: a contradictory query is malformed, not a last-value-wins decision.
func queryHideValue(query url.Values) (value bool, present bool, err error) {
	key := queryKey(query, "Hide")
	if key == "" {
		return false, false, nil
	}
	rawValues := query[key]
	if len(rawValues) == 0 {
		return false, false, nil
	}
	for _, raw := range rawValues {
		trimmed := strings.TrimSpace(raw)
		parsed, parseErr := strconv.ParseBool(trimmed)
		if parseErr != nil {
			return false, false, errHideFromResumeInvalid
		}
		if present && parsed != value {
			return false, false, errHideFromResumeConflict
		}
		value, present = parsed, true
	}
	if !present {
		return false, false, errHideFromResumeMissing
	}
	return value, true, nil
}

// hideFromResumeBodyField reads the Hide field case-insensitively, so a client
// serialising "hide" is still understood as the same restatement.
func hideFromResumeBodyField(body map[string]any) (any, bool) {
	if body == nil {
		return nil, false
	}
	for key, raw := range body {
		if strings.EqualFold(key, "Hide") {
			return raw, true
		}
	}
	return nil, false
}

// writeLocalItemDataDTO answers a committed local write with this viewer's
// UserItemDataDto. The overlay rebuild is the single DTO builder, so the answer
// carries the same fields (and the same explicit HideFromResume decision) a
// following item read would produce.
func (a *App) writeLocalItemDataDTO(w http.ResponseWriter, r *http.Request, virtualItemID string) bool {
	userID := a.clientFacingUserIDFor(r)
	record, err := a.localUserState(userID, privacyItem{virtualID: virtualItemID, aliases: a.privacyAliases(virtualItemID)})
	if err != nil {
		a.writeLocalWatchReadError(w, err)
		return false
	}
	block := map[string]any{}
	if virtualItemID != "" {
		block["ItemId"] = virtualItemID
	}
	if userID != "" {
		block["UserId"] = userID
	}
	writeJSON(w, http.StatusOK, rebuildUserDataBlock(block, userID, record, virtualItemID))
	return true
}

// forwardHideFromResume keeps the administrator's existing upstream mode: the
// administrator already reads the shared account, so the decision belongs on the
// selected item instance and the answer is that instance's UserItemDataDto.
func (a *App) forwardHideFromResume(w http.ResponseWriter, r *http.Request, resolved *routeResolution, hide bool) {
	query := url.Values{}
	setQueryValue(query, "Hide", strconv.FormatBool(hide))
	path := "/Users/" + resolved.Client.clientUserID() + "/Items/" + resolved.OriginalID + "/HideFromResume"
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, http.MethodPost, path, query, nil)
	if err != nil {
		a.writeUserdataForwardError(w, err)
		return
	}
	cfg := a.ConfigStore.Snapshot()
	if payload != nil {
		if dto, ok := payload.(map[string]any); ok {
			rewriteResponseIDs(dto, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
			if status == 0 {
				status = http.StatusOK
			}
			writeJSON(w, status, dto)
			return
		}
	}
	// The upstream accepted the write without a body: read the shared account's
	// state back from the same replica instead of answering an invented DTO.
	itemPayload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity,
		http.MethodGet, "/Users/"+resolved.Client.clientUserID()+"/Items/"+resolved.OriginalID,
		url.Values{"Fields": []string{"UserData"}}, nil)
	if err != nil {
		a.writeUserdataForwardError(w, err)
		return
	}
	item, ok := itemPayload.(map[string]any)
	if !ok {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream did not return the item state"})
		return
	}
	block, ok := item["UserData"].(map[string]any)
	if !ok {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream did not return the item state"})
		return
	}
	rewriteResponseIDs(block, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	if _, ok := block["ItemId"]; !ok {
		block["ItemId"] = r.PathValue("itemId")
	}
	writeJSON(w, http.StatusOK, block)
}
