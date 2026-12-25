package backend

import (
	"maps"
	"net/http"
	"net/url"
	"strings"
)

// handleUserPlayingItemCleanup releases a PlayingItems slot. Unlike the new
// content paths it must not go through the aggregation-filtered resolver: a
// server whose aggregation was switched off still has to be able to stop and
// release the playback slot it started. It keeps the pure account-grant check
// and never queries for new content.
func (a *App) handleUserPlayingItemCleanup(w http.ResponseWriter, r *http.Request) {
	itemID := r.PathValue("itemId")
	resolved := a.IDStore.ResolveVirtualID(itemID)
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	targetServer := resolved.ServerID
	originalItemID := resolved.OriginalID
	query := cloneValues(r.URL.Query())
	if ms := queryValue(query, "MediaSourceId"); ms != "" {
		if source := a.IDStore.ResolveVirtualID(ms); source != nil {
			mapped, ok := a.IDStore.ResourceItem(itemID, source, "source")
			if !ok {
				// A stop event must not interpret an unrelated item across servers.
				writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Selected version does not belong to this item"})
				return
			}
			targetServer = source.ServerID
			originalItemID = mapped
			if session := queryValue(query, "PlaySessionId"); session != "" {
				translated, matches := a.IDStore.sessionForSource(session, itemID, mapped, source)
				if !matches {
					writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Play session and selected version disagree"})
					return
				}
				setQueryValue(query, "PlaySessionId", translated)
			}
			setQueryValue(query, "MediaSourceId", source.OriginalID)
		}
	} else if session := a.IDStore.ResolveVirtualID(queryValue(query, "PlaySessionId")); session != nil {
		mapped, ok := a.IDStore.ResourceItem(itemID, session, "session")
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Play session does not belong to this item"})
			return
		}
		targetServer, originalItemID = session.ServerID, mapped
		setQueryValue(query, "PlaySessionId", session.OriginalID)
	}
	// Pure authorization: aggregation is deliberately not checked here.
	if !a.isServerAllowed(requestContextFrom(r.Context()), targetServer) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	client := a.Upstream.ClientByID(targetServer)
	if client == nil || !client.IsOnline() {
		// Offline or missing: release the local slot by answering 204, never
		// switch to a backup server for a stop event.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	req := requestContextFrom(r.Context())
	public, remote := queryValue(r.URL.Query(), "PlaySessionId"), queryValue(query, "PlaySessionId")
	if public == "" {
		public, remote = a.recordedPlaybackSession(req, targetServer, itemID, queryValue(query, "SessionId"))
	}
	if remote != "" {
		setQueryValue(query, "PlaySessionId", remote)
	}
	switch a.sharedSessionScope(req, targetServer, public, remote) {
	case sessionUnscoped:
		// DELETE has no safe device-wide equivalent. Preserve a supplied
		// position through the non-destructive progress endpoint instead.
		payload, _ := decodeOptionalJSON(r)
		fields, _ := payload.(map[string]any)
		if position, err := normalizeAliasField(query, fields, "PositionTicks", aliasFieldInt); err == nil && position != nil {
			progress := map[string]any{"ItemId": originalItemID, "PositionTicks": position}
			if source := queryValue(query, "MediaSourceId"); source != "" {
				progress["MediaSourceId"] = source
			}
			_ = a.forwardNoContent(r, client, http.MethodPost, sessionEventUpstreamPath(playbackEventProgress), nil, progress)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case sessionForeign:
		w.WriteHeader(http.StatusNoContent)
		return
	}
	path := "/Users/" + client.clientUserID() + "/PlayingItems/" + originalItemID
	_ = a.forwardNoContent(r, client, http.MethodDelete, path, query, nil)
	w.WriteHeader(http.StatusNoContent)
}

type sessionScope uint8

const (
	sessionAllowed sessionScope = iota
	sessionForeign
	sessionUnscoped
)

// A limiter reservation is optional for reports, especially for administrators.
// Only a known foreign session blocks progress. An unscoped stop must become
// progress while another account could be using the shared upstream device.
func (a *App) sharedSessionScope(req *RequestContext, server, publicSession, upstreamSession string) sessionScope {
	if req == nil || req.ProxyUser == nil || a.PlaybackLimiter == nil {
		return sessionAllowed
	}
	l := a.PlaybackLimiter
	l.mu.Lock()
	now := l.clockNow()
	var others []string
	for key, entry := range l.streams {
		if key.ServerID != server || key.UserID == req.ProxyUser.UserID || entry.expired(now) {
			continue
		}
		others = append(others, entry.ReservedPlaySessionID, entry.Claim.PlaySessionID)
	}
	for key, slot := range l.handoffs {
		if key.ServerID == server && key.UserID != req.ProxyUser.UserID && slot.live(now) {
			others = append(others, "")
			break
		}
	}
	l.mu.Unlock()
	// Strict slots carry local attempt IDs. Compare their actual upstream
	// aliases separately, without holding the limiter lock.
	if store := a.PlaybackIdentities; store != nil {
		store.mu.Lock()
		now := store.now()
		for _, entry := range store.entries {
			if entry.serverID == server && entry.owner.UserID != req.ProxyUser.UserID && entry.state == playbackIdentityActive && !store.expiredLocked(entry, now) {
				others = append(others, entry.upstreamPlaySessionID)
			}
		}
		store.mu.Unlock()
	}
	if len(others) == 0 {
		return sessionAllowed
	}
	if strings.TrimSpace(upstreamSession) == "" {
		return sessionUnscoped
	}
	for _, id := range others {
		if id == "" {
			continue
		}
		if id == publicSession || id == upstreamSession {
			return sessionForeign
		}
		if resolved := a.IDStore.ResolveVirtualID(id); resolved != nil && resolved.ServerID == server && resolved.OriginalID == upstreamSession {
			return sessionForeign
		}
	}
	return sessionAllowed
}

// A legacy client may omit the play session on later reports. Only reuse
// this account's current claim on the same item, never a frozen predecessor.
func (a *App) recordedPlaybackSession(req *RequestContext, server, item, deviceSession string) (string, string) {
	l := a.PlaybackLimiter
	if l == nil || req == nil || req.ProxyUser == nil || item == "" {
		return "", ""
	}
	l.mu.Lock()
	entry := l.dropExpiredLocked(streamKey{UserID: req.ProxyUser.UserID, ServerID: server}, l.clockNow())
	var public string
	if entry != nil && entry.ItemID == item {
		switch {
		case entry.liveClaim():
			// Strict slots use the local attempt ID in both fields. It is not
			// an upstream session and must never leave the proxy.
			if entry.Claim.SessionID == entry.Claim.PlaySessionID {
				break
			}
			if deviceSession == "" || entry.Claim.SessionID == "" || deviceSession == entry.Claim.SessionID {
				public = entry.Claim.PlaySessionID
			}
		case entry.Claim.empty() && entry.Reserved:
			public = entry.ReservedPlaySessionID
		}
	}
	l.mu.Unlock()
	if public == "" {
		return "", ""
	}
	if resolved := a.IDStore.ResolveVirtualID(public); resolved != nil {
		if resolved.ServerID != server {
			return "", ""
		}
		return public, resolved.OriginalID
	}
	return public, public
}

// Only the outbound copy receives an inferred session. A late anonymous
// report must not gain ownership of local progress or a playback slot.
func (a *App) upstreamSessionReport(req *RequestContext, event sessionPlayingEvent) (map[string]any, sessionScope) {
	public, remote := event.Identity.PlaySessionID, playbackStringField(event.Body, "PlaySessionId")
	if public == "" && remote == "" {
		public, remote = a.recordedPlaybackSession(req, event.ServerID, event.VirtualItemID, event.Identity.SessionID)
	}
	scope := a.sharedSessionScope(req, event.ServerID, public, remote)
	if scope == sessionForeign {
		return nil, scope
	}
	body := maps.Clone(event.Body)
	for key := range body {
		if strings.EqualFold(key, "PlaySessionId") && key != "PlaySessionId" {
			delete(body, key)
		}
	}
	if remote != "" {
		body["PlaySessionId"] = remote
	}
	return body, scope
}

// Case variants that reached the fallback still share the same upstream device.
// Do not let an unverified query override the session selected for the body.
func (a *App) fallbackSessionReport(r *http.Request, server string, query url.Values, body any) (any, sessionScope) {
	req := requestContextFrom(r.Context())
	report, ok := body.(map[string]any)
	if !ok {
		public, remote := queryValue(r.URL.Query(), "PlaySessionId"), queryValue(query, "PlaySessionId")
		if public == "" {
			public, remote = a.recordedPlaybackSession(req, server, queryValue(r.URL.Query(), "ItemId"), queryValue(query, "SessionId"))
		}
		if remote != "" {
			setQueryValue(query, "PlaySessionId", remote)
		}
		return body, a.sharedSessionScope(req, server, public, remote)
	}
	for _, key := range []string{"ItemId", "SessionId", "PlaySessionId", "MediaSourceId"} {
		for name, value := range report {
			if name != key && strings.EqualFold(name, key) {
				if _, exists := report[key]; exists {
					return nil, sessionForeign
				}
				report[key] = value
				delete(report, name)
			}
		}
	}
	if session := queryValue(r.URL.Query(), "PlaySessionId"); session != "" {
		if supplied := playbackStringField(report, "PlaySessionId"); supplied != "" && supplied != session {
			return nil, sessionForeign
		}
		report["PlaySessionId"] = session
	}
	event := sessionPlayingEvent{VirtualItemID: playbackStringField(report, "ItemId"), Identity: playbackSessionIdentityFromBody(report), ServerID: server, Body: report}
	if target, found := a.translateSessionBodyIDs(report); found && target != server {
		return nil, sessionForeign
	}
	projected, scope := a.upstreamSessionReport(req, event)
	if scope != sessionForeign && queryValue(query, "PlaySessionId") != "" {
		setQueryValue(query, "PlaySessionId", playbackStringField(projected, "PlaySessionId"))
	}
	return projected, scope
}
