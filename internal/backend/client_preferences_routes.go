package backend

// Client preference routes (execution package A, §11).
//
// Emby clients read and write their per-account UI state through two API
// families:
//
//	GET/POST /DisplayPreferences/{id}?UserId=&Client=   one object per target
//	GET/POST /UserSettings/{userId}[/Partial]           one dictionary per user
//
// None of these requests carries a physical upstream target: they describe how
// the client lays out the content EIO already returned, so they are answered
// from the local store (client_preferences_store.go) and never forwarded to the
// shared upstream account. The local account and client name are the key: the
// identity comes from the authenticated request context, an identity restated in
// the path/query/body must agree with it, and a library or container target must
// be a visible virtual item of the current account.
//
// Error semantics follow the ticket: 401 unauthenticated (requireAuth), 403 for
// an identity or target that belongs to someone else, 415 for a recognized but
// unsupported payload type, 400 for invalid/contradictory JSON, 503 when the
// local store is unavailable so the client never believes a write succeeded.
// Reads answer private, no-store.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const (
	// maxClientPreferenceBodyBytes bounds one preference request. Real client
	// payloads are a few kilobytes; the ceiling only stops an unbounded body
	// from becoming an unbounded database row.
	maxClientPreferenceBodyBytes = 64 << 10
	// maxClientPreferenceStoredBytes bounds one stored payload after
	// normalization, matching the accepted request size.
	maxClientPreferenceStoredBytes = 64 << 10
	// maxClientPreferenceTargetIDLength bounds the DisplayPreferences target
	// identifier. Virtual item IDs are 32 hex characters, client-defined global
	// names are short.
	maxClientPreferenceTargetIDLength = 128
	// maxClientPreferenceClientNameLength bounds the client name used as a key
	// component.
	maxClientPreferenceClientNameLength = 64
	// maxDisplayPreferenceTextLength bounds the textual DisplayPreferences
	// fields a client may store (ViewType, SortBy, ...).
	maxDisplayPreferenceTextLength = 64
	// maxDisplayPreferenceCustomPrefs bounds how many CustomPrefs entries one
	// DisplayPreferences object may hold.
	maxDisplayPreferenceCustomPrefs = 64
	// maxDisplayPreferenceCustomPrefKeyLength and ValueLength bound each
	// CustomPrefs pair.
	maxDisplayPreferenceCustomPrefKeyLength   = 64
	maxDisplayPreferenceCustomPrefValueLength = 1024
	// maxDisplayPreferenceImageSize bounds PrimaryImageWidth/Height.
	maxDisplayPreferenceImageSize = 10000
	// maxUserSettingsKeys bounds the dictionary size of the user settings
	// object.
	maxUserSettingsKeys = 128
	// maxUserSettingsHomeSections bounds the layout list.
	maxUserSettingsHomeSections = 64
	// maxUserSettingsSectionNameLength bounds a section name/type.
	maxUserSettingsSectionNameLength = 96
	// maxUserSettingsDictionaryKeys bounds the nested Screensaver/Playback
	// dictionaries.
	maxUserSettingsDictionaryKeys = 32
	// maxClientPreferenceStringLength bounds one stored string value.
	maxClientPreferenceStringLength = 2048
	// clientPreferenceDefaultClient is the client name used when the request
	// carries none. Emby clients normally send Client=emby (or their own name);
	// this only keeps the key component non-empty.
	clientPreferenceDefaultClient = "emby"
	// clientPreferenceUserSettingsTarget is the fixed target_id of the user
	// settings dictionary row.
	clientPreferenceUserSettingsTarget = "usersettings"
	// clientPreferenceUserSettingsClient is the client component of the user
	// settings row. /UserSettings carries no Client parameter, so the dictionary
	// is per account, not per client.
	clientPreferenceUserSettingsClient = ""
)

// clientPreferenceItemIDPattern matches a virtual item ID minted by the ID
// store: randomHex(16) is 32 lower-case hex characters. A target that looks
// like one must resolve, otherwise it is an unknown/unauthorized item rather
// than a client-defined global name.
var clientPreferenceItemIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

// displayPreferencesGlobalIDs are the well-known global DisplayPreferences
// identifiers clients use without a library scope. "usersettings" is the
// documented sample the client requests at startup; the rest are the common
// Emby client names observed in the public API surface. They are matched
// case-insensitively and stored in lower case.
var displayPreferencesGlobalIDs = map[string]struct{}{
	"usersettings": {},
	"emby":         {},
	"web":          {},
	"webplayer":    {},
	"dashboard":    {},
	"home":         {},
	"library":      {},
	"eio":          {},
}

// registerClientPreferencesRoutes wires the two preference families. The
// patterns are exact: a sub-path that is not one of these falls through to the
// existing fallback policy instead of being read as a preference write.
func (a *App) registerClientPreferencesRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /DisplayPreferences/{id}", a.withContext(a.requireAuth(a.handleDisplayPreferencesGet)))
	mux.HandleFunc("POST /DisplayPreferences/{id}", a.withContext(a.requireAuth(a.handleDisplayPreferencesPost)))
	mux.HandleFunc("POST /DisplayPreferences/{id}/Partial", a.withContext(a.requireAuth(a.handleDisplayPreferencesPartial)))
	mux.HandleFunc("GET /UserSettings/{userId}", a.withContext(a.requireAuth(a.handleUserSettingsGet)))
	mux.HandleFunc("POST /UserSettings/{userId}", a.withContext(a.requireAuth(a.handleUserSettingsPost)))
	mux.HandleFunc("POST /UserSettings/{userId}/Partial", a.withContext(a.requireAuth(a.handleUserSettingsPartial)))
}

// clientPreferenceRequestError carries the contract answer out of a merge
// closure running inside the store transaction. Any other error from the store
// is a storage failure (503).
type clientPreferenceRequestError struct {
	status  int
	message string
}

func (e *clientPreferenceRequestError) Error() string { return e.message }

// checkPreferencesIdentity validates the local account identity of a preference
// request. The stable local user ID returned is the authenticated account, never
// a value supplied by the client; path/query/body restatements are checked
// against the same aliases the session compatibility routes use (the current
// user plus the legacy global proxy user ID older clients still hold).
//
// A path identity of another account answers 403 (it names a resource the
// caller may not act as); a query/body restatement that contradicts the
// authenticated identity answers 400 (the request is self-contradictory).
func (a *App) checkPreferencesIdentity(reqCtx *RequestContext, pathUserID string, query url.Values, body map[string]any) (userID string, status int, message string) {
	if reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.ProxyUser.UserID == "" {
		return "", http.StatusUnauthorized, "Authentication required"
	}
	aliases := sessionCompatUserAliases(reqCtx)
	if pathUserID != "" && !matchesSessionCompatUser(pathUserID, aliases) {
		return "", http.StatusForbidden, "Access denied"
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
			return "", http.StatusBadRequest, "UserId does not match the authenticated user"
		}
	}
	return reqCtx.ProxyUser.UserID, 0, ""
}

// clientPreferenceClientName resolves the client key component. The query
// parameter wins (the documented DisplayPreferences form), then the client's own
// identity header, then a stable default so an old client cannot create an empty
// key component. An unprintable or oversized name is refused.
func clientPreferenceClientName(r *http.Request, body map[string]any) (string, bool) {
	candidates := []string{
		queryValue(r.URL.Query(), "Client"),
		jsonStringField(body, "Client"),
		r.Header.Get("X-Emby-Client"),
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		return normalizePreferenceIdentifier(candidate, maxClientPreferenceClientNameLength)
	}
	return clientPreferenceDefaultClient, true
}

// normalizePreferenceIdentifier accepts a bounded client name. Emby clients
// send display names containing spaces and punctuation ("Emby for Android"), so
// the rule only excludes control characters, separators, quotes and markup: the
// value is a SQL key component and is echoed back inside the preference DTO, and
// nothing beyond that is inferred from it.
func normalizePreferenceIdentifier(value string, maxLength int) (string, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || len(trimmed) > maxLength {
		return "", false
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || r == '"' || r == '<' || r == '>' || r == '/' || r == '\\' {
			return "", false
		}
	}
	return trimmed, true
}

// readClientPreferenceBody reads one bounded preference body and enforces the
// media types the contract recognizes. JSON and octet-stream (the documented
// Partial payload form) are accepted; a recognized but unimplemented type is
// 415, an oversized body is 413.
func readClientPreferenceBody(r *http.Request) ([]byte, int, string) {
	if r.ContentLength > maxClientPreferenceBodyBytes {
		return nil, http.StatusRequestEntityTooLarge, "Client preference payload is too large"
	}
	if contentType := strings.TrimSpace(r.Header.Get("Content-Type")); contentType != "" {
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil {
			return nil, http.StatusUnsupportedMediaType, "Unsupported Content-Type"
		}
		switch strings.ToLower(mediaType) {
		case "application/json", "text/json", "application/octet-stream", "text/plain":
		default:
			return nil, http.StatusUnsupportedMediaType, "Unsupported Content-Type"
		}
	}
	if r.Body == nil {
		return nil, 0, ""
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxClientPreferenceBodyBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, "Invalid request body"
	}
	if len(raw) > maxClientPreferenceBodyBytes {
		return nil, http.StatusRequestEntityTooLarge, "Client preference payload is too large"
	}
	return raw, 0, ""
}

// decodeClientPreferenceObject decodes a JSON object body. Empty bodies are an
// empty object (a write with no fields is a well-formed no-op). Valid JSON that
// is not an object is a recognized but unsupported payload type (415); bytes
// that are not JSON at all are a malformed request (400).
func decodeClientPreferenceObject(raw []byte) (map[string]any, int, string) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, 0, ""
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, http.StatusBadRequest, "Invalid JSON body"
	}
	object, ok := decoded.(map[string]any)
	if !ok {
		return nil, http.StatusUnsupportedMediaType, "Unsupported preference payload type"
	}
	return object, 0, ""
}

// decodeUserSettingsFullBody is the dedicated full-write decoder. The official
// contract describes the full POST body as an array while the observed GET shape
// is a dictionary, so a full write accepts either an object or an array of
// {Key,Value} pairs and normalizes both to the dictionary. Anything else is a
// recognized but unsupported payload type.
func decodeUserSettingsFullBody(raw []byte) (map[string]any, int, string) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, 0, ""
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, http.StatusBadRequest, "Invalid JSON body"
	}
	switch typed := decoded.(type) {
	case map[string]any:
		return typed, 0, ""
	case []any:
		settings := make(map[string]any, len(typed))
		for _, element := range typed {
			pair, ok := element.(map[string]any)
			if !ok {
				return nil, http.StatusUnsupportedMediaType, "Unsupported user settings payload type"
			}
			key := jsonStringField(pair, "Key")
			if key == "" {
				key = jsonStringField(pair, "Name")
			}
			if key == "" {
				return nil, http.StatusBadRequest, "User settings entry has no Key"
			}
			value, hasValue := pair["Value"]
			if !hasValue {
				value, hasValue = pair["value"]
			}
			if hasValue {
				settings[key] = value
			}
		}
		return settings, 0, ""
	default:
		return nil, http.StatusUnsupportedMediaType, "Unsupported user settings payload type"
	}
}

// writeClientPreferenceJSON writes a preference response with the private,
// no-store caching contract.
func writeClientPreferenceJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, status, payload)
}

// writeClientPreferenceEmptySuccess answers a successful write with the
// documented empty 200 (no body) and the same no-store contract.
func writeClientPreferenceEmptySuccess(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(http.StatusOK)
}

// writeClientPreferenceFailure answers an identity/target/decoding failure.
func writeClientPreferenceFailure(w http.ResponseWriter, status int, message string) {
	writeClientPreferenceJSON(w, status, map[string]any{"message": message})
}

// writeClientPreferencesUnavailable answers a store that could not be used. A
// write must never look saved, so both reads and writes fail explicitly.
func writeClientPreferencesUnavailable(w http.ResponseWriter) {
	writeClientPreferenceJSON(w, http.StatusServiceUnavailable, map[string]any{
		"message": "Client preferences storage is unavailable",
		"code":    "ClientPreferencesUnavailable",
	})
}

// decodeStoredPreference decodes one stored JSON payload into a generic value.
func decodeStoredPreference(record *clientPreferenceRecord) (any, error) {
	if record == nil {
		return nil, nil
	}
	var decoded any
	if err := json.Unmarshal(record.JSON, &decoded); err != nil {
		return nil, fmt.Errorf("stored client preference is not valid JSON: %w", err)
	}
	return decoded, nil
}

// checkDisplayPreferencesTarget validates the {id} path segment. A well-known
// global name is accepted as is. A virtual item ID must resolve to a replica the
// current account may use and must not be an item hidden by the current account;
// an unknown item is 404, an unauthorized one 403 and an offline one 503. Other
// bounded client-defined names are stored as global keys.
func (a *App) checkDisplayPreferencesTarget(reqCtx *RequestContext, rawID string) (targetID string, status int, message string) {
	trimmed := strings.TrimSpace(rawID)
	if trimmed == "" {
		return "", http.StatusBadRequest, "DisplayPreferences id is required"
	}
	if len(trimmed) > maxClientPreferenceTargetIDLength {
		return "", http.StatusBadRequest, "DisplayPreferences id is too long"
	}
	if !preferencePathIdentifierSafe(trimmed) {
		return "", http.StatusBadRequest, "DisplayPreferences id contains unsupported characters"
	}
	canonical := strings.ToLower(trimmed)
	if _, ok := displayPreferencesGlobalIDs[canonical]; ok {
		return canonical, 0, ""
	}
	if clientPreferenceItemIDPattern.MatchString(canonical) {
		resolved, routeStatus := a.resolveRouteForRequest(reqCtx, canonical)
		if routeStatus != 0 {
			switch routeStatus {
			case http.StatusNotFound:
				return "", http.StatusNotFound, "Item not found"
			case http.StatusForbidden:
				return "", http.StatusForbidden, "Content not available for this account"
			default:
				return "", http.StatusServiceUnavailable, "No available replica of this item is online"
			}
		}
		hidden := a.hiddenLibrariesFor(reqCtx)
		if libraries, ok := hidden[resolved.ServerID]; ok {
			if _, isHidden := libraries[resolved.OriginalID]; isHidden {
				// The item is a library the account hid. Answering not-found
				// keeps the hidden library indistinguishable from a missing one.
				return "", http.StatusNotFound, "Item not found"
			}
		}
		return canonical, 0, ""
	}
	return canonical, 0, ""
}

// preferencePathIdentifierSafe reports whether a path identifier consists of
// printable, non-separator characters.
func preferencePathIdentifierSafe(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '"' || r == '<' || r == '>' {
			return false
		}
	}
	return true
}

// handleDisplayPreferencesGet answers GET /DisplayPreferences/{id}.
func (a *App) handleDisplayPreferencesGet(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	query := r.URL.Query()
	userID, status, message := a.checkPreferencesIdentity(reqCtx, "", query, nil)
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	targetID, status, message := a.checkDisplayPreferencesTarget(reqCtx, r.PathValue("id"))
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	client, ok := clientPreferenceClientName(r, nil)
	if !ok {
		writeClientPreferenceFailure(w, http.StatusBadRequest, "Client name is invalid")
		return
	}
	if a.ClientPreferences == nil {
		writeClientPreferencesUnavailable(w)
		return
	}
	record, err := a.ClientPreferences.Get(userID, clientPreferenceNamespaceDisplay, targetID, client)
	if err != nil {
		a.logClientPreferenceStoreError("read", err)
		writeClientPreferencesUnavailable(w)
		return
	}
	payload := displayPreferencesDefaults(targetID, client)
	if record != nil {
		stored, err := decodeStoredPreference(record)
		if err != nil {
			a.logClientPreferenceStoreError("decode", err)
			writeClientPreferencesUnavailable(w)
			return
		}
		if storedObject, ok := stored.(map[string]any); ok {
			mergePreferenceObject(payload, storedObject)
		}
	}
	// The identity of the object is the request, not whatever a corrupted or
	// old row might carry: the client asked for this target under this name.
	payload["Id"] = targetID
	payload["Client"] = client
	writeClientPreferenceJSON(w, http.StatusOK, payload)
}

// handleDisplayPreferencesPost answers the full POST. The body is a complete
// DisplayPreferences object; the response is the documented empty 200.
func (a *App) handleDisplayPreferencesPost(w http.ResponseWriter, r *http.Request) {
	a.writeDisplayPreferences(w, r, false)
}

// handleDisplayPreferencesPartial answers the JSON-patch form. The merge runs
// inside the store transaction so the stored revision it replaces is the one it
// was based on.
func (a *App) handleDisplayPreferencesPartial(w http.ResponseWriter, r *http.Request) {
	a.writeDisplayPreferences(w, r, true)
}

func (a *App) writeDisplayPreferences(w http.ResponseWriter, r *http.Request, partial bool) {
	reqCtx := requestContextFrom(r.Context())
	query := r.URL.Query()
	raw, status, message := readClientPreferenceBody(r)
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	body, status, message := decodeClientPreferenceObject(raw)
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	userID, status, message := a.checkPreferencesIdentity(reqCtx, "", query, body)
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	targetID, status, message := a.checkDisplayPreferencesTarget(reqCtx, r.PathValue("id"))
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	client, ok := clientPreferenceClientName(r, body)
	if !ok {
		writeClientPreferenceFailure(w, http.StatusBadRequest, "Client name is invalid")
		return
	}
	if a.ClientPreferences == nil {
		writeClientPreferencesUnavailable(w)
		return
	}
	if partial {
		_, err := a.ClientPreferences.Patch(userID, clientPreferenceNamespaceDisplay, targetID, client,
			func(old []byte, found bool) ([]byte, error) {
				base := displayPreferencesDefaults(targetID, client)
				if found {
					var stored any
					if err := json.Unmarshal(old, &stored); err == nil {
						if storedObject, ok := stored.(map[string]any); ok {
							mergePreferenceObject(base, storedObject)
						}
					}
				}
				mergePreferencePatch(base, body)
				normalized, status, message := normalizeDisplayPreferences(base, targetID, client)
				if status != 0 {
					return nil, &clientPreferenceRequestError{status: status, message: message}
				}
				return json.Marshal(normalized)
			})
		a.finishClientPreferenceWrite(w, err)
		return
	}
	normalized, status, message := normalizeDisplayPreferences(body, targetID, client)
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	payload, err := json.Marshal(normalized)
	if err != nil {
		writeClientPreferenceFailure(w, http.StatusBadRequest, "Client preference payload is invalid")
		return
	}
	_, err = a.ClientPreferences.Replace(userID, clientPreferenceNamespaceDisplay, targetID, client, payload)
	a.finishClientPreferenceWrite(w, err)
}

// finishClientPreferenceWrite answers the write result: an empty 200 on commit,
// the request error for a rejected merge, and 503 for a storage failure.
func (a *App) finishClientPreferenceWrite(w http.ResponseWriter, err error) {
	if err == nil {
		writeClientPreferenceEmptySuccess(w)
		return
	}
	var requestError *clientPreferenceRequestError
	if errors.As(err, &requestError) {
		writeClientPreferenceFailure(w, requestError.status, requestError.message)
		return
	}
	a.logClientPreferenceStoreError("write", err)
	writeClientPreferencesUnavailable(w)
}

// logClientPreferenceStoreError records a storage failure with the operation
// name only: the key values are per-account identities and the payload may hold
// user layout data, so neither is logged.
func (a *App) logClientPreferenceStoreError(operation string, err error) {
	if a.Logger == nil {
		return
	}
	a.Logger.Warnf("client preferences: %s failed: %v", operation, err)
}

// handleUserSettingsGet answers GET /UserSettings/{userId}.
func (a *App) handleUserSettingsGet(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	userID, status, message := a.checkPreferencesIdentity(reqCtx, r.PathValue("userId"), r.URL.Query(), nil)
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	if a.ClientPreferences == nil {
		writeClientPreferencesUnavailable(w)
		return
	}
	record, err := a.ClientPreferences.Get(userID, clientPreferenceNamespaceUser, clientPreferenceUserSettingsTarget, clientPreferenceUserSettingsClient)
	if err != nil {
		a.logClientPreferenceStoreError("read", err)
		writeClientPreferencesUnavailable(w)
		return
	}
	payload := userSettingsDefaults()
	if record != nil {
		stored, err := decodeStoredPreference(record)
		if err != nil {
			a.logClientPreferenceStoreError("decode", err)
			writeClientPreferencesUnavailable(w)
			return
		}
		if storedObject, ok := stored.(map[string]any); ok {
			mergePreferenceObject(payload, storedObject)
			a.pruneHomeSectionsForRead(reqCtx, payload)
		}
	}
	writeClientPreferenceJSON(w, http.StatusOK, payload)
}

// handleUserSettingsPost answers the full POST: the body replaces the stored
// dictionary.
func (a *App) handleUserSettingsPost(w http.ResponseWriter, r *http.Request) {
	a.writeUserSettings(w, r, false)
}

// handleUserSettingsPartial answers a JSON field patch of the dictionary.
func (a *App) handleUserSettingsPartial(w http.ResponseWriter, r *http.Request) {
	a.writeUserSettings(w, r, true)
}

func (a *App) writeUserSettings(w http.ResponseWriter, r *http.Request, partial bool) {
	reqCtx := requestContextFrom(r.Context())
	raw, status, message := readClientPreferenceBody(r)
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	var patch map[string]any
	if partial {
		patch, status, message = decodeClientPreferenceObject(raw)
	} else {
		patch, status, message = decodeUserSettingsFullBody(raw)
	}
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	userID, status, message := a.checkPreferencesIdentity(reqCtx, r.PathValue("userId"), r.URL.Query(), patch)
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	if a.ClientPreferences == nil {
		writeClientPreferencesUnavailable(w)
		return
	}
	if partial {
		_, err := a.ClientPreferences.Patch(userID, clientPreferenceNamespaceUser, clientPreferenceUserSettingsTarget,
			clientPreferenceUserSettingsClient, func(old []byte, found bool) ([]byte, error) {
				base := userSettingsDefaults()
				if found {
					var stored any
					if err := json.Unmarshal(old, &stored); err == nil {
						if storedObject, ok := stored.(map[string]any); ok {
							mergePreferenceObject(base, storedObject)
						}
					}
				}
				mergePreferencePatch(base, patch)
				normalized, status, message := a.normalizeUserSettings(reqCtx, base)
				if status != 0 {
					return nil, &clientPreferenceRequestError{status: status, message: message}
				}
				return json.Marshal(normalized)
			})
		a.finishClientPreferenceWrite(w, err)
		return
	}
	normalized, status, message := a.normalizeUserSettings(reqCtx, patch)
	if status != 0 {
		writeClientPreferenceFailure(w, status, message)
		return
	}
	payload, err := json.Marshal(normalized)
	if err != nil {
		writeClientPreferenceFailure(w, http.StatusBadRequest, "User settings payload is invalid")
		return
	}
	_, err = a.ClientPreferences.Replace(userID, clientPreferenceNamespaceUser, clientPreferenceUserSettingsTarget,
		clientPreferenceUserSettingsClient, payload)
	a.finishClientPreferenceWrite(w, err)
}
