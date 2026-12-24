package backend

import (
	"net/http"
	"net/url"
)

type nativeSourceSession struct {
	serverID, sourceID, sessionID string
}

func annotateMediaSource(source map[string]any, client *UpstreamClient) {
	name, _ := source["Name"].(string)
	if name == "" {
		name = "默认版本"
	}
	source["Name"] = name + " (" + client.Name + ")"
	source["EioServerName"] = client.Name
	source["EioServerId"] = client.ID
}

func annotateItemSources(payload any, client *UpstreamClient) {
	if item, ok := payload.(map[string]any); ok {
		for _, source := range asItems(map[string]any{"Items": item["MediaSources"]}) {
			annotateMediaSource(source, client)
		}
	}
}

// A selected version owns both the playback request and its session. Merely
// translating its id while querying every server mixes unrelated sessions.
func (a *App) selectedPlaybackSource(w http.ResponseWriter, r *http.Request, resolved *routeResolution, body map[string]any, query url.Values) (*routeResolution, bool) {
	id, _ := body["MediaSourceId"].(string)
	if id == "" {
		id = queryValue(query, "MediaSourceId")
	}
	source := a.IDStore.ResolveVirtualID(id)
	if source == nil {
		return resolved, true
	}
	if !a.canUseAggregatedServer(requestContextFrom(r.Context()), source.ServerID) {
		a.writeRouteAccessError(w, http.StatusForbidden)
		return nil, false
	}
	client := a.Upstream.ClientByID(source.ServerID)
	if client == nil || !client.IsOnline() {
		a.writeRouteAccessError(w, http.StatusServiceUnavailable)
		return nil, false
	}
	itemID, ok := a.IDStore.ResourceItem(r.PathValue("itemId"), source, "source")
	if !ok {
		if a.Logger != nil {
			a.Logger.Warnf("playback_refused trace=%s item=%s server=%s source=%s kind=source-not-in-item", playbackTraceID(r), r.PathValue("itemId"), source.ServerID, source.OriginalID)
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Selected version does not belong to this item"})
		return nil, false
	}
	publicSession, _ := body["PlaySessionId"].(string)
	if publicSession == "" {
		publicSession = queryValue(query, "PlaySessionId")
	}
	if publicSession != "" {
		session, matches := a.IDStore.sessionForSource(publicSession, r.PathValue("itemId"), itemID, source)
		if !matches {
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Play session and selected version disagree; refresh playback info"})
			return nil, false
		}
		if _, exists := body["PlaySessionId"]; exists {
			body["PlaySessionId"] = session
		}
		if queryValue(query, "PlaySessionId") != "" {
			setQueryValue(query, "PlaySessionId", session)
		}
	}
	if _, exists := body["MediaSourceId"]; exists {
		body["MediaSourceId"] = source.OriginalID
	}
	if queryValue(query, "MediaSourceId") != "" {
		setQueryValue(query, "MediaSourceId", source.OriginalID)
	}
	a.logPlaybackSelection(r, "negotiate", r.PathValue("itemId"), source.ServerID, itemID, source.OriginalID, body)
	return &routeResolution{OriginalID: itemID, ServerID: source.ServerID, Client: client}, true
}
