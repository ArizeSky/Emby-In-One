package backend

// User-scoped aliases of item endpoints that already have a dedicated handler.
//
// Emby clients name some item reads either way: /Items/{itemId}/PlaybackInfo
// or /Users/{userId}/Items/{itemId}/PlaybackInfo, /Users/{userId}/Items/Resume
// or /Items/Resume?UserId=. Without an explicit route the user-scoped form fell
// through to the single-upstream fallback, which skipped version aggregation,
// MediaSource privacy and the negotiation-time concurrency reservation. These
// routes check the identity the request names and then hand over to the same
// handler as the canonical form; no named identity is ever used as a selector.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
)

// maxUserScopedPlaybackInfoBody bounds the PlaybackInfo body read for the
// identity check; device profiles are a few tens of kilobytes.
const maxUserScopedPlaybackInfoBody = 4 << 20

func (a *App) registerUserScopedRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /Users/{userId}/Items/{itemId}/PlaybackInfo", a.withContext(a.requireAuth(a.handleUserScopedPlaybackInfo)))
	mux.HandleFunc("POST /Users/{userId}/Items/{itemId}/PlaybackInfo", a.withContext(a.requireAuth(a.handleUserScopedPlaybackInfo)))
	mux.HandleFunc("GET /Items/Resume", a.withContext(a.requireAuth(a.handleTopLevelItemsResume)))
}

// handleUserScopedPlaybackInfo validates the path identity and any UserId the
// query or body restates, then serves the canonical PlaybackInfo handler. The
// POST body is read once for the check and replayed unchanged.
func (a *App) handleUserScopedPlaybackInfo(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if r.Method == http.MethodPost && r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxUserScopedPlaybackInfoBody+1))
		if err != nil || len(raw) > maxUserScopedPlaybackInfoBody {
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid request body"})
			return
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid request body"})
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
	}
	if status, message := a.checkSessionCompatUser(r, r.URL.Query(), body); status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	a.handlePlaybackInfo(w, r)
}

// handleTopLevelItemsResume serves /Items/Resume. A UserId, when present, must
// name the authenticated user; it never selects another account's history.
func (a *App) handleTopLevelItemsResume(w http.ResponseWriter, r *http.Request) {
	if stated := queryValue(r.URL.Query(), "UserId"); stated != "" {
		if !matchesSessionCompatUser(stated, sessionCompatUserAliases(requestContextFrom(r.Context()))) {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
			return
		}
	}
	a.handleUserItemsResume(w, r)
}
