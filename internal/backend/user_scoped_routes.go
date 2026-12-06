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
	"io"
	"net/http"
)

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
		decoded, raw, ok := readPlaybackInfoBody(r)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid request body"})
			return
		}
		body = decoded
		r.Body = io.NopCloser(bytes.NewReader(raw))
	}
	if status, message := a.checkSessionCompatUser(r, r.URL.Query(), body); status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	a.handlePlaybackInfo(w, r)
}

// handleUserScopedResume serves /Users/{userId}/Items/Resume. The path user must
// be the authenticated account (or its legacy alias); the identity is only a
// restatement, never a selector, matching the top-level /Items/Resume rule.
func (a *App) handleUserScopedResume(w http.ResponseWriter, r *http.Request) {
	if status, message := a.checkSessionCompatUser(r, r.URL.Query(), nil); status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	a.handleUserItemsResume(w, r)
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
