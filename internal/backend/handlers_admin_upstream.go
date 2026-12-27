package backend

import (
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"unicode"
)

type adminUpstreamInput struct {
	Name                      *string               `json:"name"`
	URL                       *string               `json:"url"`
	Username                  *string               `json:"username"`
	Password                  *string               `json:"password"`
	APIKey                    *string               `json:"apiKey"`
	AuthType                  *string               `json:"authType"`
	PlaybackMode              *string               `json:"playbackMode"`
	SpoofClient               *string               `json:"spoofClient"`
	FollowRedirects           *bool                 `json:"followRedirects"`
	ProxyID                   *string               `json:"proxyId"`
	PriorityMetadata          *bool                 `json:"priorityMetadata"`
	DirectRedirect            *bool                 `json:"directRedirect"`
	DirectImages              *bool                 `json:"directImages"`
	PagedScan                 *bool                 `json:"pagedScan"`
	CustomUserAgent           *string               `json:"customUserAgent"`
	CustomClient              *string               `json:"customClient"`
	CustomClientVersion       *string               `json:"customClientVersion"`
	CustomDeviceName          *string               `json:"customDeviceName"`
	CustomDeviceId            *string               `json:"customDeviceId"`
	MaxConcurrent             *int                  `json:"maxConcurrent"`
	StreamingURL              *string               `json:"streamingUrl"`
	StreamingURLs             *[]string             `json:"streamingUrls"`
	UAProfileID               *string               `json:"uaProfileId"`
	UAExpectedProfileRevision *uint64               `json:"uaExpectedProfileRevision"`
	ExpectedIdentityBinding   *adminIdentityBinding `json:"expectedIdentityBinding"`
	// ClearPassword removes the stored upstream password while keeping the
	// username (a blank Emby password is valid). The panel sends it only when the
	// operator explicitly asks to forget a saved secret (review AT-11).
	ClearPassword *bool `json:"clearPassword"`

	// Read-only list-row state the panel echoes back with the full edit form. It
	// is accepted so the strict unknown-field contract does not break the
	// supported panel interaction, but never applied (review AT-10).
	adminUpstreamPanelEcho
}

// adminIdentityBinding is the binding a panel saw when it opened an edit form. A
// resident-involved edit echoes it so the server can reject a stale save.
type adminIdentityBinding struct {
	SpoofClient string `json:"spoofClient"`
	UAProfileID string `json:"uaProfileId"`
}

func (a *App) handleAdminUpstreamCreate(w http.ResponseWriter, r *http.Request) {
	var body adminUpstreamInput
	if !decodeUpstreamInput(w, r, &body) {
		return
	}

	cfg := a.ConfigStore.Snapshot()
	draft := UpstreamConfig{FollowRedirects: true}
	applyAdminUpstreamInput(&draft, body, true)
	normalizeUpstream(&draft, len(cfg.Upstream), &cfg)
	if err := validateDisplayName("服务器名称", draft.Name, 100); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	// A double-clicked save used to create two entries for one server: each one
	// logs in, runs health checks and consumes a concurrency unit (review AT-1/A-5).
	if duplicateUpstream(cfg.Upstream, -1, draft) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "该服务器地址与凭据已存在", "conflict": true})
		return
	}
	if err := validateUpstreamDraft(r.Context(), draft); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var validation upstreamValidationResult
	if draft.SpoofClient != "resident" {
		var err error
		validation, err = a.validateUpstreamConnectivity(cfg, draft, len(cfg.Upstream), requestContextFrom(r.Context()))
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
	}
	a.adminMutationMu.Lock()
	defer a.adminMutationMu.Unlock()
	latest, _, valid := a.checkedUpstreamCommit(cfg, nil, draft)
	if !valid {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "服务器或代理配置已变更，请刷新后重试", "conflict": true})
		return
	}
	cfg = latest
	if draft.SpoofClient == "resident" {
		if a.uaLibraryUnavailable(w) {
			return
		}
		// A resident binding must pin the profile revision the panel saw:
		// without the premise a stale panel silently binds a profile that was
		// replaced or renamed elsewhere (execution plan §5.1).
		if body.UAExpectedProfileRevision == nil {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":    "缺少 uaExpectedProfileRevision，请刷新后重试",
				"conflict": true,
			})
			return
		}
		profile, ok := a.UALibrary.ResidentByID(draft.UAProfileID)
		if !ok {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "常驻 UA 不存在或已被删除", "conflict": true})
			return
		}
		if *body.UAExpectedProfileRevision != profile.Revision {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "常驻 UA 已被修改，请刷新后重试", "conflict": true})
			return
		}
		nextCfg := cfg
		nextCfg.Upstream = append(append([]UpstreamConfig(nil), cfg.Upstream...), draft)
		reconnecting, err := a.commitConfigForUAChanges(nextCfg, []string{draft.ID})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		online := false
		if client := a.Upstream.ClientByID(draft.ID); client != nil {
			online = client.IsOnline()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true, "index": len(cfg.Upstream), "name": draft.Name, "online": online,
			"affectedServerIds": []string{draft.ID}, "reconnectingServerIds": reconnecting,
		})
		return
	}
	nextCfg := cfg
	nextCfg.Upstream = append(append([]UpstreamConfig(nil), cfg.Upstream...), draft)
	if err := a.commitConfig(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	online := validation.Online
	if client := a.Upstream.GetClient(len(cfg.Upstream)); client != nil {
		online = client.IsOnline()
	}
	payload := map[string]any{"success": true, "index": len(cfg.Upstream), "name": draft.Name, "online": online}
	if validation.Warning != "" {
		payload["warning"] = validation.Warning
	}
	writeJSON(w, http.StatusOK, payload)
}

func parsePathUpstream(r *http.Request, cfg *Config) (int, *UpstreamConfig, bool) {
	id := r.PathValue("id")
	if id == "" {
		id = r.PathValue("index")
	}
	if id == "" {
		return -1, nil, false
	}
	for i := range cfg.Upstream {
		if cfg.Upstream[i].ID == id {
			return i, &cfg.Upstream[i], true
		}
	}
	if idx, err := strconv.Atoi(id); err == nil && idx >= 0 && idx < len(cfg.Upstream) {
		return idx, &cfg.Upstream[idx], true
	}
	return -1, nil, false
}

func (a *App) handleAdminUpstreamUpdate(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	index, existing, ok := parsePathUpstream(r, &cfg)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	var body adminUpstreamInput
	if !decodeUpstreamInput(w, r, &body) {
		return
	}

	draft := *existing
	draft.StreamingURLs = append([]string(nil), existing.StreamingURLs...)
	applyAdminUpstreamInput(&draft, body, false)
	draft.ID = existing.ID // Keep existing persistent ID
	normalizeUpstream(&draft, index, &cfg)
	if err := validateDisplayName("服务器名称", draft.Name, 100); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if upstreamInstanceKey(draft) != upstreamInstanceKey(*existing) && duplicateUpstream(cfg.Upstream, index, draft) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "该服务器地址与凭据已存在", "conflict": true})
		return
	}
	if err := validateUpstreamDraft(r.Context(), draft); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var validation upstreamValidationResult
	if existing.SpoofClient != "resident" && draft.SpoofClient != "resident" {
		var err error
		validation, err = a.validateUpstreamConnectivity(cfg, draft, index, requestContextFrom(r.Context()))
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
	}
	a.adminMutationMu.Lock()
	defer a.adminMutationMu.Unlock()
	latest, currentIndex, valid := a.checkedUpstreamCommit(cfg, existing, draft)
	if !valid {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "服务器或代理配置已变更，请刷新后重试", "conflict": true})
		return
	}
	cfg = latest
	index = currentIndex
	if existing.SpoofClient == "resident" || draft.SpoofClient == "resident" {
		// A resident-involved edit must echo the binding the panel saw and,
		// when resident is the target, the profile revision. Missing premises
		// return 409 rather than silently overwriting a binding changed
		// elsewhere (execution plan §5.1).
		if body.ExpectedIdentityBinding == nil {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":    "缺少 expectedIdentityBinding，请刷新后重试",
				"conflict": true,
			})
			return
		}
		if draft.SpoofClient == "resident" {
			if a.uaLibraryUnavailable(w) {
				return
			}
			if body.UAExpectedProfileRevision == nil {
				writeJSON(w, http.StatusConflict, map[string]any{
					"error":    "缺少 uaExpectedProfileRevision，请刷新后重试",
					"conflict": true,
				})
				return
			}
			profile, ok := a.UALibrary.ResidentByID(draft.UAProfileID)
			if !ok {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "常驻 UA 不存在或已被删除", "conflict": true})
				return
			}
			if *body.UAExpectedProfileRevision != profile.Revision {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "常驻 UA 已被修改，请刷新后重试", "conflict": true})
				return
			}
		}
		if existing.SpoofClient != body.ExpectedIdentityBinding.SpoofClient || existing.UAProfileID != body.ExpectedIdentityBinding.UAProfileID {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "服务器绑定已在别处修改，请刷新后重试", "conflict": true})
			return
		}
		nextCfg := cfg
		nextCfg.Upstream = append([]UpstreamConfig(nil), cfg.Upstream...)
		nextCfg.Upstream[index] = draft
		reconnecting, err := a.commitConfigForUAChanges(nextCfg, []string{draft.ID})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		a.invalidateUpstreamLibraryCache(draft.ID)
		online := false
		if client := a.Upstream.ClientByID(draft.ID); client != nil {
			online = client.IsOnline()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true, "id": draft.ID, "index": index, "name": draft.Name, "online": online,
			"affectedServerIds": []string{draft.ID}, "reconnectingServerIds": reconnecting,
		})
		return
	}
	nextCfg := cfg
	nextCfg.Upstream = append([]UpstreamConfig(nil), cfg.Upstream...)
	nextCfg.Upstream[index] = draft
	if err := a.commitConfig(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	// The saved connection details may point somewhere else now; a cached
	// library list from the old target must not keep answering.
	a.invalidateUpstreamLibraryCache(draft.ID)
	online := validation.Online
	if client := a.Upstream.ClientByID(draft.ID); client != nil {
		online = client.IsOnline()
	}
	payload := map[string]any{"success": true, "id": draft.ID, "index": index, "name": draft.Name, "online": online}
	if validation.Warning != "" {
		payload["warning"] = validation.Warning
	}
	writeJSON(w, http.StatusOK, payload)
}

// duplicateUpstream reports whether an equivalent upstream is already configured
// (excluding skipIndex on edit). "Equivalent" means the same normalised URL AND
// the same credential identity: one Emby server may legitimately be configured
// several times for different managed accounts, so the URL alone is not a
// duplicate (COMPLETION-REVIEW §3). A double-clicked save still collapses because
// it repeats URL and identity exactly, and the same account is refused regardless
// of the typed password: a changed password is not a second instance.
func duplicateUpstream(upstreams []UpstreamConfig, skipIndex int, candidate UpstreamConfig) bool {
	key := upstreamInstanceKey(candidate)
	if key == "" {
		return false
	}
	for index, upstream := range upstreams {
		if index == skipIndex {
			continue
		}
		if upstreamInstanceKey(upstream) == key {
			return true
		}
	}
	return false
}

// upstreamInstanceKey identifies one configured login on one server: the
// normalised URL plus the credential that names the account. The password is
// deliberately not part of the key, so a second entry for the same account stays
// refused even when the operator typed a different password. An upstream with no
// credential identity returns "" and is left to validateUpstreamDraft, which
// reports the real problem instead of a duplicate.
func upstreamInstanceKey(upstream UpstreamConfig) string {
	urlKey := normaliseUpstreamURLForCompare(upstream.URL)
	if urlKey == "" {
		return ""
	}
	if apiKey := strings.TrimSpace(upstream.APIKey); apiKey != "" {
		return urlKey + "\x00apiKey\x00" + apiKey
	}
	username := strings.ToLower(strings.TrimSpace(upstream.Username))
	if username == "" {
		return ""
	}
	return urlKey + "\x00password\x00" + username
}

// Called under adminMutationMu after the network checks. A reorder is safe
// because the persistent ID, not the original array index, names the edit.
func (a *App) checkedUpstreamCommit(before Config, existing *UpstreamConfig, draft UpstreamConfig) (Config, int, bool) {
	latest := a.ConfigStore.Snapshot()
	index := -1
	for i, current := range latest.Upstream {
		if current.ID == draft.ID {
			if existing == nil || !reflect.DeepEqual(current, *existing) {
				return latest, -1, false
			}
			index = i
			break
		}
	}
	if existing != nil && index < 0 {
		return latest, -1, false
	}
	if !reflect.DeepEqual(findProxy(before.Proxies, draft.ProxyID), findProxy(latest.Proxies, draft.ProxyID)) {
		return latest, -1, false
	}
	if (existing == nil || upstreamInstanceKey(*existing) != upstreamInstanceKey(draft)) && duplicateUpstream(latest.Upstream, index, draft) {
		return latest, -1, false
	}
	return latest, index, true
}

func decodeUpstreamInput(w http.ResponseWriter, r *http.Request, body *adminUpstreamInput) bool {
	if err := decodeStrictAdminJSON(r, body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return false
	}
	// Check the submitted text before trimming, including credentials which
	// must never be echoed in the diagnostic.
	check := func(name string, value *string) bool {
		if value == nil || strings.IndexFunc(*value, unicode.IsControl) < 0 {
			return true
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": name + " 不能包含控制字符"})
		return false
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"name", body.Name},
		{"url", body.URL},
		{"username", body.Username},
		{"password", body.Password},
		{"apiKey", body.APIKey},
		{"authType", body.AuthType},
		{"playbackMode", body.PlaybackMode},
		{"spoofClient", body.SpoofClient},
		{"proxyId", body.ProxyID},
		{"uaProfileId", body.UAProfileID},
		{"customUserAgent", body.CustomUserAgent},
		{"customClient", body.CustomClient},
		{"customClientVersion", body.CustomClientVersion},
		{"customDeviceName", body.CustomDeviceName},
		{"customDeviceId", body.CustomDeviceId},
		{"streamingUrl", body.StreamingURL},
	} {
		if !check(field.name, field.value) {
			return false
		}
	}
	if body.StreamingURLs != nil {
		for i, value := range *body.StreamingURLs {
			if !check("streamingUrls["+strconv.Itoa(i)+"]", &value) {
				return false
			}
		}
	}
	return true
}
