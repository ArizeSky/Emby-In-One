package backend

// Validation and normalization of the client preference payloads: the
// DisplayPreferences object (bounded fields, a string CustomPrefs dictionary, a
// few client-specific scalars) and the UserSettings dictionary (typed
// HomeSections/Screensaver/Playback entries plus bounded forward-compatible
// keys). Keeping this next to, but separate from, the HTTP handlers makes the
// merge rules for a partial write reviewable in one place.
//
// Nothing here talks to an upstream: a layout reference is only checked against
// the local ID store and the account's local grants/hidden-library config. The
// helpers return the ticket's contract status so the handlers stay free of
// validation details.

import (
	"encoding/json"
	"net/http"
	"strings"
)

// displayPreferencesDefaults builds the object a DisplayPreferences GET returns
// when nothing is stored yet. The default distinguishes an object (the DTO), a
// dictionary (CustomPrefs) and an empty array (none at this level) so a client
// that decodes strictly always receives the documented types.
func displayPreferencesDefaults(targetID, client string) map[string]any {
	return map[string]any{
		"Id":          targetID,
		"Client":      client,
		"CustomPrefs": map[string]any{},
	}
}

// normalizeDisplayPreferences validates one complete DisplayPreferences object
// and returns the canonical form that is stored and served. Known fields are
// type-checked; unknown fields are preserved only as bounded JSON without HTML,
// URLs or credentials, because the preference DTO is not a place to store an
// address or executable configuration.
func normalizeDisplayPreferences(input map[string]any, targetID, client string) (map[string]any, int, string) {
	normalized := displayPreferencesDefaults(targetID, client)
	for key, raw := range input {
		if raw == nil {
			continue
		}
		canonical, known := canonicalDisplayPreferenceField(key)
		if !known {
			if message := validateBoundedPreferenceValue(raw); message != "" {
				return nil, http.StatusBadRequest, message
			}
			if !preferenceFieldNameSafe(key) {
				return nil, http.StatusBadRequest, "Unsupported DisplayPreferences field name"
			}
			normalized[key] = raw
			continue
		}
		switch canonical {
		case "Id", "Client":
			// Echoed identity fields are overwritten by the request identity.
		case "CustomPrefs":
			prefs, status, message := normalizeCustomPrefs(raw)
			if status != 0 {
				return nil, status, message
			}
			normalized["CustomPrefs"] = prefs
		case "RememberIndexing", "RememberSorting", "ShowBackdrop", "ShowSidebar":
			value, ok := raw.(bool)
			if !ok {
				return nil, http.StatusBadRequest, canonical + " must be a boolean"
			}
			normalized[canonical] = value
		case "PrimaryImageWidth", "PrimaryImageHeight":
			value, ok := preferenceIntValue(raw, maxDisplayPreferenceImageSize)
			if !ok {
				return nil, http.StatusBadRequest, canonical + " must be a bounded integer"
			}
			normalized[canonical] = value
		case "SortOrder":
			text, ok := raw.(string)
			if !ok {
				return nil, http.StatusBadRequest, canonical + " must be a string"
			}
			switch strings.ToLower(strings.TrimSpace(text)) {
			case "ascending":
				normalized[canonical] = "Ascending"
			case "descending":
				normalized[canonical] = "Descending"
			default:
				return nil, http.StatusBadRequest, canonical + " must be Ascending or Descending"
			}
		default:
			text, ok := raw.(string)
			if !ok {
				return nil, http.StatusBadRequest, canonical + " must be a string"
			}
			if message := validatePreferenceText(text, maxDisplayPreferenceTextLength); message != "" {
				return nil, http.StatusBadRequest, canonical + ": " + message
			}
			normalized[canonical] = text
		}
	}
	if size, ok := preferenceMarshalSize(normalized); !ok || size > maxClientPreferenceStoredBytes {
		return nil, http.StatusBadRequest, "Client preference payload is too large"
	}
	return normalized, 0, ""
}

// canonicalDisplayPreferenceField maps a case-insensitive documented
// DisplayPreferences field to its canonical spelling. Unknown fields are
// reported as not known so they take the bounded pass-through path.
func canonicalDisplayPreferenceField(key string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "id":
		return "Id", true
	case "client":
		return "Client", true
	case "customprefs":
		return "CustomPrefs", true
	case "viewtype":
		return "ViewType", true
	case "sortby":
		return "SortBy", true
	case "sortorder":
		return "SortOrder", true
	case "indexby":
		return "IndexBy", true
	case "scrolldirection":
		return "ScrollDirection", true
	case "rememberindexing":
		return "RememberIndexing", true
	case "remembersorting":
		return "RememberSorting", true
	case "showbackdrop":
		return "ShowBackdrop", true
	case "showsidebar":
		return "ShowSidebar", true
	case "primaryimagewidth":
		return "PrimaryImageWidth", true
	case "primaryimageheight":
		return "PrimaryImageHeight", true
	}
	return "", false
}

// normalizeCustomPrefs validates the bounded string dictionary.
func normalizeCustomPrefs(raw any) (map[string]any, int, string) {
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, http.StatusBadRequest, "CustomPrefs must be an object"
	}
	if len(object) > maxDisplayPreferenceCustomPrefs {
		return nil, http.StatusBadRequest, "CustomPrefs has too many entries"
	}
	prefs := make(map[string]any, len(object))
	for key, value := range object {
		if len(key) == 0 || len(key) > maxDisplayPreferenceCustomPrefKeyLength || !preferenceFieldNameSafe(key) {
			return nil, http.StatusBadRequest, "CustomPrefs contains an invalid key"
		}
		text, ok := value.(string)
		if !ok {
			return nil, http.StatusBadRequest, "CustomPrefs values must be strings"
		}
		if len(text) > maxDisplayPreferenceCustomPrefValueLength || containsControlCharacters(text) {
			return nil, http.StatusBadRequest, "CustomPrefs value is too large or contains control characters"
		}
		prefs[key] = text
	}
	return prefs, 0, ""
}

// mergePreferenceObject copies stored fields over a defaults map, one level
// deep. Stored rows were validated on write, but an old or hand-edited row must
// not be able to replace the output shape with a non-object value.
func mergePreferenceObject(target, stored map[string]any) {
	for key, value := range stored {
		if !preferenceFieldNameSafe(key) {
			continue
		}
		target[key] = value
	}
}

// mergePreferencePatch applies one patch object over a base object. CustomPrefs
// is merged per entry (a patch that sets one preference must not erase the
// others); every other field is replaced wholesale. Existing case variants of a
// patched key are removed so a client that changes its casing cannot create two
// fields that mean the same thing.
func mergePreferencePatch(base, patch map[string]any) {
	for key, value := range patch {
		canonical, known := canonicalDisplayPreferenceField(key)
		if !known {
			canonical = key
		}
		if canonical == "CustomPrefs" {
			existing, _ := base["CustomPrefs"].(map[string]any)
			if existing == nil {
				existing = map[string]any{}
			}
			deleteCaseInsensitive(base, "CustomPrefs")
			if patchPrefs, ok := value.(map[string]any); ok {
				for prefKey, prefValue := range patchPrefs {
					existing[prefKey] = prefValue
				}
			} else {
				existing = map[string]any{}
			}
			base["CustomPrefs"] = existing
			continue
		}
		deleteCaseInsensitive(base, canonical)
		base[canonical] = value
	}
}

// deleteCaseInsensitive removes every spelling of a field name from the object.
func deleteCaseInsensitive(object map[string]any, name string) {
	for key := range object {
		if strings.EqualFold(key, name) {
			delete(object, key)
		}
	}
}

// preferenceIntValue accepts a JSON number that is a bounded non-negative
// integer. Numbers arrive as float64 from encoding/json.
func preferenceIntValue(raw any, max int) (int, bool) {
	switch typed := raw.(type) {
	case float64:
		if typed < 0 || typed != float64(int(typed)) || int(typed) > max {
			return 0, false
		}
		return int(typed), true
	case int:
		if typed < 0 || typed > max {
			return 0, false
		}
		return typed, true
	}
	return 0, false
}

// validatePreferenceText checks one bounded textual value.
func validatePreferenceText(text string, maxLength int) string {
	if len(text) > maxLength {
		return "value is too long"
	}
	if containsControlCharacters(text) {
		return "value contains control characters"
	}
	if strings.Contains(text, "<") || strings.Contains(text, "://") {
		return "value must not contain markup or an address"
	}
	return ""
}

// validateBoundedPreferenceValue bounds one unknown field's JSON value. It
// refuses HTML, URLs and credentials so the preference DTO cannot become a
// generic storage sink; scalars and small nested objects/arrays remain allowed
// for client-specific layout fields.
func validateBoundedPreferenceValue(raw any) string {
	switch typed := raw.(type) {
	case string:
		return validatePreferenceText(typed, maxClientPreferenceStringLength)
	case bool:
		return ""
	case float64:
		return ""
	case []any, map[string]any:
		size, ok := preferenceMarshalSize(typed)
		if !ok || size > maxClientPreferenceStoredBytes {
			return "value is too large"
		}
		if containsUnsafePreferenceStrings(typed) {
			return "value must not contain markup, addresses or credentials"
		}
		return ""
	default:
		return "value has an unsupported type"
	}
}

// containsUnsafePreferenceStrings walks a nested JSON value for markup, URLs or
// credential spellings. It is deliberately conservative: a layout preference
// has no legitimate reason to carry them.
func containsUnsafePreferenceStrings(raw any) bool {
	switch typed := raw.(type) {
	case string:
		lower := strings.ToLower(typed)
		return strings.Contains(typed, "<") ||
			strings.Contains(typed, "://") ||
			strings.Contains(lower, "api_key") ||
			strings.Contains(lower, "token") ||
			strings.Contains(lower, "password")
	case []any:
		for _, item := range typed {
			if containsUnsafePreferenceStrings(item) {
				return true
			}
		}
	case map[string]any:
		for key, value := range typed {
			if !preferenceFieldNameSafe(key) || containsUnsafePreferenceStrings(value) {
				return true
			}
		}
	}
	return false
}

// preferenceMarshalSize reports the JSON size of a value.
func preferenceMarshalSize(raw any) (int, bool) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return 0, false
	}
	return len(encoded), true
}

// preferenceFieldNameSafe restricts field names to printable characters that
// cannot introduce a separator or markup.
func preferenceFieldNameSafe(name string) bool {
	if name == "" || len(name) > maxClientPreferenceTargetIDLength {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '"' || r == '<' || r == '>' || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// containsControlCharacters reports whether a string carries a control byte.
func containsControlCharacters(text string) bool {
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// userSettingsDefaults builds the dictionary a UserSettings GET returns when
// nothing is stored: HomeSections is an empty array, Screensaver and Playback
// are empty dictionaries — the three default shapes the client decodes.
func userSettingsDefaults() map[string]any {
	return map[string]any{
		"HomeSections": []any{},
		"Screensaver":  map[string]any{},
		"Playback":     map[string]any{},
	}
}

// normalizeUserSettings validates one complete user settings dictionary. The
// documented fields are type-checked, HomeSections is pruned to the libraries
// this account can see, and unknown keys are kept bounded for forward
// compatibility.
func (a *App) normalizeUserSettings(reqCtx *RequestContext, input map[string]any) (map[string]any, int, string) {
	if len(input) > maxUserSettingsKeys {
		return nil, http.StatusBadRequest, "User settings has too many entries"
	}
	normalized := userSettingsDefaults()
	for key, raw := range input {
		if raw == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "homesections":
			sections, status, message := a.normalizeHomeSections(reqCtx, raw)
			if status != 0 {
				return nil, status, message
			}
			normalized["HomeSections"] = sections
		case "screensaver":
			dictionary, status, message := normalizeUserSettingsDictionary("Screensaver", raw)
			if status != 0 {
				return nil, status, message
			}
			normalized["Screensaver"] = dictionary
		case "playback":
			dictionary, status, message := normalizeUserSettingsDictionary("Playback", raw)
			if status != 0 {
				return nil, status, message
			}
			normalized["Playback"] = dictionary
		default:
			if !preferenceFieldNameSafe(key) || len(key) > maxDisplayPreferenceTextLength {
				return nil, http.StatusBadRequest, "User settings contains an invalid field name"
			}
			if message := validateBoundedPreferenceValue(raw); message != "" {
				return nil, http.StatusBadRequest, "User setting " + key + ": " + message
			}
			normalized[key] = raw
		}
	}
	if size, ok := preferenceMarshalSize(normalized); !ok || size > maxClientPreferenceStoredBytes {
		return nil, http.StatusBadRequest, "User settings payload is too large"
	}
	return normalized, 0, ""
}

// normalizeUserSettingsDictionary validates the bounded Screensaver/Playback
// dictionaries.
func normalizeUserSettingsDictionary(name string, raw any) (map[string]any, int, string) {
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, http.StatusUnsupportedMediaType, name + " must be an object"
	}
	if len(object) > maxUserSettingsDictionaryKeys {
		return nil, http.StatusBadRequest, name + " has too many entries"
	}
	dictionary := make(map[string]any, len(object))
	for key, value := range object {
		if !preferenceFieldNameSafe(key) || len(key) > maxDisplayPreferenceTextLength {
			return nil, http.StatusBadRequest, name + " contains an invalid key"
		}
		if message := validateBoundedPreferenceValue(value); message != "" {
			return nil, http.StatusBadRequest, name + "." + key + ": " + message
		}
		dictionary[key] = value
	}
	return dictionary, 0, ""
}

// normalizeHomeSections validates the layout list and prunes references to
// libraries the account cannot see. An entry is a section name or an object that
// names a library/container; the latter is kept only when its target is a
// visible virtual item of this account (an unknown, unauthorized or hidden
// target is dropped, a temporarily offline but confirmed target is kept).
func (a *App) normalizeHomeSections(reqCtx *RequestContext, raw any) ([]any, int, string) {
	sections, ok := raw.([]any)
	if !ok {
		return nil, http.StatusUnsupportedMediaType, "HomeSections must be an array"
	}
	if len(sections) > maxUserSettingsHomeSections {
		return nil, http.StatusBadRequest, "HomeSections has too many entries"
	}
	kept := make([]any, 0, len(sections))
	for _, entry := range sections {
		switch typed := entry.(type) {
		case string:
			if len(typed) > maxUserSettingsSectionNameLength || containsControlCharacters(typed) || strings.Contains(typed, "<") {
				return nil, http.StatusBadRequest, "HomeSections contains an invalid section name"
			}
			kept = append(kept, typed)
		case map[string]any:
			size, ok := preferenceMarshalSize(typed)
			if !ok || size > maxClientPreferenceStoredBytes {
				return nil, http.StatusBadRequest, "HomeSections entry is too large"
			}
			if !a.homeSectionEntryVisible(reqCtx, typed) {
				continue
			}
			kept = append(kept, typed)
		default:
			return nil, http.StatusBadRequest, "HomeSections entries must be strings or objects"
		}
	}
	return kept, 0, ""
}

// homeSectionEntryVisible reports whether a layout entry that references a
// virtual library/container may be persisted for this account. An entry without
// a library reference is a section type and is always allowed.
func (a *App) homeSectionEntryVisible(reqCtx *RequestContext, entry map[string]any) bool {
	reference := homeSectionLibraryReference(entry)
	if reference == "" || !clientPreferenceItemIDPattern.MatchString(strings.ToLower(reference)) {
		return true
	}
	visible, confirmed := a.clientPreferenceItemVisible(reqCtx, strings.ToLower(reference))
	return visible || !confirmed
}

// homeSectionLibraryReference reads the first library/container reference of a
// layout entry. Fields are matched case-insensitively.
func homeSectionLibraryReference(entry map[string]any) string {
	for _, name := range []string{"LibraryId", "libraryId", "ItemId", "itemId", "Id", "id"} {
		if value, ok := entry[name].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

// clientPreferenceItemVisible reports whether a virtual item is visible to the
// current account. confirmed=false means the target is known but currently
// unavailable (an offline replica), which keeps an already-owned reference
// instead of deleting it during a transient outage.
func (a *App) clientPreferenceItemVisible(reqCtx *RequestContext, virtualID string) (visible bool, confirmed bool) {
	resolved := a.IDStore.ResolveVirtualID(virtualID)
	if resolved == nil {
		return false, true
	}
	authorized := false
	for _, instance := range a.IDStore.PhysicalInstances(virtualID) {
		if !a.canUseAggregatedServer(reqCtx, instance.ServerID) {
			continue
		}
		authorized = true
		hidden := a.hiddenLibrariesFor(reqCtx)
		if libraries, ok := hidden[instance.ServerID]; ok {
			if _, isHidden := libraries[instance.OriginalID]; isHidden {
				return false, true
			}
		}
		if client := a.Upstream.ClientByID(instance.ServerID); client != nil && client.IsOnline() {
			return true, true
		}
	}
	if authorized {
		return false, false
	}
	return false, true
}

// pruneHomeSectionsForRead applies the same visibility rule to a stored
// HomeSections list before it is served: a library the account lost access to
// (or hid) is no longer returned, while a temporarily offline one is.
func (a *App) pruneHomeSectionsForRead(reqCtx *RequestContext, payload map[string]any) {
	raw, ok := payload["HomeSections"]
	if !ok {
		return
	}
	sections, ok := raw.([]any)
	if !ok {
		payload["HomeSections"] = []any{}
		return
	}
	kept := make([]any, 0, len(sections))
	for _, entry := range sections {
		object, ok := entry.(map[string]any)
		if !ok {
			kept = append(kept, entry)
			continue
		}
		if a.homeSectionEntryVisible(reqCtx, object) {
			kept = append(kept, object)
		}
	}
	payload["HomeSections"] = kept
}
