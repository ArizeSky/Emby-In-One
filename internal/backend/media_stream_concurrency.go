package backend

import "net/http"

// beginMediaStream admits an actual media GET against the same upstream
// concurrency limit as PlaybackInfo. Playback negotiation alone cannot protect
// the upstream because a client may continue requesting bytes after that
// negotiation was rejected. Returns an untracked nil lease when no limiter is
// involved or the caller is an administrator.
func (a *App) beginMediaStream(w http.ResponseWriter, r *http.Request, serverID, virtualItemID string) (*mediaStreamReadLease, bool) {
	if a.PlaybackLimiter == nil {
		return nil, true
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.ProxyUser.Role == "admin" {
		return nil, true
	}
	var maxConcurrent int
	found := false
	for _, upstream := range a.ConfigStore.Snapshot().Upstream {
		if upstream.ID == serverID {
			maxConcurrent = upstream.MaxConcurrent
			found = true
			break
		}
	}
	if !found {
		return nil, true
	}
	lease, ok := a.PlaybackLimiter.beginMediaStreamRead(reqCtx.ProxyUser.UserID, serverID, virtualItemID, playbackTrackingCap(maxConcurrent))
	if !ok {
		if reqCtx.Playback != nil {
			writeStrictPlaybackError(w, &strictPlaybackError{Status: http.StatusTooManyRequests, Kind: "playback-concurrency-limit", Message: "已达到最大同时播放数限制"})
		} else {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "已达到最大同时播放数限制"})
		}
		return nil, false
	}
	return lease, true
}
