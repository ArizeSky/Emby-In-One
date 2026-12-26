package backend

import (
	"net/http"
	"strings"
)

type seriesRepairRequestBody struct {
	ItemID string `json:"itemId"`
}

func (a *App) handleAdminSeriesRepair(w http.ResponseWriter, r *http.Request) {
	var body seriesRepairRequestBody
	if err := decodeStrictAdminJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "请求格式无效"})
		return
	}
	itemID := strings.TrimSpace(body.ItemID)
	if itemID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "缺少剧集 ID"})
		return
	}
	if !a.seriesRepairMu.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]any{"message": "已有剧集修复正在进行，请稍后重试"})
		return
	}
	defer a.seriesRepairMu.Unlock()

	result, repairErr := a.repairSeries(r.Context(), requestContextFrom(r.Context()), itemID)
	if repairErr != nil {
		payload := map[string]any{"message": repairErr.Message}
		if len(repairErr.Servers) > 0 {
			payload["servers"] = repairErr.Servers
		}
		writeJSON(w, repairErr.Status, payload)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
