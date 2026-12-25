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
	"strings"
	"time"
)

func (a *App) registerSessionAndUserStateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /Sessions/Playing", a.withContext(a.requireAuth(a.handleSessionPlaying)))
	mux.HandleFunc("POST /Sessions/Playing/Progress", a.withContext(a.requireAuth(a.handleSessionPlayingProgress)))
	mux.HandleFunc("POST /Sessions/Playing/Stopped", a.withContext(a.requireAuth(a.handleSessionPlayingStopped)))
	mux.HandleFunc("POST /Sessions/Logout", a.withContext(a.requireAuth(a.handleSessionLogout)))
	mux.HandleFunc("POST /Sessions/Capabilities", a.withContext(a.requireAuth(a.handleSessionsCapabilities)))
	mux.HandleFunc("POST /Sessions/Capabilities/Full", a.withContext(a.requireAuth(a.handleSessionsCapabilitiesFull)))
	mux.HandleFunc("POST /Users/{userId}/PlayingItems/{itemId}", a.withContext(a.requireAuth(a.handleUserPlayingItemStart)))
	mux.HandleFunc("DELETE /Users/{userId}/PlayingItems/{itemId}", a.withContext(a.requireAuth(a.handleUserPlayingItemStop)))
	// Legacy MediaBrowser-generation progress/stop aliases. They normalize into
	// the native session-event chain and answer the legacy empty 200 contract.
	mux.HandleFunc("POST /Users/{userId}/PlayingItems/{itemId}/Progress", a.withContext(a.requireAuth(a.handleUserPlayingItemProgress)))
	mux.HandleFunc("POST /Users/{userId}/PlayingItems/{itemId}/Delete", a.withContext(a.requireAuth(a.handleUserPlayingItemStopAlias)))
	mux.HandleFunc("POST /Users/{userId}/PlayedItems/{itemId}", a.withContext(a.requireAuth(a.handlePlayedItem)))
	mux.HandleFunc("DELETE /Users/{userId}/PlayedItems/{itemId}", a.withContext(a.requireAuth(a.handlePlayedItem)))
	mux.HandleFunc("POST /Users/{userId}/PlayedItems/{itemId}/Delete", a.withContext(a.requireAuth(a.handlePlayedItem)))
	mux.HandleFunc("POST /Users/{userId}/Items/{itemId}/UserData", a.withContext(a.requireAuth(a.handleUserItemUserData)))
	// Per-viewer HideFromResume (design E.2): a local decision for regular users,
	// the existing upstream mode for the administrator's shared account.
	mux.HandleFunc("POST /Users/{userId}/Items/{itemId}/HideFromResume", a.withContext(a.requireAuth(a.handleHideFromResume)))
	mux.HandleFunc("POST /Users/{userId}/FavoriteItems/{itemId}", a.withContext(a.requireAuth(a.handleFavoriteItem)))
	mux.HandleFunc("DELETE /Users/{userId}/FavoriteItems/{itemId}", a.withContext(a.requireAuth(a.handleFavoriteItem)))
}

func decodeOptionalJSON(r *http.Request) (any, error) {
	return decodeOptionalBody(r, false)
}

func decodeOptionalBody(r *http.Request, exactNumbers bool) (any, error) {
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
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if exactNumbers {
		decoder.UseNumber()
	}
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing JSON")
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
	normalized, _ := normalizeFallbackPolicyPath(path)
	if strings.HasPrefix(normalized, "/sessions/playing") || strings.Contains(normalized, "/playingitems/") {
		body = a.sessionWireBody(client.ID, body)
		query = a.sessionWireValues(client.ID, query)
	} else if strings.HasPrefix(normalized, "/sessions/capabilities") {
		query = a.capabilityWireQuery(client.ID, query)
	}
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

type upstreamErrorTokenKey struct{}

func upstreamErrorToken(resp *http.Response) string {
	if resp.Request == nil {
		return ""
	}
	token, _ := resp.Request.Context().Value(upstreamErrorTokenKey{}).(string)
	return token
}

func readUpstreamJSONOrNoContent(resp *http.Response, token string) (int, any, error) {
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorBodySize))
		return resp.StatusCode, nil, &upstreamHTTPError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       string(bytes.TrimSpace(withoutUpstreamToken(payload, token))),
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
	_, _, err = readUpstreamJSONOrNoContent(resp, upstreamErrorToken(resp))
	return err
}

func (a *App) forwardJSONOrNoContent(r *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) (int, any, error) {
	resp, err := a.performUpstream(r, client, method, path, query, body)
	if err != nil {
		return 0, nil, err
	}
	return readUpstreamJSONOrNoContent(resp, upstreamErrorToken(resp))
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
// playback session event and reports the slot result.
//
// The slot decision is taken here rather than inside recordSessionToWatchStore
// because it must hold even when the local watch store is absent, disabled or
// rejects the write (W05). It is also deliberately the *only* thing this helper
// decides: whether the event may write the item's local progress is the
// progress-owner question (progress_owner.go), so the returned verdict never
// sets LocalProgress (B-1, design §5.1). Permission, server attribution and
// identity checks stay in the handlers: this helper only runs for an event that
// was already attributed to a server.
func (a *App) applySessionEvent(r *http.Request, serverID, virtualItemID string, identity playbackSessionIdentity, kind playbackEventKind) playbackSessionVerdict {
	if a.PlaybackLimiter == nil {
		return playbackSessionVerdict{}
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return playbackSessionVerdict{}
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
// (through the slot ownership check) and, when the progress owner accepts it,
// the final local position.
//
// It is used on every path whose caller was already authenticated and
// attributed to a server, including a preparation failure, an upstream refusal
// and an offline upstream (W06). A verified stop must not strand a unit or lose
// its last position, while an event that cannot prove ownership leaves the unit
// to the heartbeat timeout instead of deleting it blindly. The two decisions are
// independent: the slot release keeps its conservative rules, and the local
// progress belongs to whoever owns that item (design §5.3).
func (a *App) finishStoppedSession(r *http.Request, virtualItemID, serverID string, body map[string]any, identity playbackSessionIdentity, strictAttemptID string, recordProgress bool) (playbackSessionVerdict, progressCommitOutcome) {
	verdict := a.applySessionEvent(r, serverID, virtualItemID, identity, playbackEventStopped)
	outcome := progressCommitIgnored
	if recordProgress {
		outcome = a.recordSessionWatchProgress(r, virtualItemID, body, serverID, playbackEventStopped, identity, strictAttemptID, false)
		if outcome == progressCommitWritten {
			verdict.LocalProgress = true
		}
	}
	if verdict.Tracked && !verdict.Release && a.Logger != nil {
		a.Logger.Debugf("Stopped event for %s did not own the playback slot on server %s; slot kept until heartbeat expiry", virtualItemID, serverID)
	}
	return verdict, outcome
}

// writeLocalProgressFailure reports a stop whose local final position could not
// be stored. The playback itself ended and the concurrency unit is released
// independently; only the local persistence is retryable, so the answer is a
// retryable 502 instead of a 204 that pretends the position was saved (design
// §5.5).
func writeLocalProgressFailure(w http.ResponseWriter, outcome progressCommitOutcome) {
	writeJSON(w, http.StatusBadGateway, map[string]any{
		"message":            "the final playback position could not be stored",
		"kind":               "watch-progress-write-failed",
		"retryable":          outcome == progressCommitWriteFailed,
		"localProgressSaved": false,
	})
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
	// Reserve this start's local-progress admission before the request leaves the
	// process: the admission order, not the order of the upstream answers, decides
	// which start owns the item's progress (B-1, design §5.2).
	admission := a.admitSessionStart(r, virtualItemID, identity, "")
	// Capture receipt order and the account scope before the request leaves the
	// process; statistics are only written for a confirmed 2xx.
	activityEvent := a.beginUpstreamActivityEvent(r, serverID, client, body)
	confirmed := false
	if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing", nil, body); err != nil {
		// A preparation failure means the request never left the process, so the
		// client gets the preparation status and no local progress is recorded for
		// a play event that was never announced upstream.
		if status, ok := preparationErrorStatus(err); ok {
			a.abortSessionStart(admission)
			a.discardUpstreamActivityEvent(activityEvent)
			writeJSON(w, status, preparationErrorBody(err))
			return
		}
		// An explicit non-2xx answer is a refusal: the play event did not happen, so
		// it is not recorded locally and it confirms no start order. A transport
		// failure is different — the request may have been delivered before the
		// connection dropped — so it keeps the local record and confirms the start
		// as unknown-but-delivered. Session events are fire-and-forget for Emby
		// clients: both cases answer 204.
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing upstream error (server %s): %v", serverID, redactURLInError(err))
		}
		if _, refused := asUpstreamHTTPError(err); refused {
			a.abortSessionStart(admission)
			a.discardUpstreamActivityEvent(activityEvent)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	} else {
		confirmed = true
	}
	a.confirmSessionStart(admission)
	verdict := a.applySessionEvent(r, serverID, virtualItemID, identity, playbackEventStarted)
	// The slot verdict no longer decides the local write; the progress owner does.
	// A refused slot therefore neither grants nor denies the item's progress, and a
	// written position is not a slot claim (design §5.6).
	if a.recordSessionToWatchStore(r, virtualItemID, body, serverID, playbackEventStarted, identity, "") {
		verdict.LocalProgress = true
	}
	a.recordUpstreamActivityEvent(r, activityEvent, serverID, virtualItemID, body, playbackEventStarted, confirmed, verdict)
	w.WriteHeader(http.StatusNoContent)
}

// sessionPlayingEvent is one playback-session event that has already been decoded
// and attributed: the local virtual item, the upstream-shaped body and the
// physical server it belongs to.
//
// It is the narrow parameter interface between the request decoders and the
// native processing chain. The canonical Sessions/Playing* endpoints decode their
// legacy JSON into it unchanged; the legacy PlayingItems progress/stop aliases
// normalize their query/body into the same struct, so both then share the local
// progress ownership, event ordering, concurrency-slot ownership, upstream
// refusal handling and activity accounting without duplicating any of it.
type sessionPlayingEvent struct {
	// VirtualItemID is the proxy-facing item the event describes. It is captured
	// before ID translation, so local watch rows and slot keys always name a
	// virtual ID.
	VirtualItemID string
	// Body is the payload forwarded to the upstream. ItemId and the optional
	// MediaSourceId/PlaySessionId are already translated to upstream IDs.
	Body map[string]any
	// Identity orders the event against the item's other playback attempts. It is
	// built from the client-visible values before translation.
	Identity playbackSessionIdentity
	// ServerID is the physical upstream the event must be forwarded to.
	ServerID string
}

// decodeLegacySessionEvent decodes the canonical Sessions/Playing* JSON protocol
// and translates its IDs. A false result keeps the historical fire-and-forget
// decode failure: the caller answers its own success status without forwarding or
// recording anything.
func (a *App) decodeLegacySessionEvent(r *http.Request) (sessionPlayingEvent, bool) {
	var event sessionPlayingEvent
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		return event, false
	}
	body, ok := asBodyMap(payload)
	if !ok {
		return event, false
	}
	event.VirtualItemID, _ = body["ItemId"].(string)
	event.Identity = playbackSessionIdentityFromBody(body)
	serverID, found := a.translateSessionBodyIDs(body)
	if !found {
		return event, false
	}
	event.Body = body
	event.ServerID = serverID
	return event, true
}

// sessionEventUpstreamPath chooses the upstream endpoint a locally verified
// session event is forwarded to.
//
// Only the canonical Sessions endpoints have been observed from real clients: the
// HXD native client and the Web player both report /Sessions/Playing/Progress and
// /Sessions/Playing/Stopped, and no
// observed client needs the legacy alias path upstream. A limited Emby-compatible
// upstream does not necessarily implement the PlayingItems aliases, so the
// normalized event always leaves through the canonical endpoint. A concrete client
// difference belongs here, not in the shared processing chain.
func sessionEventUpstreamPath(kind playbackEventKind) string {
	if kind == playbackEventStopped {
		return "/Sessions/Playing/Stopped"
	}
	return "/Sessions/Playing/Progress"
}

// serveSessionProgressEvent runs the native progress chain for one verified
// event. successStatus is the protocol answer of the entry point that decoded it
// (204 for Sessions/Playing/Progress, 200 for the legacy PlayingItems alias); the
// processing, ownership and upstream semantics are identical.
func (a *App) serveSessionProgressEvent(w http.ResponseWriter, r *http.Request, event sessionPlayingEvent, successStatus int) {
	if !a.isServerAllowed(requestContextFrom(r.Context()), event.ServerID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	client := a.Upstream.ClientByID(event.ServerID)
	report, scope := a.upstreamSessionReport(requestContextFrom(r.Context()), event)
	if client == nil || !client.IsOnline() || scope == sessionForeign {
		// Progress is the client's local fact and storing it does not depend on the
		// upstream being reachable. Run the same slot/ownership bookkeeping and local
		// write as the online path, but record no upstream activity (the upstream
		// never saw the event). Without this an offline window silently dropped the
		// position until the next online report (review 04/P2-3).
		verdict := a.applySessionEvent(r, event.ServerID, event.VirtualItemID, event.Identity, playbackEventProgress)
		if a.recordSessionToWatchStore(r, event.VirtualItemID, event.Body, event.ServerID, playbackEventProgress, event.Identity, "") {
			verdict.LocalProgress = true
		}
		w.WriteHeader(successStatus)
		return
	}
	// Statistics are bound to the account and receipt order at send time.
	activityEvent := a.beginUpstreamActivityEvent(r, event.ServerID, client, event.Body)
	confirmed := false
	if err := a.forwardNoContent(r, client, http.MethodPost, sessionEventUpstreamPath(playbackEventProgress), nil, report); err != nil {
		// A preparation failure is the client's or the configuration's, and
		// reporting it is what makes the failure visible instead of looking like a
		// successful report.
		if status, ok := preparationErrorStatus(err); ok {
			a.discardUpstreamActivityEvent(activityEvent)
			writeJSON(w, status, preparationErrorBody(err))
			return
		}
		// Same refusal rule as Sessions/Playing: an explicit non-2xx means the
		// progress event did not happen upstream, so it is not recorded locally,
		// while the client still gets the fire-and-forget success answer.
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing/Progress upstream error (server %s): %v", event.ServerID, redactURLInError(err))
		}
		if _, refused := asUpstreamHTTPError(err); refused {
			a.discardUpstreamActivityEvent(activityEvent)
			w.WriteHeader(successStatus)
			return
		}
	} else {
		confirmed = true
	}
	verdict := a.applySessionEvent(r, event.ServerID, event.VirtualItemID, event.Identity, playbackEventProgress)
	if a.recordSessionToWatchStore(r, event.VirtualItemID, event.Body, event.ServerID, playbackEventProgress, event.Identity, "") {
		verdict.LocalProgress = true
	}
	a.recordUpstreamActivityEvent(r, activityEvent, event.ServerID, event.VirtualItemID, event.Body, playbackEventProgress, confirmed, verdict)
	w.WriteHeader(successStatus)
}

// serveSessionStoppedEvent runs the native stop chain for one verified event.
// successStatus follows the same rule as serveSessionProgressEvent.
func (a *App) serveSessionStoppedEvent(w http.ResponseWriter, r *http.Request, event sessionPlayingEvent, successStatus int) {
	if !a.isServerAllowed(requestContextFrom(r.Context()), event.ServerID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	client := a.Upstream.ClientByID(event.ServerID)
	report, scope := a.upstreamSessionReport(requestContextFrom(r.Context()), event)
	if client == nil || !client.IsOnline() || scope == sessionForeign {
		// The upstream cannot hear the stop, but the playback did end. Finish it
		// locally so the concurrency unit is not stranded until the heartbeat
		// timeout and the last position is not lost (W06).
		a.finishStoppedSession(r, event.VirtualItemID, event.ServerID, event.Body, event.Identity, "", true)
		w.WriteHeader(successStatus)
		return
	}
	activityEvent := a.beginUpstreamActivityEvent(r, event.ServerID, client, event.Body)
	confirmed := false
	upstreamKind := playbackEventStopped
	if scope == sessionUnscoped {
		upstreamKind = playbackEventProgress
	}
	if err := a.forwardNoContent(r, client, http.MethodPost, sessionEventUpstreamPath(upstreamKind), nil, report); err != nil {
		if status, ok := preparationErrorStatus(err); ok {
			// The stop still has to release the concurrency unit and record the
			// local progress: leaving them behind would strand a playback permit.
			a.discardUpstreamActivityEvent(activityEvent)
			a.finishStoppedSession(r, event.VirtualItemID, event.ServerID, event.Body, event.Identity, "", true)
			writeJSON(w, status, preparationErrorBody(err))
			return
		}
		if _, refused := asUpstreamHTTPError(err); refused {
			// An explicit refusal means the stop was not registered upstream, so the
			// local progress is not written either. The concurrency unit is still
			// released when this event owns it: the client did stop playing, and
			// holding the unit would leak it. The client keeps the fire-and-forget
			// success answer.
			a.discardUpstreamActivityEvent(activityEvent)
			if a.Logger != nil {
				a.Logger.Warnf("Sessions/Playing/Stopped upstream error (server %s): %v", event.ServerID, redactURLInError(err))
			}
			a.finishStoppedSession(r, event.VirtualItemID, event.ServerID, event.Body, event.Identity, "", false)
			w.WriteHeader(successStatus)
			return
		}
	} else {
		confirmed = true
	}
	verdict, outcome := a.finishStoppedSession(r, event.VirtualItemID, event.ServerID, event.Body, event.Identity, "", true)
	a.recordUpstreamActivityEvent(r, activityEvent, event.ServerID, event.VirtualItemID, event.Body, playbackEventStopped, confirmed, verdict)
	if outcome.writeFailed() {
		writeLocalProgressFailure(w, outcome)
		return
	}
	w.WriteHeader(successStatus)
}

func (a *App) handleSessionPlayingProgress(w http.ResponseWriter, r *http.Request) {
	if binding, strict := strictPlaybackBindingFor(requestContextFrom(r.Context())); strict {
		a.handleStrictSessionEvent(w, r, binding, playbackEventProgress)
		return
	}
	event, ok := a.decodeLegacySessionEvent(r)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	a.serveSessionProgressEvent(w, r, event, http.StatusNoContent)
}

func (a *App) handleSessionPlayingStopped(w http.ResponseWriter, r *http.Request) {
	if binding, strict := strictPlaybackBindingFor(requestContextFrom(r.Context())); strict {
		a.handleStrictSessionEvent(w, r, binding, playbackEventStopped)
		return
	}
	event, ok := a.decodeLegacySessionEvent(r)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	a.serveSessionStoppedEvent(w, r, event, http.StatusNoContent)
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

// playingItemStopStatus captures the status the legacy cleanup handler answered,
// so the progress-owner bookkeeping runs only for a stop the route accepted.
type playingItemStopStatus struct {
	http.ResponseWriter
	status int
}

func (w *playingItemStopStatus) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *playingItemStopStatus) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(data)
}

// handleUserPlayingItemStop answers DELETE /Users/{userId}/PlayingItems/{itemId},
// the legacy stop-compatibility entry. It keeps forwarding the upstream cleanup
// unchanged and takes part in the same progress-owner rules as
// /Sessions/Playing/Stopped: the attempt the item's local progress belongs to is
// closed, so a later Progress can no longer overwrite the final position. The
// DELETE carries no position, so it never invents one — only the ownership
// bookkeeping runs.
func (a *App) handleUserPlayingItemStop(w http.ResponseWriter, r *http.Request) {
	if binding, strict := strictPlaybackBindingFor(requestContextFrom(r.Context())); strict {
		a.handleStrictUserPlayingItem(w, r, binding, false)
		return
	}
	recorder := &playingItemStopStatus{ResponseWriter: w}
	a.handleUserPlayingItemCleanup(recorder, r)
	if recorder.status != 0 && recorder.status != http.StatusNoContent {
		// The route rejected the stop (unknown item, foreign server, refused
		// grant): it did not happen, so it closes nothing.
		return
	}
	identity := playbackSessionIdentity{}
	if sessionID := queryValue(r.URL.Query(), "SessionId"); sessionID != "" {
		identity.SessionID = sessionID
	}
	if playSessionID := queryValue(r.URL.Query(), "PlaySessionId"); playSessionID != "" {
		identity.PlaySessionID = playSessionID
	}
	a.commitSessionProgress(playbackProgressUserID(r), r.PathValue("itemId"), progressOwnerEvent{
		Kind:     playbackEventStopped,
		Identity: identity,
	}, nil)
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

func (a *App) resolveUserStateWrite(w http.ResponseWriter, r *http.Request, virtualItemID string) *routeResolution {
	reqCtx := requestContextFrom(r.Context())
	resolved, routeStatus := a.resolveRouteForRequest(reqCtx, virtualItemID)
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return nil
	}
	if !a.requireServerAccess(w, r, resolved) {
		return nil
	}
	// The physical instance is fixed before anything is written: a denied or
	// unconfirmable rating must not reach the upstream or the local store.
	allowed, confirmed := a.checkInstanceParentalAccess(r, resolved.Client, resolved.OriginalID)
	if !allowed {
		if !confirmed {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Cannot verify content rating"})
		} else {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Content restricted by parental rating"})
		}
		return nil
	}
	return resolved
}

func (a *App) prepareUserStateWrite(w http.ResponseWriter, r *http.Request) (*routeResolution, any) {
	payload, err := decodeOptionalBody(r, true)
	body, ok := asBodyMap(payload)
	if err != nil || !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return nil, nil
	}
	if status, message := a.checkSessionCompatUser(r, r.URL.Query(), body); status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return nil, nil
	}
	return a.resolveUserStateWrite(w, r, r.PathValue("itemId")), payload
}

type userStatePatch struct {
	played, favorite *bool
	position         *int64
}

func parseUserStatePatch(body map[string]any) (userStatePatch, bool) {
	var patch userStatePatch
	for field, dest := range map[string]**bool{"Played": &patch.played, "IsFavorite": &patch.favorite} {
		if raw := body[field]; raw != nil {
			value, ok := raw.(bool)
			if !ok {
				return patch, false
			}
			*dest = &value
		}
	}
	if raw := body["PlaybackPositionTicks"]; raw != nil {
		n, ok := raw.(json.Number)
		if !ok {
			return patch, false
		}
		value, err := n.Int64()
		if err != nil || value < 0 {
			return patch, false
		}
		patch.position = &value
	}
	return patch, true
}

func (a *App) handleUserItemUserData(w http.ResponseWriter, r *http.Request) {
	resolved, body := a.prepareUserStateWrite(w, r)
	if resolved == nil {
		return
	}
	fields, _ := asBodyMap(body)
	patch, ok := parseUserStatePatch(fields)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid Played, IsFavorite or PlaybackPositionTicks"})
		return
	}
	path := fmt.Sprintf("/Users/%s/Items/%s/UserData", resolved.Client.clientUserID(), resolved.OriginalID)
	a.forwardUserState(w, r, resolved, path, body, patch)
}

func (a *App) handleFavoriteItem(w http.ResponseWriter, r *http.Request) {
	resolved, body := a.prepareUserStateWrite(w, r)
	if resolved == nil {
		return
	}
	favorite := r.Method == http.MethodPost
	path := fmt.Sprintf("/Users/%s/FavoriteItems/%s", resolved.Client.clientUserID(), resolved.OriginalID)
	a.forwardUserState(w, r, resolved, path, body, userStatePatch{favorite: &favorite})
}

func writeUserStateUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{"message": "Local watch state unavailable", "retryable": true})
}

func (a *App) forwardUserState(w http.ResponseWriter, r *http.Request, resolved *routeResolution, path string, body any, patch userStatePatch) {
	virtualItemID := r.PathValue("itemId")
	reqCtx := requestContextFrom(r.Context())
	userID := ""
	if reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
		userID = reqCtx.ProxyUser.UserID
	}
	var set containerPlaybackSet
	var aliases []string
	if userID != "" {
		if a.WatchStore == nil {
			writeUserStateUnavailable(w)
			return
		}
		if patch.favorite != nil {
			aliases = a.IDStore.AliasVirtualIDs(virtualItemID)
			if err := a.WatchStore.writeFavoriteAliases(userID, aliases, *patch.favorite, true); err != nil {
				writeUserStateUnavailable(w)
				return
			}
		}
		if patch.played != nil {
			var ok bool
			set, ok = a.verifyContainerPlayed(w, r, reqCtx, userID, virtualItemID)
			if !ok {
				return
			}
		}
	}
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, r.Method, path, nil, body)
	if err != nil {
		a.writeUserdataForwardError(w, err)
		return
	}
	if userID != "" {
		if patch.favorite != nil {
			if err := a.WatchStore.SetFavoriteAliases(userID, aliases, *patch.favorite); err != nil {
				writeUserStateUnavailable(w)
				return
			}
		}
		if patch.played != nil && !a.applyContainerPlayed(w, userID, virtualItemID, *patch.played, set, time.Time{}) {
			return
		}
		if patch.position != nil {
			fields, _ := asBodyMap(body)
			event := map[string]any{"ItemId": resolved.OriginalID, "PositionTicks": *patch.position}
			if a.recordSessionWatchProgress(r, virtualItemID, event, resolved.ServerID, playbackEventProgress, playbackSessionIdentityFromBody(fields), "", false) == progressCommitWriteFailed {
				writeUserStateUnavailable(w)
				return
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
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	// Favorite acknowledgements can also contain a single UserData field.
	if a.responsePrivacyMode(r) != privacyPassThrough {
		sanitizer := a.privacySanitizer(r)
		sanitizer.forceRootUserData = true
		sanitizer.sanitize(payload, sanitizer.identity(virtualItemID))
		if sanitizer.err != nil {
			a.writeLocalWatchReadError(w, sanitizer.err)
			return
		}
	}
	writeJSON(w, status, payload)
}
