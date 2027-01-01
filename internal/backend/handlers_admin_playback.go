package backend

import (
	"net/http"
	"sort"
	"time"
)

// handleAdminPlaybackActive answers the read-only "current playback" panel.
//
// It reports the concurrent-playback capacity units the limiter counts right
// now, grouped per upstream with that upstream's configured limit. It is
// strictly observational: it never prunes, refreshes or releases a unit, never
// calls an upstream, and does not expose session identities or handoff link
// IDs. Manual release is a separate, later design.
func (a *App) handleAdminPlaybackActive(w http.ResponseWriter, r *http.Request) {
	units, now := a.PlaybackLimiter.Snapshot()
	cfg := a.ConfigStore.Snapshot()

	type serverInfo struct {
		name          string
		maxConcurrent int
		known         bool
	}
	servers := make(map[string]serverInfo, len(cfg.Upstream))
	order := make([]string, 0, len(cfg.Upstream))
	for _, upstream := range cfg.Upstream {
		servers[upstream.ID] = serverInfo{name: upstream.Name, maxConcurrent: upstream.MaxConcurrent, known: true}
		order = append(order, upstream.ID)
	}

	counts := make(map[string]int)
	entries := make([]map[string]any, 0, len(units))
	for _, unit := range units {
		counts[unit.ServerID]++
		info := servers[unit.ServerID]
		username := ""
		userKnown := false
		if a.UserStore != nil {
			if user := a.UserStore.Get(unit.UserID); user != nil {
				username = user.Username
				userKnown = true
			}
		}
		entry := map[string]any{
			"userId":      unit.UserID,
			"username":    username,
			"userKnown":   userKnown,
			"serverId":    unit.ServerID,
			"serverName":  info.name,
			"serverKnown": info.known,
			"session":     nil,
			"handoff":     nil,
			"mediaStream": nil,
		}
		if session := unit.Session; session != nil {
			entry["session"] = map[string]any{
				"itemId":          session.ItemID,
				"state":           session.State,
				"lastHeartbeatAt": adminPlaybackTime(session.LastHeartbeat),
				"expiresAt":       adminPlaybackTime(session.ExpiresAt),
			}
		}
		if handoff := unit.Handoff; handoff != nil {
			entry["handoff"] = map[string]any{
				"confirmed":      handoff.Confirmed,
				"inFlight":       handoff.InFlight,
				"lastActivityAt": adminPlaybackTime(handoff.LastActivity),
				"expiresAt":      adminPlaybackTime(handoff.ExpiresAt),
			}
		}
		if mediaStream := unit.MediaStream; mediaStream != nil {
			entry["mediaStream"] = map[string]any{
				"itemId":         mediaStream.ItemID,
				"confirmed":      mediaStream.Confirmed,
				"inFlight":       mediaStream.InFlight,
				"lastActivityAt": adminPlaybackTime(mediaStream.LastActivity),
				"expiresAt":      adminPlaybackTime(mediaStream.ExpiresAt),
			}
		}
		entries = append(entries, entry)
	}

	// Units on an upstream that is no longer configured are still counted by
	// the limiter until they expire; list that server too so the totals add up.
	var orphaned []string
	for serverID := range counts {
		if !servers[serverID].known {
			orphaned = append(orphaned, serverID)
		}
	}
	sort.Strings(orphaned)
	order = append(order, orphaned...)

	summary := make([]map[string]any, 0, len(order))
	for _, serverID := range order {
		info := servers[serverID]
		summary = append(summary, map[string]any{
			"serverId":      serverID,
			"serverName":    info.name,
			"serverKnown":   info.known,
			"active":        counts[serverID],
			"maxConcurrent": info.maxConcurrent,
		})
	}

	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"serverNow":        adminPlaybackTime(now),
		"heartbeatSeconds": int(playbackHeartbeatTimeout / time.Second),
		"servers":          summary,
		"units":            entries,
	})
}

// adminPlaybackTime renders a limiter timestamp as RFC3339 UTC, or null when
// the time was never set (a JSON client must not see 0001-01-01).
func adminPlaybackTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value.UTC().Format(time.RFC3339)
}
