package backend

import "net/http"

type adminLogLevelInput struct {
	Level string `json:"level"`
}

func (a *App) logLevelPayload() map[string]any {
	level, defaultLevel := a.Logger.LogLevel()
	return map[string]any{"level": level, "defaultLevel": defaultLevel}
}

func (a *App) handleAdminLogLevelGet(w http.ResponseWriter, r *http.Request) {
	if a.Logger == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "日志不可用"})
		return
	}
	writeJSON(w, http.StatusOK, a.logLevelPayload())
}

func (a *App) handleAdminLogLevelUpdate(w http.ResponseWriter, r *http.Request) {
	if a.Logger == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "日志不可用"})
		return
	}
	var input adminLogLevelInput
	if err := decodeStrictAdminJSON(r, &input); err != nil || !a.Logger.SetLogLevel(input.Level) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "非法的日志级别"})
		return
	}
	writeJSON(w, http.StatusOK, a.logLevelPayload())
}
