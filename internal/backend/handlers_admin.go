package backend

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"
)

type adminUpstreamInput struct {
	Name            *string `json:"name"`
	URL             *string `json:"url"`
	Username        *string `json:"username"`
	Password        *string `json:"password"`
	APIKey          *string `json:"apiKey"`
	AuthType        *string `json:"authType"`
	PlaybackMode    *string `json:"playbackMode"`
	ProxyImagesMode *string `json:"proxyImagesMode"`
	// ProxyImages is the effective read-only value included in upstream list rows.
	// Accept it when a client echoes the row, but persist only proxyImagesMode.
	ProxyImages               *bool                 `json:"proxyImages"`
	SpoofClient               *string               `json:"spoofClient"`
	FollowRedirects           *bool                 `json:"followRedirects"`
	DirectRedirect            *bool                 `json:"directRedirect"` // Legacy alias for playbackMode=redirect.
	ProxyID                   *string               `json:"proxyId"`
	PriorityMetadata          *bool                 `json:"priorityMetadata"`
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

type adminSettingsInput struct {
	ResourceProfile       *string                    `json:"resourceProfile"`
	ResourceHintDismissed *bool                      `json:"resourceHintDismissed"`
	ServerName            *string                    `json:"serverName"`
	PlaybackMode          *string                    `json:"playbackMode"`
	ProxyImages           *bool                      `json:"proxyImages"`
	DualCache             *bool                      `json:"dualCache"`
	LogLevel              *string                    `json:"logLevel"`
	AdminUsername         *string                    `json:"adminUsername"`
	AdminPassword         *string                    `json:"adminPassword"`
	CurrentPassword       *string                    `json:"currentPassword"`
	Timeouts              map[string]json.RawMessage `json:"timeouts"`
	// Port is the read-only listening port the settings view reports. The port is
	// bound at startup and cannot be changed from this page, so a cached panel that
	// echoes the whole GET response back is accepted and the value is ignored
	// (COMPLETION-REVIEW §3).
	Port *int `json:"port"`
}

type adminProxyInput struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

func (a *App) handleAdminClientInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.Identity.GetInfo())
}

func (a *App) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	clients := a.Upstream.Clients()
	// The aggregation switch is read from the authoritative config, never from a
	// client's own copy, so a rebuilt pool cannot report a stale value.
	aggregationByID := make(map[string]bool, len(cfg.Upstream))
	for _, upstream := range cfg.Upstream {
		aggregationByID[upstream.ID] = !upstream.AggregationDisabled
	}
	upstream := make([]map[string]any, 0, len(clients))
	retryByIndex := a.Upstream.loginRetryStatuses()
	online := 0
	for _, client := range clients {
		if client.Online {
			online++
		}
		retry := retryByIndex[client.ServerIndex]
		upstream = append(upstream, map[string]any{
			"loginRetryFailures": retry.Failures,
			"loginRetryFailure":  valueOrNil(retry.Failure),
			"loginRetryNextAt":   retry.nextTime(),
			"id":                 client.ID,
			"index":              client.ServerIndex,
			"name":               client.Name,
			"url":                sanitizeUpstreamURL(client.BaseURL),
			"online":             client.Online,
			"playbackMode":       client.Config.PlaybackMode,
			"aggregationEnabled": aggregationByID[client.ID],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":        a.Version,
		"serverName":     cfg.Server.Name,
		"serverId":       cfg.Server.ID,
		"port":           cfg.Server.Port,
		"playbackMode":   cfg.Playback.Mode,
		"idMappings":     a.IDStore.Stats(),
		"catalogBrowse":  a.catalogBrowse.Stats(),
		"upstreamCount":  len(clients),
		"upstreamOnline": online,
		"upstream":       upstream,
	})
}

func (a *App) handleAdminUpstreamList(w http.ResponseWriter, r *http.Request) {
	cfg, activityByIndex := a.loadAdminUpstreamActivityList()
	clients := a.Upstream.Clients()
	onlineByIndex := map[int]bool{}
	for _, client := range clients {
		onlineByIndex[client.ServerIndex] = client.Online
	}
	// 失败登录退避的安全视图：只暴露类别和下次可能尝试时间，不含身份、URL 或
	// 凭据；状态按当前身份键查询，捕获到新身份后旧窗口不会显示在新身份上。
	retryByIndex := a.Upstream.loginRetryStatuses()
	out := make([]map[string]any, 0, len(cfg.Upstream))
	uaSnapshot := a.UALibrary.Snapshot()
	uaLibraryUnavailable := a.UALibrary == nil || !a.UALibrary.Available()
	residentByID := make(map[string]ResidentUA, len(uaSnapshot.Resident))
	for _, resident := range uaSnapshot.Resident {
		residentByID[resident.ID] = resident
	}
	now := time.Now().UTC()
	for index, upstream := range cfg.Upstream {
		authType := "password"
		if upstream.APIKey != "" {
			authType = "apiKey"
		}
		retry := retryByIndex[index]
		streamingURLs := append([]string(nil), upstream.StreamingURLs...)
		uaProfileName := ""
		uaProfileRevision := uint64(0)
		uaIdentityVersion := uint64(0)
		uaIsOld := false
		uaAgeKnown := false
		uaIdentityCapturedAt := ""
		uaBindingMissing := false
		if upstream.SpoofClient == "resident" {
			if resident, ok := residentByID[upstream.UAProfileID]; ok {
				uaProfileName = resident.Name
				uaProfileRevision = resident.Revision
				uaIdentityVersion = resident.IdentityVersion
				known, old, _ := uaAge(resident.IdentityCapturedAt, now)
				uaAgeKnown = known
				uaIsOld = old
				uaIdentityCapturedAt = resident.IdentityCapturedAt.Format(time.RFC3339)
			} else if !uaLibraryUnavailable {
				uaBindingMissing = true
			}
		}
		out = append(out, map[string]any{
			"id":                   upstream.ID,
			"index":                index,
			"name":                 upstream.Name,
			"url":                  sanitizeUpstreamURL(upstream.URL),
			"username":             upstream.Username,
			"authType":             authType,
			"online":               onlineByIndex[index],
			"loginRetryFailure":    valueOrNil(retry.Failure),
			"loginRetryFailures":   retry.Failures,
			"loginRetryNextAt":     retry.nextTime(),
			"aggregationEnabled":   !upstream.AggregationDisabled,
			"playbackMode":         upstream.PlaybackMode,
			"proxyImagesMode":      upstreamProxyImagesMode(upstream.ProxyImages),
			"proxyImages":          effectiveProxyImages(cfg.Playback.ProxyImages, upstream.ProxyImages),
			"spoofClient":          upstream.SpoofClient,
			"followRedirects":      upstream.FollowRedirects,
			"proxyId":              valueOrNil(upstream.ProxyID),
			"priorityMetadata":     upstream.PriorityMetadata,
			"pagedScan":            upstream.PagedScan,
			"customUserAgent":      upstream.CustomUserAgent,
			"customClient":         upstream.CustomClient,
			"customClientVersion":  upstream.CustomClientVersion,
			"customDeviceName":     upstream.CustomDeviceName,
			"customDeviceId":       upstream.CustomDeviceId,
			"maxConcurrent":        upstream.MaxConcurrent,
			"streamingUrl":         upstream.StreamingURL,
			"streamingUrls":        streamingURLs,
			"uaProfileId":          upstream.UAProfileID,
			"uaProfileName":        uaProfileName,
			"uaProfileRevision":    uaProfileRevision,
			"uaIdentityVersion":    uaIdentityVersion,
			"uaIsOld":              uaIsOld,
			"uaAgeKnown":           uaAgeKnown,
			"uaIdentityCapturedAt": uaIdentityCapturedAt,
			"uaBindingMissing":     uaBindingMissing,
			"uaLibraryUnavailable": uaLibraryUnavailable,
			"activity":             activityByIndex[index],
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleAdminUpstreamCreate(w http.ResponseWriter, r *http.Request) {
	var body adminUpstreamInput
	if err := decodeStrictAdminJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	if body.ProxyImagesMode != nil {
		if err := validateProxyImagesMode(*body.ProxyImagesMode); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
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
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "常驻 UA 不存在或已被删除"})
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
	validation, err := a.validateUpstreamConnectivity(cfg, draft, len(cfg.Upstream), requestContextFrom(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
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
	if err := decodeStrictAdminJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	if body.ProxyImagesMode != nil {
		if err := validateProxyImagesMode(*body.ProxyImagesMode); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}

	draft := *existing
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
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "常驻 UA 不存在或已被删除"})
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
	validation, err := a.validateUpstreamConnectivity(cfg, draft, index, requestContextFrom(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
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

func (a *App) handleAdminUpstreamReorder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FromIndex int `json:"fromIndex"`
		ToIndex   int `json:"toIndex"`
	}
	if err := decodeStrictAdminJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	cfg := a.ConfigStore.Snapshot()
	if body.FromIndex < 0 || body.FromIndex >= len(cfg.Upstream) || body.ToIndex < 0 || body.ToIndex >= len(cfg.Upstream) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Index out of bounds"})
		return
	}
	nextCfg := cfg
	nextCfg.Upstream = append([]UpstreamConfig(nil), cfg.Upstream...)
	item := nextCfg.Upstream[body.FromIndex]
	nextCfg.Upstream = append(nextCfg.Upstream[:body.FromIndex], nextCfg.Upstream[body.FromIndex+1:]...)
	reordered := append([]UpstreamConfig(nil), nextCfg.Upstream[:body.ToIndex]...)
	reordered = append(reordered, item)
	reordered = append(reordered, nextCfg.Upstream[body.ToIndex:]...)
	nextCfg.Upstream = reordered
	if err := a.commitConfigSettingsOnly(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminUpstreamReconnect(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	index, existing, ok := parsePathUpstream(r, &cfg)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid upstream identifier"})
		return
	}
	var client *UpstreamClient
	if existing.ID != "" {
		client = a.Upstream.ReconnectByID(existing.ID)
	}
	if client == nil {
		client = a.Upstream.Reconnect(index)
	}
	if client == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Server not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "online": client.IsOnline()})
}

func (a *App) handleAdminProxiesList(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	out := make([]map[string]any, 0, len(cfg.Proxies))
	for _, proxy := range cfg.Proxies {
		out = append(out, map[string]any{
			"id":   proxy.ID,
			"name": proxy.Name,
			"url":  sanitizeProxyURL(proxy.URL),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleAdminProxiesCreate(w http.ResponseWriter, r *http.Request) {
	var body adminProxyInput
	if err := decodeStrictAdminJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	if err := validateHTTPURL(body.URL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	proxyName := strings.TrimSpace(body.Name)
	if proxyName == "" {
		proxyName = "Proxy"
	}
	if err := validateDisplayName("代理名称", proxyName, 64); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	proxy := ProxyConfig{ID: randomHex(16), Name: proxyName, URL: strings.TrimRight(body.URL, "/")}
	cfg := a.ConfigStore.Snapshot()
	if duplicateProxyURL(cfg.Proxies, proxy.URL) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "该代理地址已存在", "conflict": true})
		return
	}
	nextCfg := cfg
	nextCfg.Proxies = append(append([]ProxyConfig(nil), cfg.Proxies...), proxy)
	if err := a.commitConfig(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": proxy.ID, "name": proxy.Name, "url": sanitizeProxyURL(proxy.URL)})
}

func (a *App) handleAdminProxiesDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cfg := a.ConfigStore.Snapshot()
	if names := upstreamsUsingProxy(cfg.Upstream, id); len(names) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "以下上游正在使用该代理，请先为其更换代理或改为不使用：" + strings.Join(names, "、"), "conflict": true})
		return
	}
	if a.Backup != nil {
		if s := a.Backup.store.settings(); s.S3.Enabled && s.S3.ProxyID == id || s.WebDAV.Enabled && s.WebDAV.ProxyID == id {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "备份的保存位置正在使用该代理，请先在「备份与恢复」中更换代理或改为不使用", "conflict": true})
			return
		}
	}
	next := make([]ProxyConfig, 0, len(cfg.Proxies))
	for _, proxy := range cfg.Proxies {
		if proxy.ID != id {
			next = append(next, proxy)
		}
	}
	nextCfg := cfg
	nextCfg.Proxies = next
	if err := a.commitConfig(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminProxyTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProxyURL  string `json:"proxyUrl"`
		ProxyID   string `json:"proxyId"`
		TargetURL string `json:"targetUrl"`
	}
	if err := decodeStrictAdminJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	// Resolve proxy URL: prefer proxyId lookup (avoids sanitized/masked URL issue), fall back to direct proxyUrl.
	proxyURL := strings.TrimSpace(body.ProxyURL)
	if strings.TrimSpace(body.ProxyID) != "" {
		cfg := a.ConfigStore.Snapshot()
		proxy := findProxy(cfg.Proxies, body.ProxyID)
		if proxy == nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": false, "latency": int64(0), "error": "Proxy not found"})
			return
		}
		proxyURL = proxy.URL
	}
	if err := validateHTTPURL(proxyURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid proxy URL: " + err.Error()})
		return
	}
	if err := validateHTTPURL(body.TargetURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid target URL: " + err.Error()})
		return
	}
	// The entire probe, including DNS and redirects, shares one deadline.
	probeCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	parsedTarget, _ := url.Parse(body.TargetURL)
	if _, err := probeTargetIPs(probeCtx, parsedTarget, net.DefaultResolver.LookupIPAddr); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	transport, ok := buildProxyTransport(proxyURL, a.Logger, "proxy-test")
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "latency": int64(0), "error": "Failed to create proxy transport (invalid URL or scheme)"})
		return
	}
	// Validate and pin the actual target on every hop, independently of the proxy.
	safeTransport := &proxyProbeTransport{base: transport.(*http.Transport), lookup: net.DefaultResolver.LookupIPAddr}
	client := &http.Client{Transport: safeTransport, Timeout: 10 * time.Second}
	start := time.Now()
	// This is a probe-only exit: it talks to an administrator-supplied URL and
	// carries no client request identity, so it deliberately does not go through
	// the shared outbound preparation layer. If it is ever changed to forward a
	// real business request, it must be wired into that layer instead of relying
	// on this comment.
	request, _ := http.NewRequestWithContext(probeCtx, http.MethodGet, body.TargetURL, nil)
	// The target is often a real upstream, which must not see the Go default.
	suppressDefaultUserAgent(request.Header)
	resp, err := client.Do(request)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		// The panel gets a failure class; the address-bearing error stays in the log.
		if a.Logger != nil {
			a.Logger.Warnf("proxy probe failed: %s", redactURLInError(err))
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "latency": latency, "error": probeErrorSummary(err)})
		return
	}
	resp.Body.Close()
	// TCP connection succeeded if we got any HTTP response (even 403/5xx)
	result := map[string]any{"success": true, "latency": latency, "statusCode": resp.StatusCode}
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"serverName":      cfg.Server.Name,
		"resourceProfile": cfg.Server.ResourceProfile,
		"port":            cfg.Server.Port,
		"playbackMode":    cfg.Playback.Mode,
		"proxyImages":     cfg.Playback.ProxyImages,
		"dualCache":       cfg.Playback.DualCacheEnabled,
		"logLevel":        cfg.Logging.Level,
		"adminUsername":   cfg.Admin.Username,
		"timeouts": map[string]any{
			"api":                 cfg.Timeouts.API,
			"global":              cfg.Timeouts.Global,
			"login":               cfg.Timeouts.Login,
			"healthCheck":         cfg.Timeouts.HealthCheck,
			"healthInterval":      cfg.Timeouts.HealthInterval,
			"retryJitterPercent":  cfg.Timeouts.RetryJitterPercent,
			"searchGracePeriod":   cfg.Timeouts.SearchGracePeriod,
			"metadataGracePeriod": cfg.Timeouts.MetadataGracePeriod,
			"latestGracePeriod":   cfg.Timeouts.LatestGracePeriod,
		},
	})
}

func (a *App) handleAdminSettingsUpdate(w http.ResponseWriter, r *http.Request) {
	var body adminSettingsInput
	if err := decodeStrictAdminJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	cfg := a.ConfigStore.Snapshot()
	nextCfg := cfg

	if body.ResourceProfile != nil {
		if *body.ResourceProfile != standardProfile && *body.ResourceProfile != lowProfile {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "resourceProfile must be standard or low"})
			return
		}
		if *body.ResourceProfile != cfg.Server.ResourceProfile {
			// Switching either way is an explicit choice: going back to standard
			// later must not bring the recommendation back.
			nextCfg.Server.ResourceHintDismissed = true
		}
		nextCfg.Server.ResourceProfile = *body.ResourceProfile
	}
	if body.ResourceHintDismissed != nil {
		nextCfg.Server.ResourceHintDismissed = *body.ResourceHintDismissed
	}
	if body.ServerName != nil {
		name := strings.TrimSpace(*body.ServerName)
		if err := validateRequiredLength("serverName", name, 1, 100); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		nextCfg.Server.Name = name
	}
	if body.PlaybackMode != nil && strings.TrimSpace(*body.PlaybackMode) != "" {
		mode := strings.TrimSpace(*body.PlaybackMode)
		if err := validatePlaybackMode(mode); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		nextCfg.Playback.Mode = mode
	}
	if body.DualCache != nil {
		nextCfg.Playback.DualCacheEnabled = *body.DualCache
	}
	if body.ProxyImages != nil {
		nextCfg.Playback.ProxyImages = *body.ProxyImages
	}
	if body.LogLevel != nil {
		level := strings.ToLower(strings.TrimSpace(*body.LogLevel))
		if err := validateLogLevel(level); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		nextCfg.Logging.Level = level
	}
	if body.AdminUsername != nil && strings.TrimSpace(*body.AdminUsername) != "" {
		username := strings.TrimSpace(*body.AdminUsername)
		if err := validateRequiredLength("adminUsername", username, 1, 50); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if username != cfg.Admin.Username {
			currentPassword := ""
			if body.CurrentPassword != nil {
				currentPassword = *body.CurrentPassword
			}
			if !VerifyPassword(currentPassword, cfg.Admin.Password) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "当前密码不正确"})
				return
			}
		}
		nextCfg.Admin.Username = username
	}
	if body.AdminPassword != nil && *body.AdminPassword != "" {
		currentPassword := ""
		if body.CurrentPassword != nil {
			currentPassword = *body.CurrentPassword
		}
		if !VerifyPassword(currentPassword, cfg.Admin.Password) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "当前密码不正确"})
			return
		}
		if err := validatePassword("adminPassword", *body.AdminPassword); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		hashed, err := HashPassword(*body.AdminPassword)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		nextCfg.Admin.Password = hashed
	}
	candidateTimeouts := cfg.Timeouts
	for key := range body.Timeouts {
		if _, _, ok := timeoutBounds(key); !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "未知的超时设置字段：" + key})
			return
		}
	}
	for _, key := range append(append([]string{}, positiveTimeoutKeys...), nonNegativeTimeoutKeys...) {
		raw, present := body.Timeouts[key]
		if !present {
			continue
		}
		if key == "retryJitterPercent" {
			var percent *int
			if json.Unmarshal(raw, &percent) != nil || percent == nil || *percent < 0 || *percent > 50 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "timeouts.retryJitterPercent 必须是 0 到 50 的整数百分比"})
				return
			}
			candidateTimeouts.RetryJitterPercent = *percent
			continue
		}
		parsed, ok := parseTimeoutInteger(raw)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "timeouts." + key + " 必须是整数毫秒值"})
			return
		}
		if err := validateTimeoutOverride(key, parsed); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		assignTimeout(&candidateTimeouts, key, int(parsed))
	}
	nextCfg.Timeouts = candidateTimeouts
	if err := validateTimeouts(nextCfg.Timeouts); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	passwordChanged := nextCfg.Admin.Password != cfg.Admin.Password

	if err := a.commitConfigSettingsOnly(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if a.Logger != nil && nextCfg.Logging.Level != cfg.Logging.Level {
		a.Logger.SetLevel(nextCfg.Logging.Level)
	}
	if passwordChanged {
		if err := a.Auth.RevokeAllTokens(); err != nil {
			if a.Logger != nil {
				a.Logger.Errorf("admin password changed but the token revocation was not persisted: %v", err)
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "管理员密码已保存，但现有会话的撤销未能持久化；请重试保存或重启服务后再验证",
			})
			return
		}
		if a.Logger != nil {
			a.Logger.Infof("Admin password changed — all proxy tokens revoked")
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	writeJSON(w, http.StatusOK, a.Logger.Entries(limit))
}

func (a *App) handleAdminLogsDownload(w http.ResponseWriter, r *http.Request) {
	logFile := a.Logger.FilePath()
	if logFile == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Log file not found"})
		return
	}
	if _, err := os.Stat(logFile); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Log file not found"})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\"emby-in-one.log\"")
	http.ServeFile(w, r, logFile)
}

func (a *App) handleAdminLogsClear(w http.ResponseWriter, r *http.Request) {
	if err := a.Logger.ClearFile(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	a.Logger.Infof("Log file cleared by admin")
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminUsersList(w http.ResponseWriter, r *http.Request) {
	if a.UserStore == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	users := a.UserStore.List()
	cfg := a.ConfigStore.Snapshot()
	result := make([]map[string]any, 0, len(users))
	for _, u := range users {
		serverNames := make([]string, 0, len(u.AllowedServers))
		for _, serverID := range u.AllowedServers {
			for _, us := range cfg.Upstream {
				if us.ID == serverID {
					serverNames = append(serverNames, us.Name)
					break
				}
			}
		}
		result = append(result, map[string]any{
			"id":                u.ID,
			"username":          u.Username,
			"enabled":           u.Enabled,
			"allowedServers":    u.AllowedServers,
			"hiddenLibraries":   a.hiddenLibrariesJSONFor(u.ID),
			"maxParentalRating": u.MaxParentalRating,
			"blockUnratedItems": u.BlockUnratedItems,
			"serverNames":       serverNames,
			"createdAt":         u.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleAdminUsersCreate(w http.ResponseWriter, r *http.Request) {
	if a.UserStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "multi-user disabled"})
		return
	}
	var input struct {
		Username          string   `json:"username"`
		Password          string   `json:"password"`
		AllowedServers    []string `json:"allowedServers"`
		MaxParentalRating int      `json:"maxParentalRating"`
		BlockUnratedItems bool     `json:"blockUnratedItems"`
	}
	if err := decodeStrictAdminJSON(r, &input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	if err := validateAccountUsername(input.Username); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	username := strings.TrimSpace(input.Username)
	if input.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "密码不能为空"})
		return
	}
	if err := validatePassword("password", input.Password); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	cfg := a.ConfigStore.Snapshot()
	if strings.EqualFold(username, cfg.Admin.Username) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "用户名与管理员冲突"})
		return
	}
	if !validParentalRating(input.MaxParentalRating) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "非法的分级限制值"})
		return
	}
	user, err := a.UserStore.CreateWithPolicy(username, input.Password, input.AllowedServers, input.MaxParentalRating, input.BlockUnratedItems)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "already exists") {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "用户名已存在"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": user.ID, "username": user.Username, "maxParentalRating": input.MaxParentalRating, "blockUnratedItems": input.BlockUnratedItems})
}

func (a *App) handleAdminUsersUpdate(w http.ResponseWriter, r *http.Request) {
	if a.UserStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "multi-user disabled"})
		return
	}
	id := r.PathValue("id")
	var input struct {
		Username          *string              `json:"username"`
		Password          *string              `json:"password"`
		Enabled           *bool                `json:"enabled"`
		AllowedServers    *[]string            `json:"allowedServers"`
		HiddenLibraries   map[string]*[]string `json:"hiddenLibraries"`
		MaxParentalRating *int                 `json:"maxParentalRating"`
		BlockUnratedItems *bool                `json:"blockUnratedItems"`
	}
	if err := decodeStrictAdminJSON(r, &input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	// The stored record supplies the current name, which decides whether the echoed
	// username is a real rename (see below).
	existing := a.UserStore.Get(id)
	if existing == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "用户不存在"})
		return
	}
	// Validate every field before the first write: a rejected value must not leave
	// a half-applied edit behind (review AT-2).
	//
	// The panel always echoes the user's current name with the edit form. Only a
	// real rename is judged by the contract for new accounts: an unchanged legacy
	// name must not block a password/disable/grant edit, and it is not written back
	// either (COMPLETION-REVIEW §3).
	if input.Username != nil {
		trimmed := strings.TrimSpace(*input.Username)
		if trimmed == strings.TrimSpace(existing.Username) {
			input.Username = nil
		} else {
			if err := validateAccountUsername(trimmed); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			input.Username = &trimmed
			cfg := a.ConfigStore.Snapshot()
			if strings.EqualFold(trimmed, cfg.Admin.Username) {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "用户名与管理员冲突"})
				return
			}
		}
	}
	if input.Password != nil && *input.Password != "" {
		if err := validatePassword("password", *input.Password); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	if input.MaxParentalRating != nil && !validParentalRating(*input.MaxParentalRating) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "非法的分级限制值"})
		return
	}
	// Hidden-library patch: a nil map means "untouched", a nil per-server value
	// means "untouched", an empty list clears that server. Duplicate library IDs
	// inside one server are de-duplicated here — the store's primary key would
	// otherwise reject the second row and abort the whole user update.
	var hiddenPatch map[string][]string
	if input.HiddenLibraries != nil {
		hiddenPatch = make(map[string][]string, len(input.HiddenLibraries))
		for serverID, rawIDs := range input.HiddenLibraries {
			serversID := strings.TrimSpace(serverID)
			if serversID == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "首页库隐藏配置缺少服务器 ID"})
				return
			}
			if rawIDs == nil {
				continue
			}
			ids := make([]string, 0, len(*rawIDs))
			seen := make(map[string]struct{}, len(*rawIDs))
			for _, rawID := range *rawIDs {
				libraryID := strings.TrimSpace(rawID)
				if libraryID == "" {
					continue
				}
				if _, duplicate := seen[libraryID]; duplicate {
					continue
				}
				seen[libraryID] = struct{}{}
				ids = append(ids, libraryID)
			}
			hiddenPatch[serversID] = ids
		}
		if a.HiddenLibraries == nil && len(hiddenPatch) > 0 {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "数据库不可用，首页库隐藏未启用"})
			return
		}
	}
	// One transaction for the user row, its grants, the parental policy and the
	// hidden-library rows. A failure here changes nothing, and the token
	// revocation below therefore only runs for a change that actually committed.
	if err := a.UserStore.UpdateWithPolicyAndHidden(id, input.Username, input.Password, input.Enabled, input.AllowedServers, input.MaxParentalRating, input.BlockUnratedItems, hiddenPatch); err != nil {
		switch {
		case strings.Contains(err.Error(), "not found"):
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "用户不存在"})
		case strings.Contains(err.Error(), "already exists"):
			writeJSON(w, http.StatusConflict, map[string]any{"error": "用户名已被占用"})
		case strings.Contains(err.Error(), "invalid max parental rating"):
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "非法的分级限制值"})
		default:
			if a.Logger != nil {
				a.Logger.Errorf("update user %s: %v", id, err)
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存用户失败"})
		}
		return
	}
	// Disabling cuts the user's access; so does changing their password. A token
	// never expires on its own, so a leaked token would otherwise keep working even
	// after the credential it came from is gone. Run the revocation right after the
	// committed transaction and before publishing any further snapshot: the
	// credential change is already durable (and the credential version invalidates
	// old tokens independently), so a later snapshot-publish error must not skip
	// cleaning the token file (review 6 remainder).
	if (input.Enabled != nil && !*input.Enabled) || (input.Password != nil && *input.Password != "") {
		if err := a.Auth.RevokeTokensByUserID(id); err != nil {
			if a.Logger != nil {
				a.Logger.Errorf("user %s updated but token revocation was not persisted: %v", id, err)
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "用户设置已保存，但现有会话的撤销未能持久化；请重试或重启服务",
			})
			return
		}
	}
	hiddenChanged := hiddenPatch != nil
	if a.HiddenLibraries != nil {
		// Prune only under an explicit non-empty server list: an empty
		// AllowedServers means "all servers" in this project's permission
		// model, and pruning under it would wipe the user's whole config. Pruning
		// is needed even when only the grants changed (narrowing the server list
		// must drop hidden-library rows for the removed servers).
		pruned := false
		if input.AllowedServers != nil && len(*input.AllowedServers) > 0 {
			allowed := make(map[string]bool, len(*input.AllowedServers))
			for _, serverID := range *input.AllowedServers {
				allowed[serverID] = true
			}
			if err := a.HiddenLibraries.PruneUserServers(id, func(serverID string) bool { return allowed[serverID] }); err != nil && a.Logger != nil {
				a.Logger.Errorf("prune hidden libraries for user %s: %v", id, err)
			} else {
				pruned = true
			}
		}
		// Publish the snapshot only after the combined transaction committed.
		// A read failure here means the stored change is not visible yet, not that
		// the save failed: report it honestly instead of claiming success.
		if hiddenChanged || pruned {
			if err := a.HiddenLibraries.ReloadUser(id); err != nil {
				if a.Logger != nil {
					a.Logger.Errorf("reload hidden libraries for user %s: %v", id, err)
				}
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error": "用户设置已保存，但首页库隐藏配置未能生效；请重试或重启服务",
				})
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminUsersDelete(w http.ResponseWriter, r *http.Request) {
	if a.UserStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "multi-user disabled"})
		return
	}
	id := r.PathValue("id")
	if err := a.UserStore.Delete(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if a.HiddenLibraries != nil {
		if err := a.HiddenLibraries.RemoveUser(id); err != nil && a.Logger != nil {
			a.Logger.Errorf("delete user %s: remove hidden libraries: %v", id, err)
		}
	}
	if a.ThemeStore != nil {
		if err := a.ThemeStore.DeleteUserPreferences(id); err != nil && a.Logger != nil {
			a.Logger.Warnf("delete user %s: remove theme preferences: %v", id, err)
		}
	}
	if err := a.Auth.RevokeTokensByUserID(id); err != nil {
		// The account is deleted, but its live tokens could be restored by the old
		// tokens.json on restart: report the partial result instead of success.
		if a.Logger != nil {
			a.Logger.Errorf("user %s deleted but token revocation was not persisted: %v", id, err)
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "用户已删除，但令牌撤销未能持久化；请重试删除或重启服务",
		})
		return
	}
	if a.WatchStore != nil {
		if err := a.WatchStore.DeleteUser(id); err != nil && a.Logger != nil {
			a.Logger.Warnf("failed to delete watch data for user %s: %s", id, redactURLInError(err))
		}
	}
	// Proxy-local personal playlists belong to the deleted account, so their
	// containers and member rows go with it. Administrator-managed shared
	// collections deliberately survive: they belong to the server, not to the
	// account that happened to create them. A cleanup failure is recorded and does
	// not undo the account deletion.
	if a.LocalMediaLists != nil {
		if err := a.LocalMediaLists.DeleteOwnerPlaylists(id); err != nil && a.Logger != nil {
			a.Logger.Warnf("failed to delete local playlists for user %s: %v", id, redactURLInError(err))
		}
	}
	// Client DisplayPreferences/UserSettings rows are keyed by the stable local
	// user ID, so a deleted account's rows become unreachable. Removing them is a
	// cleanup, not an access decision: a failure is recorded so an operator can
	// trace the unreachable rows, and the account deletion still succeeds.
	if a.ClientPreferences != nil {
		if err := a.ClientPreferences.DeleteUser(id); err != nil && a.Logger != nil {
			a.Logger.Warnf("failed to delete client preferences for user %s: %v", id, err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) commitConfig(nextCfg Config) error {
	return a.commitConfigFull(nextCfg, true)
}

// Retry timing is shared by the pool and episode inventory, and the resource
// profile only matters at the next start. A save that changes nothing else takes
// effect without rebuilding the running upstream clients.
func (a *App) commitConfigSettingsOnly(nextCfg Config) error {
	prev := a.ConfigStore.Snapshot()
	if !reflect.DeepEqual(prev, nextCfg) {
		prev.Timeouts.RetryJitterPercent = nextCfg.Timeouts.RetryJitterPercent
		prev.Server.ResourceProfile = nextCfg.Server.ResourceProfile
		prev.Server.ResourceHintDismissed = nextCfg.Server.ResourceHintDismissed
		if reflect.DeepEqual(prev, nextCfg) {
			if err := a.ConfigStore.SaveAndReplace(nextCfg); err != nil {
				return err
			}
			if a.Upstream != nil {
				a.Upstream.loginRetryRegistryStore().timing.percent.Store(int32(nextCfg.Timeouts.RetryJitterPercent))
			}
			return nil
		}
	}
	return a.commitConfigFull(nextCfg, false)
}

// commitConfigFull writes the new config and rebuilds the upstream pool.
//
// Full saves rebuild the pool because several settings (the API and login
// timeouts, the health-check interval) are read while a client is built: without
// the rebuild a save would report success and leave the running clients on the
// old values. reLogin additionally re-authenticates, which an upstream's own
// connection details need; a settings save leaves the existing sessions alone.
func (a *App) commitConfigFull(nextCfg Config, reLogin bool) error {
	if err := a.ConfigStore.SaveAndReplace(nextCfg); err != nil {
		return err
	}
	a.Upstream.Reload(nextCfg)
	if reLogin {
		go a.Upstream.LoginAll()
	}
	return nil
}

// withAdminMutation serializes a config- or UA-mutating admin handler across the
// whole read-validate-persist sequence. Two concurrent admin saves otherwise each
// base their change on a stale snapshot and overwrite one another.
func (a *App) withAdminMutation(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.adminMutationMu.Lock()
		defer a.adminMutationMu.Unlock()
		handler(w, r)
	}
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

// duplicateProxyURL reports whether the normalised proxy URL is already configured.
func duplicateProxyURL(proxies []ProxyConfig, candidate string) bool {
	key := normaliseUpstreamURLForCompare(candidate)
	if key == "" {
		return false
	}
	for _, proxy := range proxies {
		if normaliseUpstreamURLForCompare(proxy.URL) == key {
			return true
		}
	}
	return false
}
