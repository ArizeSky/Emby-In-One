package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
)

// Only the editable, non-secret fields participate in optimistic concurrency.
func adminSettingsView(cfg Config) map[string]any {
	return map[string]any{
		"serverName":      cfg.Server.Name,
		"resourceProfile": cfg.Server.ResourceProfile,
		"playbackMode":    cfg.Playback.Mode,
		"dualCache":       cfg.Playback.DualCacheEnabled,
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
	}
}

func adminSettingsRevision(cfg Config) string {
	view := adminSettingsView(cfg)
	view["resourceHintDismissed"] = cfg.Server.ResourceHintDismissed
	data, _ := json.Marshal(view)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (a *App) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	view := adminSettingsView(cfg)
	view["port"] = cfg.Server.Port
	view["revision"] = adminSettingsRevision(cfg)
	writeJSON(w, http.StatusOK, view)
}
