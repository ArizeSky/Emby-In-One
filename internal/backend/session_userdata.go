package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
)

func (a *App) registerSessionAndUserStateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /Sessions/Playing", a.withContext(a.requireAuth(a.handleSessionPlaying)))
	mux.HandleFunc("POST /Sessions/Playing/Progress", a.withContext(a.requireAuth(a.handleSessionPlayingProgress)))
	mux.HandleFunc("POST /Sessions/Playing/Stopped", a.withContext(a.requireAuth(a.handleSessionPlayingStopped)))
	mux.HandleFunc("POST /Sessions/Capabilities", a.withContext(a.requireAuth(a.handleSessionsCapabilities)))
	mux.HandleFunc("POST /Sessions/Capabilities/Full", a.withContext(a.requireAuth(a.handleSessionsCapabilitiesFull)))
	mux.HandleFunc("POST /Users/{userId}/PlayingItems/{itemId}", a.withContext(a.requireAuth(a.handleUserPlayingItemStart)))
	mux.HandleFunc("DELETE /Users/{userId}/PlayingItems/{itemId}", a.withContext(a.requireAuth(a.handleUserPlayingItemStop)))
	mux.HandleFunc("POST /Users/{userId}/Items/{itemId}/UserData", a.withContext(a.requireAuth(a.handleUserItemUserData)))
	mux.HandleFunc("POST /Users/{userId}/FavoriteItems/{itemId}", a.withContext(a.requireAuth(a.handleFavoriteItemAdd)))
	mux.HandleFunc("DELETE /Users/{userId}/FavoriteItems/{itemId}", a.withContext(a.requireAuth(a.handleFavoriteItemRemove)))
}

func decodeOptionalJSON(r *http.Request) (any, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, nil
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func (a *App) translateSessionBodyIDs(body map[string]any) (string, bool) {
	// Selected sources own an exact physical item. Contradictory selections
	// fail rather than reporting playback against the primary copy.
	virtualItemID, _ := body["ItemId"].(string)
	publicSession, _ := body["PlaySessionId"].(string)

	resolutions := map[string]*ResolvedID{} // key → resolved
	for _, key := range []string{"ItemId", "MediaSourceId", "PlaySessionId"} {
		text, _ := body[key].(string)
		if text == "" {
			continue
		}
		resolved := a.IDStore.ResolveVirtualID(text)
		if resolved == nil {
			resolved = a.IDStore.ResolveByOriginalID(text)
		}
		if resolved != nil {
			resolutions[key] = resolved
			body[key] = resolved.OriginalID
		}
	}
	// Determine target server: prefer ItemId's server (matches Node.js)
	serverID := ""
	for _, key := range []string{"ItemId", "MediaSourceId", "PlaySessionId"} {
		if r, ok := resolutions[key]; ok {
			serverID = r.ServerID
			break
		}
	}
	for _, key := range []string{"MediaSourceId", "PlaySessionId"} {
		if target := resolutions[key]; target != nil && a.IDStore.ResolveVirtualID(virtualItemID) != nil {
			kind := "source"
			if key == "PlaySessionId" {
				kind = "session"
			}
			if itemID, ok := a.IDStore.ResourceItem(virtualItemID, target, kind); ok {
				body["ItemId"] = itemID
				serverID = target.ServerID
				if key == "MediaSourceId" && publicSession != "" {
					session, matches := a.IDStore.sessionForSource(publicSession, virtualItemID, itemID, target)
					if !matches {
						return "", false
					}
					body["PlaySessionId"] = session
				}
				break
			}
			return "", false
		}
	}

	if serverID == "" {
		// Last resort: check which server last served a PlaybackInfo for ItemId
		if virtualItemID != "" {
			if idx, ok := a.IDStore.GetActiveStream(virtualItemID); ok {
				serverID = idx
			}
		}
	}

	if a.Logger != nil {
		a.Logger.Debugf("Session translation: TargetServer=%s, MediaSourceId=%v, ItemId=%v, PlaySessionId=%v",
			serverID, body["MediaSourceId"], body["ItemId"], body["PlaySessionId"])
	}
	return serverID, serverID != ""
}

// recordSessionToWatchStore writes playback progress to the local WatchStore
// for non-admin users. virtualItemID is the pre-translation virtual ID.
// isStopped indicates whether the playback has ended (Stopped event).
//
// Field presence governs position updates: a body that does not carry
// PositionTicks (or carries an invalid one) must not overwrite the stored
// value, while an explicit 0 is a real position — rewind-to-start and the
// end-of-playback reset both rely on it. Late events from a superseded
// session are identified and dropped instead of overwriting newer state.
func (a *App) recordSessionToWatchStore(r *http.Request, virtualItemID string, body map[string]any, serverID string, isStopped bool) bool {
	if a.WatchStore == nil || virtualItemID == "" {
		return false
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.ProxyUser.Role == "admin" {
		return false
	}
	userID := reqCtx.ProxyUser.UserID

	// Read the existing record first: it is both the "keep known values"
	// fallback for fields the event does not carry, and the metadata window
	// for enrichment. A read error is not "no record" — skip the enrichment
	// decision on failure rather than treating the item as unseen.
	existing, progressErr := a.WatchStore.GetProgress(userID, virtualItemID)
	if progressErr != nil && a.Logger != nil {
		a.Logger.Warnf("WatchStore progress read error: %s", redactURLInError(progressErr))
	}

	titleID := sessionIdentityID(body)
	if !a.sessionEvents.AcceptEvent(userID, virtualItemID, titleID) {
		// A tracked newer session superseded this one: the event is stale,
		// not data to record.
		if a.Logger != nil {
			a.Logger.Debugf("Session event for %s belongs to a superseded session; dropped", virtualItemID)
		}
		return false
	}

	positionRaw, hasPositionField := numericInt64(body["PositionTicks"])
	hasPosition := hasPositionField && positionRaw >= 0
	runtimeRaw, hasRuntimeField := numericInt64(body["RunTimeTicks"])
	hasRuntime := hasRuntimeField && runtimeRaw >= 0
	originalItemID, _ := body["ItemId"].(string)

	p := &WatchProgress{
		ProxyUserID:    userID,
		VirtualItemID:  virtualItemID,
		ServerID:       serverID,
		OriginalItemID: originalItemID,
	}
	if existing != nil {
		p.PositionTicks, p.RuntimeTicks = existing.PositionTicks, existing.RuntimeTicks
		p.ItemType = existing.ItemType
		if p.ServerID == "" {
			p.ServerID = existing.ServerID
		}
		if p.OriginalItemID == "" {
			p.OriginalItemID = existing.OriginalItemID
		}
	}
	if hasPosition {
		p.PositionTicks = positionRaw
	}
	if hasRuntime {
		p.RuntimeTicks = runtimeRaw
	}

	// Auto-mark played if stopped near end (>= 90% of runtime). The rule only
	// applies to data the event actually carries either directly or via the
	// existing record; a stop without any position keeps what is stored.
	if isStopped && p.RuntimeTicks > 0 && p.PositionTicks > 0 {
		ratio := float64(p.PositionTicks) / float64(p.RuntimeTicks)
		if ratio >= 0.90 {
			p.Played = true
			p.PositionTicks = 0
		}
	}

	// Enrich with item metadata if not already stored.
	if a.watchMetadataNeedsRefresh(existing, serverID, originalItemID) {
		a.enrichWatchProgressMetadata(r, reqCtx, p, originalItemID, serverID)
	}

	if err := a.WatchStore.RecordProgress(p); err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("WatchStore record error: %s", redactURLInError(err))
		}
		return false
	}
	return true
}

// sessionIdentityID picks the strongest session identity a playback event
// carries: Emby's SessionId first, then the playback-scoped PlaySessionId.
// An empty result means the client provides no ordering information, and the
// event keeps plain receive-order semantics.
func sessionIdentityID(body map[string]any) string {
	if id, _ := body["SessionId"].(string); id != "" {
		return id
	}
	if id, _ := body["PlaySessionId"].(string); id != "" {
		return id
	}
	return ""
}

// enrichWatchProgressMetadata fetches item details from upstream and populates
// metadata fields on the WatchProgress (type, series info, name, etc.).
func (a *App) enrichWatchProgressMetadata(r *http.Request, reqCtx *RequestContext, p *WatchProgress, originalItemID string, serverID string) {
	if !a.canUseAggregatedServer(reqCtx, serverID) {
		return
	}
	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() || originalItemID == "" {
		return
	}
	q := url.Values{}
	q.Set("Fields", "ProviderIds")
	payload, err := client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Users/"+client.clientUserID()+"/Items/"+originalItemID, q, nil)
	if err != nil {
		return
	}
	item, ok := payload.(map[string]any)
	if !ok {
		return
	}
	registerResponseRelations(item, serverID, a.IDStore, nil)
	p.ItemType, _ = item["Type"].(string)
	p.Name, _ = item["Name"].(string)
	if year, ok := numericInt(item["ProductionYear"]); ok {
		p.ProductionYear = year
	}
	if providerIDs, ok := item["ProviderIds"].(map[string]any); ok {
		p.ProviderTmdb, _ = providerIDs["Tmdb"].(string)
	}
	if rt, ok := numericInt64(item["RunTimeTicks"]); ok && rt > 0 && p.RuntimeTicks == 0 {
		p.RuntimeTicks = rt
	}

	// Episode-specific: series info
	if p.ItemType == "Episode" {
		p.SeriesName, _ = item["SeriesName"].(string)
		if parentIdx, ok := numericInt(item["ParentIndexNumber"]); ok {
			p.ParentIndexNumber = parentIdx
		}
		if idx, ok := numericInt(item["IndexNumber"]); ok {
			p.IndexNumber = idx
		}
		// Map seriesId to virtual
		if seriesID, _ := item["SeriesId"].(string); seriesID != "" {
			p.SeriesOriginalID = seriesID
			p.SeriesVirtualID = a.IDStore.GetOrCreateVirtualID(seriesID, serverID)
		}
	}
}

// numericInt64 extracts an int64 from a JSON number (float64) or returns 0.
func numericInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(math.Round(n)), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

func (a *App) performUpstream(ctx *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) (*http.Response, error) {
	reqCtx := requestContextFrom(ctx.Context())
	return client.doRequest(ctx.Context(), reqCtx, method, path, query, body, client.requestHeaders(reqCtx, a.Identity), false)
}

// upstreamHTTPError reports that the upstream answered a session/userdata request
// with a non-2xx status. It is deliberately distinct from a transport failure: a
// transport failure means the event may still have happened upstream (the request
// could have been delivered before the connection dropped), while a non-2xx answer
// is an explicit refusal, so the event did not happen and must not be recorded
// locally.
type upstreamHTTPError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *upstreamHTTPError) Error() string {
	return fmt.Sprintf("upstream request failed: %s %s", e.Status, e.Body)
}

func asUpstreamHTTPError(err error) (*upstreamHTTPError, bool) {
	var uhe *upstreamHTTPError
	if errors.As(err, &uhe) {
		return uhe, true
	}
	return nil, false
}

// Bounded like UpstreamClient.RequestJSON: a hostile or broken upstream must
// not be able to OOM the proxy or inject unbounded content into client
// responses through these per-playback endpoints.
const (
	maxUpstreamErrorBodySize   = 64 << 10 // 64 KiB, mirrors RequestJSON
	maxUpstreamSessionBodySize = 1 << 20  // 1 MiB
)

func readUpstreamJSONOrNoContent(resp *http.Response) (int, any, error) {
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorBodySize))
		return resp.StatusCode, nil, &upstreamHTTPError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       string(bytes.TrimSpace(payload)),
		}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamSessionBodySize+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(raw) > maxUpstreamSessionBodySize {
		return resp.StatusCode, nil, fmt.Errorf("upstream response body exceeds %d bytes", maxUpstreamSessionBodySize)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil, nil
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, payload, nil
}

func (a *App) forwardNoContent(r *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) error {
	resp, err := a.performUpstream(r, client, method, path, query, body)
	if err != nil {
		return err
	}
	_, _, err = readUpstreamJSONOrNoContent(resp)
	return err
}

func (a *App) forwardJSONOrNoContent(r *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) (int, any, error) {
	resp, err := a.performUpstream(r, client, method, path, query, body)
	if err != nil {
		return 0, nil, err
	}
	return readUpstreamJSONOrNoContent(resp)
}

// writeUserdataForwardError maps a forwarded userdata error to the status the
// client should see: an explicit upstream refusal keeps its own status code,
// a preparation failure keeps its status, and a transport failure is a bad
// gateway. Answering 500 for an upstream 401/404 made clients treat a
// refusal as a server bug and hid the real cause.
func (a *App) writeUserdataForwardError(w http.ResponseWriter, err error) {
	if uhe, ok := asUpstreamHTTPError(err); ok {
		writeJSON(w, uhe.StatusCode, map[string]any{"message": "Upstream rejected the request: " + uhe.Status})
		return
	}
	if status, ok := preparationErrorStatus(err); ok {
		writeJSON(w, status, preparationErrorBody(err))
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed"})
}

func asBodyMap(payload any) (map[string]any, bool) {
	if payload == nil {
		return map[string]any{}, true
	}
	body, ok := payload.(map[string]any)
	return body, ok
}

// applySessionEvent applies the concurrency-slot ownership rules for one
// playback session event and reports what the caller may do with it.
//
// The slot decision is taken here rather than inside recordSessionToWatchStore
// because it must hold even when the local watch store is absent, disabled or
// rejects the write (W05). Permission, server attribution and identity checks
// stay in the handlers: this helper only runs for an event that was already
// attributed to a server.
func (a *App) applySessionEvent(r *http.Request, serverID, virtualItemID string, identity playbackSessionIdentity, kind playbackEventKind) playbackSessionVerdict {
	if a.PlaybackLimiter == nil {
		return playbackSessionVerdict{LocalProgress: true}
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return playbackSessionVerdict{LocalProgress: true}
	}
	userID := reqCtx.ProxyUser.UserID
	switch kind {
	case playbackEventStarted:
		return a.PlaybackLimiter.ClaimStarted(userID, serverID, virtualItemID, identity)
	case playbackEventProgress:
		return a.PlaybackLimiter.TouchProgress(userID, serverID, virtualItemID, identity)
	default:
		return a.PlaybackLimiter.StoppedRelease(userID, serverID, virtualItemID, identity)
	}
}

// finishStoppedSession closes out a Stopped event locally: the concurrency unit
// (through the ownership check) and, when the event may be attributed to the
// live session, the final local progress.
//
// It is used on every path whose caller was already authenticated and
// attributed to a server, including a preparation failure, an upstream refusal
// and an offline upstream (W06). A verified stop must not strand a unit or lose
// its last position, while an event that cannot prove ownership leaves the unit
// to the heartbeat timeout instead of deleting it blindly.
func (a *App) finishStoppedSession(r *http.Request, virtualItemID, serverID string, body map[string]any, identity playbackSessionIdentity, recordProgress bool) playbackSessionVerdict {
	verdict := a.applySessionEvent(r, serverID, virtualItemID, identity, playbackEventStopped)
	if recordProgress && verdict.LocalProgress {
		a.recordSessionToWatchStore(r, virtualItemID, body, serverID, true)
	}
	if verdict.Tracked && !verdict.Release && a.Logger != nil {
		a.Logger.Debugf("Stopped event for %s did not own the playback slot on server %s; slot kept until heartbeat expiry", virtualItemID, serverID)
	}
	return verdict
}

func (a *App) handleSessionPlaying(w http.ResponseWriter, r *http.Request) {
	// A request the strict playback ingress published a binding for is answered by
	// the attempt-scoped path only; the legacy translation below never sees it.
	if binding, strict := strictPlaybackBindingFor(requestContextFrom(r.Context())); strict {
		a.handleStrictSessionEvent(w, r, binding, playbackEventStarted)
		return
	}
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid session payload"})
		return
	}
	virtualItemID, _ := body["ItemId"].(string) // capture before translation
	identity := playbackSessionIdentityFromBody(body)
	serverID, found := a.translateSessionBodyIDs(body)
	if !found {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Cannot determine target server"})
		return
	}
	if !a.canUseAggregatedServer(requestContextFrom(r.Context()), serverID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	a.logPlaybackSelection(r, "start", virtualItemID, serverID, playbackStringField(body, "ItemId"), playbackStringField(body, "MediaSourceId"), body)
	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Server not found"})
		return
	}
	// Capture receipt order and the account scope before the request leaves the
	// process; statistics are only written for a confirmed 2xx.
	activityEvent := a.beginUpstreamActivityEvent(r, serverID, client, body)
	confirmed := false
	if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing", nil, body); err != nil {
		// A preparation failure means the request never left the process, so the
		// client gets the preparation status and no local progress is recorded for
		// a play event that was never announced upstream.
		if status, ok := preparationErrorStatus(err); ok {
			a.discardUpstreamActivityEvent(activityEvent)
			writeJSON(w, status, preparationErrorBody(err))
			return
		}
		// An explicit non-2xx answer is a refusal: the play event did not happen, so
		// it is not recorded locally. A transport failure is different — the request
		// may have been delivered before the connection dropped — so it keeps the
		// local record. Session events are fire-and-forget for Emby clients: both
		// cases answer 204.
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing upstream error (server %s): %v", serverID, redactURLInError(err))
		}
		if _, refused := asUpstreamHTTPError(err); refused {
			a.discardUpstreamActivityEvent(activityEvent)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	} else {
		confirmed = true
	}
	verdict := a.applySessionEvent(r, serverID, virtualItemID, identity, playbackEventStarted)
	if verdict.LocalProgress {
		a.recordSessionToWatchStore(r, virtualItemID, body, serverID, false)
	}
	// Register the session identity so later progress/stop events that still
	// carry an older session are recognised as superseded (S9). Only a Started
	// the limiter permitted may become the tracked live session: a refused
	// started belongs to the attempt a newer claim superseded, and registering
	// it would make the accepted attempt's own progress look superseded, so the
	// local watch store would silently stop receiving its position. Without a
	// tracked unit nothing is refused, which keeps the legacy behaviour.
	if verdict.Accepted || !verdict.Tracked {
		if sessionID := sessionIdentityID(body); sessionID != "" {
			if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil {
				a.sessionEvents.StartSession(reqCtx.ProxyUser.UserID, virtualItemID, sessionID)
			}
		}
	}
	a.recordUpstreamActivityEvent(r, activityEvent, serverID, virtualItemID, body, playbackEventStarted, confirmed, verdict)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSessionPlayingProgress(w http.ResponseWriter, r *http.Request) {
	if binding, strict := strictPlaybackBindingFor(requestContextFrom(r.Context())); strict {
		a.handleStrictSessionEvent(w, r, binding, playbackEventProgress)
		return
	}
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	virtualItemID, _ := body["ItemId"].(string)
	identity := playbackSessionIdentityFromBody(body)
	serverID, found := a.translateSessionBodyIDs(body)
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.isServerAllowed(requestContextFrom(r.Context()), serverID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Statistics are bound to the account and receipt order at send time.
	activityEvent := a.beginUpstreamActivityEvent(r, serverID, client, body)
	confirmed := false
	if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing/Progress", nil, body); err != nil {
		// Progress used to swallow every error as 204. A preparation failure is the
		// client's or the configuration's, and reporting it is what makes the
		// failure visible instead of looking like a successful report.
		if status, ok := preparationErrorStatus(err); ok {
			a.discardUpstreamActivityEvent(activityEvent)
			writeJSON(w, status, preparationErrorBody(err))
			return
		}
		// Same refusal rule as Sessions/Playing: an explicit non-2xx means the
		// progress event did not happen upstream, so it is not recorded locally,
		// while the client still gets the fire-and-forget 204.
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing/Progress upstream error (server %s): %v", serverID, redactURLInError(err))
		}
		if _, refused := asUpstreamHTTPError(err); refused {
			a.discardUpstreamActivityEvent(activityEvent)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	} else {
		confirmed = true
	}
	verdict := a.applySessionEvent(r, serverID, virtualItemID, identity, playbackEventProgress)
	if verdict.LocalProgress {
		a.recordSessionToWatchStore(r, virtualItemID, body, serverID, false)
	}
	a.recordUpstreamActivityEvent(r, activityEvent, serverID, virtualItemID, body, playbackEventProgress, confirmed, verdict)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSessionPlayingStopped(w http.ResponseWriter, r *http.Request) {
	if binding, strict := strictPlaybackBindingFor(requestContextFrom(r.Context())); strict {
		a.handleStrictSessionEvent(w, r, binding, playbackEventStopped)
		return
	}
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	virtualItemID, _ := body["ItemId"].(string)
	identity := playbackSessionIdentityFromBody(body)
	serverID, found := a.translateSessionBodyIDs(body)
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.isServerAllowed(requestContextFrom(r.Context()), serverID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() {
		// The upstream cannot hear the stop, but the playback did end. Finish it
		// locally so the concurrency unit is not stranded until the heartbeat
		// timeout and the last position is not lost (W06).
		a.finishStoppedSession(r, virtualItemID, serverID, body, identity, true)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	activityEvent := a.beginUpstreamActivityEvent(r, serverID, client, body)
	confirmed := false
	if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing/Stopped", nil, body); err != nil {
		if status, ok := preparationErrorStatus(err); ok {
			// The stop still has to release the concurrency unit and record the
			// local progress: leaving them behind would strand a playback permit.
			a.discardUpstreamActivityEvent(activityEvent)
			a.finishStoppedSession(r, virtualItemID, serverID, body, identity, true)
			writeJSON(w, status, preparationErrorBody(err))
			return
		}
		if _, refused := asUpstreamHTTPError(err); refused {
			// An explicit refusal means the stop was not registered upstream, so the
			// local progress is not written either. The concurrency unit is still
			// released when this event owns it: the client did stop playing, and
			// holding the unit would leak it. The client keeps the fire-and-forget 204.
			a.discardUpstreamActivityEvent(activityEvent)
			if a.Logger != nil {
				a.Logger.Warnf("Sessions/Playing/Stopped upstream error (server %s): %v", serverID, redactURLInError(err))
			}
			a.finishStoppedSession(r, virtualItemID, serverID, body, identity, false)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	} else {
		confirmed = true
	}
	verdict := a.finishStoppedSession(r, virtualItemID, serverID, body, identity, true)
	a.recordUpstreamActivityEvent(r, activityEvent, serverID, virtualItemID, body, playbackEventStopped, confirmed, verdict)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSessionsCapabilities(w http.ResponseWriter, r *http.Request) {
	a.broadcastCapabilities(w, r, "/Sessions/Capabilities", true)
}

func (a *App) handleSessionsCapabilitiesFull(w http.ResponseWriter, r *http.Request) {
	a.broadcastCapabilities(w, r, "/Sessions/Capabilities/Full", false)
}

// broadcastCapabilities relays a capabilities broadcast to every allowed
// upstream. Each upstream gets its own copy of the body, so preparing one
// upstream's identity can never modify the body another upstream will receive.
// A preparation failure is reported with its own status instead of being hidden
// behind the best-effort 204.
func (a *App) broadcastCapabilities(w http.ResponseWriter, r *http.Request, path string, forwardQuery bool) {
	body, err := decodeOptionalJSON(r)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	var query url.Values
	if forwardQuery {
		query = cloneValues(r.URL.Query())
	}
	for _, client := range a.allowedClients(reqCtx) {
		if err := a.forwardNoContent(r, client, http.MethodPost, path, query, body); err != nil {
			if status, ok := preparationErrorStatus(err); ok {
				writeJSON(w, status, preparationErrorBody(err))
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleUserPlayingItemStart(w http.ResponseWriter, r *http.Request) {
	// The strict ingress publishes a binding for /eio/playback/v1 attempts; such a
	// request is attributed to that attempt's own server and item only.
	if binding, strict := strictPlaybackBindingFor(requestContextFrom(r.Context())); strict {
		a.handleStrictUserPlayingItem(w, r, binding, true)
		return
	}
	a.handleUserPlayingItem(w, r, http.MethodPost)
}

func (a *App) handleUserPlayingItemStop(w http.ResponseWriter, r *http.Request) {
	if binding, strict := strictPlaybackBindingFor(requestContextFrom(r.Context())); strict {
		a.handleStrictUserPlayingItem(w, r, binding, false)
		return
	}
	a.handleUserPlayingItemCleanup(w, r)
}

func (a *App) handleUserPlayingItem(w http.ResponseWriter, r *http.Request, method string) {
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), r.PathValue("itemId"))
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	query := cloneValues(r.URL.Query())
	client, originalItem, selected := a.resolveStreamTarget(w, r, resolved, r.PathValue("itemId"), query)
	if !selected {
		return
	}
	path := "/Users/" + client.clientUserID() + "/PlayingItems/" + originalItem
	_ = a.forwardNoContent(r, client, method, path, query, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleUserItemUserData(w http.ResponseWriter, r *http.Request) {
	virtualItemID := r.PathValue("itemId")
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), virtualItemID)
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	body, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	var playedValue *bool
	if bodyMap, ok := body.(map[string]any); ok {
		if played, ok := bodyMap["Played"].(bool); ok {
			playedValue = &played
		}
	}
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, http.MethodPost, fmt.Sprintf("/Users/%s/Items/%s/UserData", resolved.Client.clientUserID(), resolved.OriginalID), nil, body)
	if err != nil {
		a.writeUserdataForwardError(w, err)
		return
	}
	// Dual-write: record played status to WatchStore for non-admin users. This runs
	// only after the upstream accepted the change, matching handleFavoriteItemAdd and
	// handleFavoriteItemRemove. Writing first left the local state permanently ahead of
	// the upstream whenever the forward failed — and MarkPlayed inserts a skeleton row
	// (server_index = 0) even for an item that was never watched.
	if a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" && playedValue != nil {
			if err := a.WatchStore.MarkPlayed(reqCtx.ProxyUser.UserID, virtualItemID, *playedValue); err != nil && a.Logger != nil {
				a.Logger.Warnf("WatchStore MarkPlayed error: %s", redactURLInError(err))
			}
		}
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	// Overlay local UserData for non-admin users. A local read failure must
	// never leave the shared upstream state in the body: it answers 502 the
	// same way an unverifiable upstream read already does.
	if err := a.sanitizeResponseUserDataScoped(r, virtualItemID, payload); err != nil {
		a.writeLocalWatchReadError(w, err)
		return
	}
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

func (a *App) handleFavoriteItemAdd(w http.ResponseWriter, r *http.Request) {
	virtualItemID := r.PathValue("itemId")
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), virtualItemID)
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	body, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, http.MethodPost, fmt.Sprintf("/Users/%s/FavoriteItems/%s", resolved.Client.clientUserID(), resolved.OriginalID), nil, body)
	if err != nil {
		a.writeUserdataForwardError(w, err)
		return
	}
	// Dual-write favorite
	if a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
			if err := a.WatchStore.SetFavoriteAliases(reqCtx.ProxyUser.UserID, a.IDStore.AliasVirtualIDs(virtualItemID), true); err != nil && a.Logger != nil {
				a.Logger.Warnf("WatchStore SetFavorite(true) error: %s", redactURLInError(err))
			}
		}
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	if err := a.sanitizeResponseUserDataScoped(r, virtualItemID, payload); err != nil {
		a.writeLocalWatchReadError(w, err)
		return
	}
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

func (a *App) handleFavoriteItemRemove(w http.ResponseWriter, r *http.Request) {
	virtualItemID := r.PathValue("itemId")
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), virtualItemID)
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	body, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, http.MethodDelete, fmt.Sprintf("/Users/%s/FavoriteItems/%s", resolved.Client.clientUserID(), resolved.OriginalID), nil, body)
	if err != nil {
		a.writeUserdataForwardError(w, err)
		return
	}
	// Dual-write favorite removal
	if a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
			if err := a.WatchStore.SetFavoriteAliases(reqCtx.ProxyUser.UserID, a.IDStore.AliasVirtualIDs(virtualItemID), false); err != nil && a.Logger != nil {
				a.Logger.Warnf("WatchStore SetFavorite(false) error: %s", redactURLInError(err))
			}
		}
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	if err := a.sanitizeResponseUserDataScoped(r, virtualItemID, payload); err != nil {
		a.writeLocalWatchReadError(w, err)
		return
	}
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}
