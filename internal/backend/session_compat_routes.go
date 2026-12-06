package backend

// Emby client-compatibility routes (plan §B1).
//
// Emby clients write user and playback state through two API generations. The
// current one reports playback through /Sessions/Playing*; the
// MediaBrowser-generation clients use /Users/{userId}/PlayingItems/{itemId}
// with the /Progress and /Delete sub-forms. This file accepts the documented
// legacy request shapes, validates the local identity and the selected physical
// resource, normalizes the request into the same verified native event the
// canonical endpoints produce, and then reuses the native processing chain
// (progress ownership, event ordering, concurrency-slot ownership, upstream
// refusal handling, activity accounting). No legacy value is ever trusted for
// attribution: the path item is checked against the ID store and the outbound
// upstream identity is filled by the existing identity system only.

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// sessionCompatUserAliases returns the local identities the authenticated request
// may name itself by. It is the local half of IsCurrentUserAlias: the request's
// own ProxyUser.UserID and the legacy global proxy user ID older clients still
// hold. A target upstream's real user ID is deliberately not accepted here, and a
// value that merely happens to be registered locally does not qualify either.
func sessionCompatUserAliases(reqCtx *RequestContext) []string {
	if reqCtx == nil {
		return nil
	}
	aliases := make([]string, 0, 2)
	if reqCtx.ProxyUser != nil && reqCtx.ProxyUser.UserID != "" {
		aliases = append(aliases, reqCtx.ProxyUser.UserID)
	}
	if reqCtx.LegacyProxyUserID != "" && !containsString(aliases, reqCtx.LegacyProxyUserID) {
		aliases = append(aliases, reqCtx.LegacyProxyUserID)
	}
	return aliases
}

// matchesSessionCompatUser reports whether value names the authenticated local
// user for this request.
func matchesSessionCompatUser(value string, aliases []string) bool {
	if value == "" {
		return false
	}
	for _, alias := range aliases {
		if value == alias {
			return true
		}
	}
	return false
}

// checkSessionCompatUser validates the {userId} path identity of a compatibility
// route together with any UserId the query or the JSON body repeats.
//
// The path identity must be the authenticated local user: another user's ID — a
// local account or a value that is only an upstream ID — answers 403. A UserId
// supplied in the query or body is a restatement, not a selector; one that names
// a different identity makes the request contradictory and answers 400. A zero
// status means the request is consistent.
func (a *App) checkSessionCompatUser(r *http.Request, query url.Values, body map[string]any) (int, string) {
	aliases := sessionCompatUserAliases(requestContextFrom(r.Context()))
	if len(aliases) == 0 || !matchesSessionCompatUser(r.PathValue("userId"), aliases) {
		return http.StatusForbidden, "Access denied"
	}
	stated := make([]string, 0, 2)
	if value := queryValue(query, "UserId"); value != "" {
		stated = append(stated, value)
	}
	if value := jsonStringField(body, "UserId"); value != "" {
		stated = append(stated, value)
	}
	for _, value := range stated {
		if !matchesSessionCompatUser(value, aliases) {
			return http.StatusBadRequest, "UserId does not match the authenticated user"
		}
	}
	return 0, ""
}

// jsonStringField reads a JSON string field case-insensitively, so a client that
// serialises UserId as "userId" is still understood. Absent or non-string values
// are reported as missing.
func jsonStringField(body map[string]any, name string) string {
	if body == nil {
		return ""
	}
	if raw, ok := body[name]; ok {
		text, _ := raw.(string)
		return text
	}
	for key, raw := range body {
		if strings.EqualFold(key, name) {
			text, _ := raw.(string)
			return text
		}
	}
	return ""
}

// handleSessionLogout revokes the local token the request authenticated with.
//
// The upstream logout is deliberately not forwarded: the upstream session belongs
// to the shared aggregated account, not to this client, and revoking the local
// token already invalidates every capability derived from it (a strict playback
// attempt or a resource grant revalidates its parent session on the next request,
// so it fails closed). A revocation that could not be persisted answers failure:
// RevokeToken puts the token back, and a 204 would claim a logout that a restart
// under the old file would undo.
func (a *App) handleSessionLogout(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "Authentication required"})
		return
	}
	revoked, revokeErr := a.Auth.RevokeToken(reqCtx.ProxyToken)
	if revokeErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Logout could not be persisted; the session is still active"})
		return
	}
	// An already-absent token is an idempotent success: the session is gone.
	_ = revoked
	w.WriteHeader(http.StatusNoContent)
}

// handleUserPlayingItemProgress answers POST
// /Users/{userId}/PlayingItems/{itemId}/Progress, the legacy progress form.
func (a *App) handleUserPlayingItemProgress(w http.ResponseWriter, r *http.Request) {
	event, normalizeErr := a.normalizePlayingItemAlias(r, playbackEventProgress)
	if normalizeErr != nil {
		normalizeErr.write(w)
		return
	}
	// The legacy contract is an empty 200; the fire-and-forget branches where the
	// canonical endpoint answers 204 use the same status.
	a.serveSessionProgressEvent(w, r, event, http.StatusOK)
}

// handleUserPlayingItemStopAlias answers POST
// /Users/{userId}/PlayingItems/{itemId}/Delete, the legacy stop form.
func (a *App) handleUserPlayingItemStopAlias(w http.ResponseWriter, r *http.Request) {
	event, normalizeErr := a.normalizePlayingItemAlias(r, playbackEventStopped)
	if normalizeErr != nil {
		normalizeErr.write(w)
		return
	}
	a.serveSessionStoppedEvent(w, r, event, http.StatusOK)
}

// aliasNormalizeError is a rejected legacy PlayingItems request. It carries the
// contract answer so the handlers stay free of protocol details.
type aliasNormalizeError struct {
	status    int
	message   string
	kind      string
	retryable bool
}

func (e *aliasNormalizeError) write(w http.ResponseWriter) {
	payload := map[string]any{"message": e.message}
	if e.kind != "" {
		payload["kind"] = e.kind
	}
	if e.retryable {
		payload["retryable"] = true
	}
	writeJSON(w, e.status, payload)
}

// playingItemAliasFieldKind classifies one legacy PlayingItems field so its query
// string form and its JSON body form normalize to the same typed value.
type playingItemAliasFieldKind int

const (
	aliasFieldString playingItemAliasFieldKind = iota
	aliasFieldInt
	aliasFieldBool
	aliasFieldFloat
)

// playingItemAliasField is one documented field of PlaybackProgressInfo /
// PlaybackStopInfo that the legacy PlayingItems endpoints carry.
type playingItemAliasField struct {
	name string
	kind playingItemAliasFieldKind
}

// playingItemAliasFields is the documented field set the legacy progress form
// accepts. NextMediaType exists only on the stop form and is handled separately.
var playingItemAliasFields = []playingItemAliasField{
	{"MediaSourceId", aliasFieldString},
	{"PlaySessionId", aliasFieldString},
	{"PositionTicks", aliasFieldInt},
	{"IsPaused", aliasFieldBool},
	{"IsMuted", aliasFieldBool},
	{"AudioStreamIndex", aliasFieldInt},
	{"SubtitleStreamIndex", aliasFieldInt},
	{"VolumeLevel", aliasFieldInt},
	{"PlayMethod", aliasFieldString},
	{"LiveStreamId", aliasFieldString},
	{"RepeatMode", aliasFieldString},
	{"SubtitleOffset", aliasFieldInt},
	{"PlaybackRate", aliasFieldFloat},
}

// normalizePlayingItemAlias decodes one legacy PlayingItems progress/stop request
// into the verified native session event. The path item is authoritative; query
// and JSON body values may restate it (and must agree), all documented fields are
// parsed by type, and the optional MediaSourceId/PlaySessionId select the same
// physical instance the native translation would choose.
func (a *App) normalizePlayingItemAlias(r *http.Request, kind playbackEventKind) (sessionPlayingEvent, *aliasNormalizeError) {
	var event sessionPlayingEvent
	query := r.URL.Query()
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		return event, &aliasNormalizeError{status: http.StatusBadRequest, message: "Invalid JSON body"}
	}
	body := map[string]any{}
	if payload != nil {
		decoded, ok := payload.(map[string]any)
		if !ok {
			return event, &aliasNormalizeError{status: http.StatusBadRequest, message: "Invalid playing item payload"}
		}
		body = decoded
	}
	if status, message := a.checkSessionCompatUser(r, query, body); status != 0 {
		return event, &aliasNormalizeError{status: status, message: message}
	}
	virtualItemID := r.PathValue("itemId")
	resolvedItem := a.IDStore.ResolveVirtualID(virtualItemID)
	if resolvedItem == nil {
		return event, &aliasNormalizeError{status: http.StatusNotFound, message: "Item not found"}
	}
	// The path is the trusted item. A repeated ItemId in the query or body must
	// describe the same logical item, otherwise the request contradicts itself.
	for _, supplied := range []string{queryValue(query, "ItemId"), jsonStringField(body, "ItemId")} {
		if supplied == "" {
			continue
		}
		suppliedItem := a.IDStore.ResolveVirtualID(supplied)
		if suppliedItem == nil || suppliedItem.ServerID != resolvedItem.ServerID || suppliedItem.OriginalID != resolvedItem.OriginalID {
			return event, &aliasNormalizeError{status: http.StatusBadRequest, message: "ItemId does not match the requested item"}
		}
	}
	fields, fieldsErr := normalizePlayingItemAliasFields(query, body)
	if fieldsErr != nil {
		return event, fieldsErr
	}
	if kind == playbackEventStopped {
		if value, fieldErr := normalizeAliasField(query, body, "NextMediaType", aliasFieldString); fieldErr != nil {
			return event, fieldErr
		} else if value != nil {
			fields["NextMediaType"] = value
		}
	}
	identity := playbackSessionIdentity{}
	if playSessionID, _ := fields["PlaySessionId"].(string); playSessionID != "" {
		identity.PlaySessionID = playSessionID
	}
	mediaSourceID, _ := fields["MediaSourceId"].(string)
	playSessionID, _ := fields["PlaySessionId"].(string)
	target, targetErr := a.resolvePlayingItemAliasTarget(virtualItemID, mediaSourceID, playSessionID)
	if targetErr != nil {
		return event, targetErr
	}
	upstreamBody := map[string]any{"ItemId": target.originalItem}
	for name, value := range fields {
		switch name {
		case "MediaSourceId", "PlaySessionId":
			continue
		}
		upstreamBody[name] = value
	}
	if target.upstreamSource != "" {
		upstreamBody["MediaSourceId"] = target.upstreamSource
	}
	if target.upstreamSession != "" {
		upstreamBody["PlaySessionId"] = target.upstreamSession
	}
	event.VirtualItemID = virtualItemID
	event.ServerID = target.serverID
	event.Identity = identity
	event.Body = upstreamBody
	return event, nil
}

// playingItemAliasTarget is the physical instance a legacy PlayingItems request
// was attributed to.
type playingItemAliasTarget struct {
	serverID        string
	originalItem    string
	upstreamSource  string
	upstreamSession string
}

// resolvePlayingItemAliasTarget maps the optional public MediaSourceId and
// PlaySessionId to the physical instance that owns the playback.
//
// A value that resolves to a resource of another item or another upstream is a
// contradiction and is refused. A value the proxy never minted is only an
// unproven hint: it is ignored, exactly like the native translation ignores an
// opaque source it cannot place. When no instance can be selected that way the
// item is accepted only if it has exactly one physical copy — a legacy client
// carrying no usable source on a multi-copy item cannot be attributed to a copy,
// so the answer is a retryable conflict instead of a guess. Only the well-known
// legacy pass-through of an echoed upstream session is kept, and only for the
// unique-copy case.
func (a *App) resolvePlayingItemAliasTarget(virtualItemID, mediaSourceID, playSessionID string) (playingItemAliasTarget, *aliasNormalizeError) {
	var target playingItemAliasTarget
	var source *ResolvedID
	selected := false
	if mediaSourceID != "" {
		if candidate := a.resolveCompatResource(mediaSourceID); candidate != nil {
			mapped, ok := a.IDStore.ResourceItem(virtualItemID, candidate, "source")
			if !ok {
				return target, &aliasNormalizeError{status: http.StatusBadRequest, message: "Selected version does not belong to this item"}
			}
			source = candidate
			target.serverID = candidate.ServerID
			target.originalItem = mapped
			selected = true
		}
	}
	var session *ResolvedID
	if playSessionID != "" {
		if candidate := a.resolveCompatResource(playSessionID); candidate != nil {
			mapped, ok := a.IDStore.ResourceItem(virtualItemID, candidate, "session")
			if !ok {
				return target, &aliasNormalizeError{status: http.StatusBadRequest, message: "Play session does not belong to this item"}
			}
			session = candidate
			if selected {
				if candidate.ServerID != target.serverID || mapped != target.originalItem {
					return target, &aliasNormalizeError{status: http.StatusBadRequest, message: "Play session and selected version disagree"}
				}
				translated, matches := a.IDStore.sessionForSource(playSessionID, virtualItemID, target.originalItem, source)
				if !matches {
					return target, &aliasNormalizeError{status: http.StatusBadRequest, message: "Play session and selected version disagree"}
				}
				target.upstreamSession = translated
			} else {
				target.serverID = candidate.ServerID
				target.originalItem = mapped
				target.upstreamSession = candidate.OriginalID
				selected = true
			}
		}
	}
	if !selected {
		instances := a.IDStore.PhysicalInstances(virtualItemID)
		if len(instances) != 1 {
			return target, &aliasNormalizeError{
				status:    http.StatusConflict,
				message:   "the playback source cannot be determined; retry after playback info",
				kind:      "playback-source-unresolved",
				retryable: true,
			}
		}
		target.serverID = instances[0].ServerID
		target.originalItem = instances[0].OriginalID
	}
	// A session value the proxy cannot resolve may be an upstream value a legacy
	// client echoes. It cannot select a copy; it is passed through only once a
	// physical instance is proven, the way the native translation keeps a legacy
	// session echo.
	if playSessionID != "" && session == nil && target.upstreamSession == "" {
		target.upstreamSession = playSessionID
	}
	if source != nil {
		target.upstreamSource = source.OriginalID
	}
	return target, nil
}

// resolveCompatResource resolves a client-supplied source or session value to the
// ID store's physical resource. Legacy clients may echo either a virtual ID the
// proxy minted or an upstream value, so both directions are tried; a value that
// matches neither returns nil and is treated as an unproven hint by the caller.
func (a *App) resolveCompatResource(value string) *ResolvedID {
	if value == "" {
		return nil
	}
	if resolved := a.IDStore.ResolveVirtualID(value); resolved != nil {
		return resolved
	}
	return a.IDStore.ResolveByOriginalID(value)
}

// normalizePlayingItemAliasFields parses every documented field from the query
// and/or the JSON body. Supplying both forms is allowed only when they agree.
func normalizePlayingItemAliasFields(query url.Values, body map[string]any) (map[string]any, *aliasNormalizeError) {
	fields := make(map[string]any, len(playingItemAliasFields))
	for _, field := range playingItemAliasFields {
		value, err := normalizeAliasField(query, body, field.name, field.kind)
		if err != nil {
			return nil, err
		}
		if value != nil {
			fields[field.name] = value
		}
	}
	return fields, nil
}

// normalizeAliasField reads one field from the query and/or the JSON body.
func normalizeAliasField(query url.Values, body map[string]any, name string, kind playingItemAliasFieldKind) (any, *aliasNormalizeError) {
	queryRaw, hasQuery, conflict := aliasQueryRaw(query, name)
	if conflict {
		return nil, &aliasNormalizeError{status: http.StatusBadRequest, message: name + " is supplied with conflicting values"}
	}
	bodyRaw, hasBody := aliasBodyRaw(body, name)
	if !hasQuery && !hasBody {
		return nil, nil
	}
	var queryValueParsed, bodyValueParsed any
	if hasQuery {
		parsed, err := parseAliasFieldValue(queryRaw, kind)
		if err != nil {
			return nil, &aliasNormalizeError{status: http.StatusBadRequest, message: name + " " + err.Error()}
		}
		queryValueParsed = parsed
	}
	if hasBody {
		parsed, err := parseAliasFieldValue(bodyRaw, kind)
		if err != nil {
			return nil, &aliasNormalizeError{status: http.StatusBadRequest, message: name + " " + err.Error()}
		}
		bodyValueParsed = parsed
	}
	if hasQuery && hasBody {
		if !aliasValuesEqual(queryValueParsed, bodyValueParsed) {
			return nil, &aliasNormalizeError{status: http.StatusBadRequest, message: name + " conflicts between the query and the JSON body"}
		}
		return queryValueParsed, nil
	}
	if hasQuery {
		return queryValueParsed, nil
	}
	return bodyValueParsed, nil
}

// aliasQueryRaw reads one scalar query value. Repeated copies are allowed only
// when they agree; empty values count as absent so a client that serialises an
// unset field as an empty parameter keeps the field missing.
func aliasQueryRaw(query url.Values, name string) (string, bool, bool) {
	key := queryKey(query, name)
	if key == "" {
		return "", false, false
	}
	first := ""
	found := false
	for _, raw := range query[key] {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if !found {
			first, found = raw, true
			continue
		}
		if raw != first {
			return "", true, true
		}
	}
	return first, found, false
}

// aliasBodyRaw reads one JSON body field case-insensitively. A null value counts
// as absent.
func aliasBodyRaw(body map[string]any, name string) (any, bool) {
	if body == nil {
		return nil, false
	}
	raw, ok := body[name]
	if !ok {
		for key, value := range body {
			if strings.EqualFold(key, name) {
				raw, ok = value, true
				break
			}
		}
	}
	if !ok || raw == nil {
		return nil, false
	}
	return raw, true
}

// parseAliasFieldValue converts one raw query/body value to the documented type.
// Query values arrive as strings; JSON values may already carry their type. A
// JSON string holding a number or boolean is accepted because clients serialise
// legacy fields inconsistently, but a value that does not parse is rejected.
func parseAliasFieldValue(raw any, kind playingItemAliasFieldKind) (any, error) {
	switch kind {
	case aliasFieldString:
		text, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		return strings.TrimSpace(text), nil
	case aliasFieldBool:
		switch typed := raw.(type) {
		case bool:
			return typed, nil
		case float64:
			if typed == 1 {
				return true, nil
			}
			if typed == 0 {
				return false, nil
			}
		case string:
			switch strings.ToLower(strings.TrimSpace(typed)) {
			case "true", "1":
				return true, nil
			case "false", "0":
				return false, nil
			}
		}
		return nil, fmt.Errorf("must be a boolean")
	case aliasFieldInt:
		switch typed := raw.(type) {
		case float64:
			if typed != math.Trunc(typed) {
				return nil, fmt.Errorf("must be an integer")
			}
			return int64(typed), nil
		case int64:
			return typed, nil
		case string:
			parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("must be an integer")
			}
			return parsed, nil
		}
		return nil, fmt.Errorf("must be an integer")
	case aliasFieldFloat:
		switch typed := raw.(type) {
		case float64:
			return typed, nil
		case int64:
			return float64(typed), nil
		case string:
			parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
			if err != nil {
				return nil, fmt.Errorf("must be a number")
			}
			return parsed, nil
		}
		return nil, fmt.Errorf("must be a number")
	}
	return nil, fmt.Errorf("has an unsupported type")
}

// aliasValuesEqual reports whether two normalized field values express the same
// value, so the query/body conflict check compares meanings rather than spellings.
func aliasValuesEqual(a, b any) bool {
	switch left := a.(type) {
	case string:
		right, ok := b.(string)
		return ok && left == right
	case int64:
		right, ok := b.(int64)
		return ok && left == right
	case float64:
		right, ok := b.(float64)
		return ok && left == right
	case bool:
		right, ok := b.(bool)
		return ok && left == right
	}
	return false
}
