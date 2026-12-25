package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// streamRoute describes one media stream endpoint: the upstream path prefix
// ("/Videos" or "/Audio") and the label used in log lines.
type streamRoute struct {
	pathPrefix string
	label      string
}

var (
	videoStreamRoute = streamRoute{pathPrefix: "/Videos", label: "Stream"}
	audioStreamRoute = streamRoute{pathPrefix: "/Audio", label: "Audio stream"}
)

// maxStreamRedirectHops bounds the per-hop redirect walk for directRedirect: each
// hop is re-evaluated against the self-host rules, and a chain that never reaches
// an external target or real bytes is cut off as a bad gateway.
const maxStreamRedirectHops = 5

func (a *App) handleVideoProxy(w http.ResponseWriter, r *http.Request) {
	a.proxyStream(w, r, videoStreamRoute)
}

// itemRatingAllowedOnServer reports whether the item is within the user's
// parental policy on the given server. The second result is "confirmed": false
// when the rating (or an inherited parent rating) could not be read, so callers
// deny with 502 instead of allowing playback they could not verify (plan §8.6).
// It delegates to the inheritance-aware access check in parental_access.go.
func (a *App) itemRatingAllowedOnServer(r *http.Request, client *UpstreamClient, originalID string) (bool, bool) {
	return a.checkInstanceParentalAccess(r, client, originalID)
}

func (a *App) handleAudioProxy(w http.ResponseWriter, r *http.Request) {
	a.proxyStream(w, r, audioStreamRoute)
}

// proxyStream forwards a /Videos/{id}/... or /Audio/{id}/... request to the upstream
// that owns the item, keeping virtual IDs and the proxy token out of upstream URLs.
func (a *App) proxyStream(w http.ResponseWriter, r *http.Request, route streamRoute) {
	virtualItemID := r.PathValue("itemId")
	query := cloneValues(r.URL.Query())
	if a.Logger != nil {
		// The client's query may carry its own token; log only the safe shape.
		a.Logger.Debugf("%s request: itemId=%s, query=%s", route.label, virtualItemID, formatValuesForLog(query))
	}

	rest := r.PathValue("rest")
	if !safeDecodedPath(rest, true) || strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Resource handles are bound to their serving instance in StreamResources.
	// Let that handler validate the bound user/server directly rather than first
	// routing the parent item through an unrelated global primary.
	if strings.HasPrefix(rest, "eio-resource/") {
		a.serveStreamResource(w, r, virtualItemID, strings.TrimPrefix(rest, "eio-resource/"))
		return
	}
	if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.Playback != nil {
		a.proxyStrictPlaybackStream(w, r, route)
		return
	}
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), virtualItemID)
	if routeStatus != 0 {
		if routeStatus == http.StatusNotFound && a.Logger != nil {
			a.Logger.Warnf("%s: itemId=%s not found in mappings", route.label, virtualItemID)
		}
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	// Resolve a virtual MediaSourceId embedded in subtitle/attachment paths:
	// /Videos/{itemId}/{mediaSourceId}/Subtitles/...  or  .../Attachments/...
	// This only records a source-selection hint. The actual path rewrite is
	// deferred until the real target server and its original item id are known,
	// so a cross-source MediaSourceId is rewritten for the server that serves it.
	if slash := strings.IndexByte(rest, '/'); slash > 0 && queryValue(query, "MediaSourceId") == "" {
		if tail := rest[slash:]; strings.HasPrefix(tail, "/Subtitles/") || strings.HasPrefix(tail, "/Attachments/") {
			if a.IDStore.ResolveVirtualID(rest[:slash]) != nil {
				setQueryValue(query, "MediaSourceId", rest[:slash])
			}
		}
	}
	if !a.requireSubtitleSource(w, r, resolved, rest, query) {
		return
	}

	client, originalID, ok := a.resolveStreamTarget(w, r, resolved, virtualItemID, query)
	if !ok {
		return
	}
	// Parental gate on the ACTUAL source that will serve the bytes, before any
	// playback-slot change (plan §8.6): a restricted user may not play a source
	// above their ceiling even when the primary copy is allowed, and an
	// unconfirmable rating must not fall through to playback.
	if maxR, blockUnrated := a.parentalPolicyFor(r); maxR > 0 || blockUnrated {
		allowed, confirmed := a.itemRatingAllowedOnServer(r, client, originalID)
		if !confirmed {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Cannot verify content rating"})
			return
		}
		if !allowed {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Content restricted by parental rating"})
			return
		}
	}
	rest, ok = a.selectedSubtitlePath(w, rest, virtualItemID, client.ID, originalID, query)
	if !ok {
		return
	}
	a.resolvePlaySessionID(query)

	if !a.allowStreamVersion(w, r, client, originalID, versionSelection(query), rest) {
		return
	}
	// Authorization passed: commit the playback-slot switch to the target server.
	if client.ID != resolved.ServerID {
		if !a.switchPlaybackSlot(w, r, client.ID, resolved.ServerID, virtualItemID) {
			return
		}
	}
	upstreamPath := route.pathPrefix + "/" + originalID + "/" + escapeStreamRest(rest)
	reqCtx := requestContextFrom(r.Context())
	if a.Logger != nil {
		a.Logger.Infof("%s: %s/%s/%s -> [%s] %s",
			route.label, route.pathPrefix, virtualItemID, rest, client.Name, upstreamPath)
		if strings.Contains(strings.ToLower(rest), "/subtitles/") {
			a.Logger.Infof("playback_subtitle trace=%s item=%s server=%s original=%s source=%s track=%s", playbackTraceID(r), virtualItemID, client.ID, originalID, queryValue(query, "MediaSourceId"), rest)
		}
	}

	// Redirect mode used to hand the client a direct upstream stream URL. That URL
	// carries the shared account's access token, so the response boundary now
	// collapses it to a same-origin controlled media route (see the decision
	// below). A restricted user is always forced through the proxy (plan §8.6):
	// the client must never receive an upstream Location, so redirect mode is
	// bypassed for them entirely.
	redirectMax, redirectBlock := a.parentalPolicyFor(r)
	restrictedPlayback := redirectMax > 0 || redirectBlock
	if a.streamPlaybackMode(client) == "redirect" && !restrictedPlayback {
		timelineSession := streamRedirectTimelineSession(client, virtualItemID, query)
		redirectURL, err := client.BuildURL(upstreamPath, query, true, reqCtx)
		if err != nil {
			if !writePreparationError(w, err) {
				writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to prepare upstream stream URL"})
			}
			return
		}
		// Redirect mode used to hand the client an upstream URL carrying the
		// shared account's access token. The Location now goes through the single
		// client-URL decision: a target on one of the fixed upstream's origins is
		// collapsed to this proxy's same-origin controlled media route (a
		// registered resource handle), so the credential and the upstream address
		// never reach the client. Redirect mode has no proven external target, so
		// anything else fails explicitly instead of being guessed.
		routeRoot := strings.TrimPrefix(route.pathPrefix, "/")
		decision := decideClientResource(clientResourceRequest{
			Purpose:       clientResourceForMediaRedirect,
			Client:        client,
			Authorized:    true,
			ProxyHost:     r.Host,
			ResourceURI:   redirectURL,
			Target:        parseClientResourceTarget(redirectURL),
			PrivateValues: resourceQueryPrivateTokens(reqCtx, client.authSnapshot().AccessToken),
			MintLocalMedia: func() (string, bool) {
				return a.mintStreamRedirectMediaURL(reqCtx, client, redirectURL, virtualItemID, originalID, routeRoot,
					timelineSession, directStreamContainer(redirectURL, nil), isMediaStreamRest(rest))
			},
		})
		a.logClientResourceDecision(r, "stream-redirect", decision)
		if decision.Outcome != clientResourceLocalMedia {
			a.writeClientResourceFailure(w, decision)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", decision.URL)
		w.WriteHeader(http.StatusFound)
		return
	}

	a.forwardStream(w, r, client, upstreamPath, query, rest, virtualItemID, originalID)
}

// forwardStream performs the upstream request and copies the response back,
// rewriting HLS manifests so their URLs keep pointing at this proxy.
func (a *App) forwardStream(w http.ResponseWriter, r *http.Request, client *UpstreamClient, upstreamPath string, query url.Values, rest, virtualItemID, originalID string) {
	reqCtx := requestContextFrom(r.Context())
	// One cancelable child context covers the upstream fetch and its body for the
	// whole response. The parent request still cancels the upstream immediately;
	// the per-read idle guard (timeouts.streamIdle) uses the same cancel func to
	// abort one blocked read, and the deferred cancel releases the fetch once the
	// body is done. The copy layer never creates the request; this is the single
	// place that does.
	upstreamCtx, cancelUpstream := context.WithCancel(r.Context())
	defer cancelUpstream()
	timelineSession := ""
	if session := queryValue(query, "PlaySessionId"); session != "" {
		timelineSession = client.ID + "\x00" + virtualItemID + "\x00" + session
	}
	if reqCtx != nil && reqCtx.Playback != nil {
		timelineSession = client.ID + "\x00" + virtualItemID + "\x00" + reqCtx.Playback.AttemptID
	}
	if a.Logger != nil {
		a.Logger.Debugf("Stream request headers: Range=%q, Accept=%q, AE=%q",
			r.Header.Get("Range"), r.Header.Get("Accept"), r.Header.Get("Accept-Encoding"))
	}

	reqHeaders := streamRequestHeaders(r)
	// A manifest is always read and rewritten, so never ask the upstream to compress
	// it: a gzip-compressed body would be rewritten as opaque garbage.
	if strings.HasSuffix(strings.ToLower(rest), ".m3u8") {
		reqHeaders.Set("Accept-Encoding", "identity")
	}
	// Resolve the client identity once for this fetch. The first hop and every
	// manual follow below present the same snapshot, so a capture update or a
	// last-success fallback change cannot rename the client mid-stream; only the
	// credential is re-read per hop from the current auth snapshot.
	snapshot := client.resolveIdentitySnapshot(reqCtx, a.Identity, nil)
	// A HEAD probe is forwarded as HEAD (review B-2): the mux "GET" pattern also
	// serves HEAD, and asking the upstream for GET made it stream the whole item
	// only for net/http to discard the body. r.Method is threaded into every
	// manual redirect hop below for the same reason (acceptance §5).
	resp, err := client.StreamMethodWithIdentity(upstreamCtx, reqCtx, r.Method, upstreamPath, query, snapshot, reqHeaders)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return // client disconnected or timed out — not a server error
		}
		if writePreparationError(w, err) {
			return
		}
		if a.Logger != nil {
			a.Logger.Errorf("Stream error: itemId=%s upstream=%s: %s", virtualItemID, upstreamPath, redactURLInError(err))
		}
		if reqCtx != nil && reqCtx.Playback != nil {
			writeJSON(w, 502, map[string]any{"kind": "playback-media-unavailable", "message": "upstream media request failed"})
			return
		}
		a.writeUpstreamReadFailure(w, r, err)
		return
	}
	if reqCtx != nil && resp.Request != nil {
		copyCtx := *reqCtx
		copyCtx.ResourceQueryProvenance = requestContextResourceQueryProvenance(reqCtx).deriveRedirect(resp.Request.URL.String(), resourceQueryPrivateTokens(reqCtx, resp.Request.Header.Get("X-Emby-Token"))...)
		reqCtx = &copyCtx
	}
	defer func() {
		if resp != nil {
			resp.Body.Close()
		}
	}()

	// Redirect handling (plan §7.2 matrix). A restricted user is always proxied:
	// the client never receives an upstream Location, so an external CDN link can
	// only be relayed here. For an unrestricted user the configured switches
	// decide whether a safe external redirect is handed to the player.
	maxR, blockUnrated := a.parentalPolicyFor(r)
	restricted := maxR > 0 || blockUnrated
	directEffective := client.Config.DirectRedirect && !restricted
	if reqCtx != nil && reqCtx.Playback != nil {
		directEffective = false
	}
	followEffective := client.Config.FollowRedirects
	if isRedirectStatus(resp.StatusCode) {
		// Every Location goes through the single client-URL decision. A proven
		// external target may be handed to the player with its own signature
		// bytes; an upstream-origin target (or one carrying the shared account
		// credential) is only ever fetched here; a target that points back at
		// this proxy is refused instead of looping. Restricted users and strict
		// attempts stay on the relay-only path.
		if !directEffective && !followEffective {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream redirect not followed (followRedirects is off)"})
			return
		}
		// One hop at a time: the caller re-evaluates the next Location after this
		// fetch, so a target that leaves the trusted origin is decided again
		// instead of inheriting this hop's authority.
		followRedirect := func(target string) bool {
			followed, ferr := client.fetchMediaRedirectTarget(upstreamCtx, reqCtx, r.Method, target, snapshot, streamRequestHeaders(r), resp.Request)
			if ferr != nil {
				if errors.Is(ferr, context.Canceled) || errors.Is(ferr, context.DeadlineExceeded) {
					return false
				}
				if a.Logger != nil {
					a.Logger.Errorf("Stream redirect follow failed: itemId=%s: %s", virtualItemID, redactURLInError(ferr))
				}
				writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to follow upstream redirect"})
				return false
			}
			if resp != nil {
				resp.Body.Close()
			}
			resp = followed
			return true
		}
		for hop := 0; hop < maxStreamRedirectHops && resp != nil && isRedirectStatus(resp.StatusCode); hop++ {
			decision := a.decideStreamRedirect(r, client, reqCtx, resp)
			a.logClientResourceDecision(r, "stream-redirect", decision)
			switch decision.Outcome {
			case clientResourceExactURL:
				if directEffective {
					// Proven target's own signature: keep the original URI bytes
					// and never relay the upstream redirect's HTML body.
					writeClientResourceRedirect(w, resp, decision.URL, resp.StatusCode)
					return
				}
				if !followRedirect(decision.URL) {
					return
				}
			case clientResourceServerFollow, clientResourceLocalMedia:
				if !followEffective {
					writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream redirect requires internal follow but followRedirects is disabled"})
					return
				}
				if decision.URL == "" || !followRedirect(decision.URL) {
					return
				}
			default:
				a.writeClientResourceFailure(w, decision)
				return
			}
		}
		if resp != nil && isRedirectStatus(resp.StatusCode) {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Too many upstream redirects"})
			return
		}
	}

	// A HEAD probe asks only for the headers its GET would return, so it must not
	// read the body: nothing is written to a HEAD response anyway (review B-2).
	// The upstream already answered without a body; pass its headers through and
	// stop before the manifest/segment rewriting below, which would treat the
	// empty body as the media itself.
	if r.Method == http.MethodHead {
		copyStreamResponseHeaders(w, resp)
		// The GET for a playlist is rewritten by this proxy, so the upstream
		// Content-Length/validators/cache policy describe a different
		// representation than the bytes GET returns.
		if resp.StatusCode >= 200 && resp.StatusCode < 300 &&
			isPlaylistResponse(resp.Header.Get("Content-Type"), rest) &&
			resp.Header.Get("Content-Encoding") == "" {
			for _, name := range []string{"Content-Length", "ETag", "Last-Modified", "Cache-Control"} {
				w.Header().Del(name)
			}
		}
		w.WriteHeader(resp.StatusCode)
		return
	}

	contentType := resp.Header.Get("Content-Type")
	// A playlist is only rewritten when the upstream actually served one. A non-2xx
	// answer (or an error page that happens to look like a manifest) is passed through
	// verbatim with its real status, so a 404/500 is not masked as a 200.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && isPlaylistResponse(contentType, rest) &&
		resp.Header.Get("Content-Encoding") == "" {
		// A manifest read that fails mid-body must not be served as a truncated
		// 200 playlist: the player would seek into missing segments. Same rule
		// as the segment path below.
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHLSManifestSize+1))
		if readErr != nil {
			if a.Logger != nil {
				a.Logger.Errorf("Stream manifest read failed: itemId=%s upstream=%s: %s",
					virtualItemID, upstreamPath, redactURLInError(readErr))
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to read HLS manifest"})
			return
		}
		if len(body) > maxHLSManifestSize {
			if a.Logger != nil {
				a.Logger.Errorf("Stream manifest too large: itemId=%s upstream=%s: %d bytes",
					virtualItemID, upstreamPath, len(body))
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "HLS manifest exceeds size limit"})
			return
		}
		proxyToken := ""
		if reqCtx != nil {
			proxyToken = reqCtx.ProxyToken
		}
		// The manifest's own response URL is the prepared one already sent, so the
		// base URL needs no second authentication read. A test-constructed response
		// has no Request, and falls back to preparing the URL once more.
		baseURL := ""
		if resp.Request != nil && resp.Request.URL != nil {
			baseURL = resp.Request.URL.String()
		} else {
			prepared, err := client.BuildURL(upstreamPath, query, true, reqCtx)
			if err != nil {
				if !writePreparationError(w, err) {
					writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to prepare upstream stream URL"})
				}
				return
			}
			baseURL = prepared
		}
		var manifest string
		if reqCtx != nil && reqCtx.ProxyUser != nil {
			// Every authenticated proxied playlist uses bound local resource handles,
			// not just parental-restricted playlists. Redirect mode still preserves
			// its existing direct-delivery behavior before this manifest path.
			rewritten, rerr := a.RewriteM3U8ForItemWithResources(string(body), baseURL, proxyToken, resourceRewriteContext{
				UserID:          streamResourceUserID(reqCtx),
				VirtualItemID:   virtualItemID,
				ServerID:        client.ID,
				OriginalID:      originalID,
				Selection:       versionSelection(query),
				TimelineSession: timelineSession,
				AttemptID:       playbackAttemptFromContext(reqCtx),
				Capability:      playbackCapabilityFromContext(reqCtx),
				ManifestKey:     streamManifestWindowKey(upstreamPath, query),
			})
			if rerr != nil {
				if a.Logger != nil {
					a.Logger.Errorf("Stream resource rewrite failed: itemId=%s: %v", virtualItemID, rerr)
				}
				writeStreamResourceRewriteError(w, rerr)
				return
			}
			manifest = rewritten
		} else {
			var rerr error
			manifest, rerr = RewriteM3U8ForItemStrict(string(body), baseURL, virtualItemID, proxyToken)
			if rerr != nil {
				w.Header().Set("Cache-Control", "no-store")
				writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to rewrite HLS manifest"})
				return
			}
		}
		// Remember where each media segment starts so proxied segments can have
		// their fMP4 timeline restored to the playlist position (see
		// rewriteHLSSegmentBody).
		storeHLSSegmentPositions(timelineSession, rest, manifest)
		w.Header().Set("Content-Type", "application/x-mpegURL")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.WriteString(w, manifest)
		return
	}

	if a.Logger != nil {
		a.Logger.Infof("Stream upstream response: Status=%d, Type=%q, Len=%s, Encoding=%q, Range=%q",
			resp.StatusCode, contentType, resp.Header.Get("Content-Length"),
			resp.Header.Get("Content-Encoding"), resp.Header.Get("Content-Range"))
	}
	body, rewritten, readErr := rewriteHLSSegmentBody(r, resp, timelineSession, rest)
	if readErr != nil {
		if r.Context().Err() != nil {
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to read HLS segment"})
		return
	}
	if rewritten {
		copyStreamResponseHeaders(w, resp)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
		return
	}
	// 中文：启用读空闲时先探测首段可读性，未提交前超时回 504，已提交后由拷贝层
	// 终止 body 并记录安全分类。
	// With the optional read idle enabled, prove the media answer is readable
	// before its status line is committed: a stalled first read is a 504 instead
	// of a 200 that never sends a byte. Once bytes exist the response is
	// committed and the shared copy entry writes them before the same read's
	// error is handled (a trusted short length stays truncation). The probe is
	// skipped for error statuses so an upstream 404/416 body keeps its status.
	var prefix []byte
	var prefixErr error
	if idle := streamCopyIdleTimeout(a); idle > 0 && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		buffer := streamCopyBuffers.Get().(*[streamCopyBufferSize]byte)
		defer streamCopyBuffers.Put(buffer)
		read, readErr, timedOut := streamCopyReadIdlePrefix(resp.Body, buffer[:], idle, cancelUpstream)
		if r.Context().Err() != nil {
			return
		}
		if timedOut && read == 0 {
			a.logStreamCopy(r, "stream-first-read", streamCopyResult{Outcome: streamCopyOutcomeUpstreamIdleTimeout})
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusGatewayTimeout, map[string]any{"message": "Upstream media read timed out"})
			return
		}
		if read == 0 && readErr != nil && !errors.Is(readErr, io.EOF) {
			if errors.Is(readErr, context.Canceled) {
				return // the client canceled while the first read was blocked
			}
			a.logStreamCopy(r, "stream-first-read", streamCopyResult{Outcome: streamCopyOutcomeUpstreamReadFailed, Err: readErr})
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to read upstream media"})
			return
		}
		prefix, prefixErr = buffer[:read], readErr
	}
	copyStreamResponseHeaders(w, resp)
	w.WriteHeader(resp.StatusCode)
	// The final media body goes through the shared copy entry so this exit gets
	// the same bounded buffer, truncation/cancel attribution and safe accounting
	// as the resource and handoff exits.
	a.copyMediaStreamBodyWithCancel(w, r, resp, "stream", prefix, prefixErr, cancelUpstream)
}

// resolveStreamTarget returns the client and the original item id to stream from.
// A MediaSourceId that lives on another upstream switches the target, subject to the
// same server permission and concurrency rules as the primary instance.
func (a *App) resolveStreamTarget(w http.ResponseWriter, r *http.Request, resolved *routeResolution, virtualItemID string, query url.Values) (*UpstreamClient, string, bool) {
	virtualMediaSourceID := queryValue(query, "MediaSourceId")
	if virtualMediaSourceID == "" {
		if playSessionID := queryValue(query, "PlaySessionId"); playSessionID != "" {
			playSession := a.IDStore.ResolveVirtualID(playSessionID)
			if playSession != nil {
				if !a.canUseAggregatedServer(requestContextFrom(r.Context()), playSession.ServerID) {
					a.writeRouteAccessError(w, http.StatusForbidden)
					return nil, "", false
				}
				target := a.Upstream.ClientByID(playSession.ServerID)
				if target == nil || !target.IsOnline() {
					a.writeRouteAccessError(w, http.StatusServiceUnavailable)
					return nil, "", false
				}
				originalID, ok := a.IDStore.ResourceItem(virtualItemID, playSession, "session")
				if !ok {
					writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Play session does not belong to this item"})
					return nil, "", false
				}
				setQueryValue(query, "PlaySessionId", playSession.OriginalID)
				return target, originalID, true
			}
		}
		return resolved.Client, resolved.OriginalID, true
	}
	mediaSource := a.IDStore.ResolveVirtualID(virtualMediaSourceID)
	if mediaSource == nil {
		if a.Logger != nil {
			a.Logger.Warnf("Stream: MediaSourceId %s cannot be resolved to any server", virtualMediaSourceID)
		}
		return resolved.Client, resolved.OriginalID, true
	}
	// An explicit source stays bound to its server; it is never replaced by a
	// different usable replica of the item.
	if !a.canUseAggregatedServer(requestContextFrom(r.Context()), mediaSource.ServerID) {
		a.writeRouteAccessError(w, http.StatusForbidden)
		return nil, "", false
	}
	target := a.Upstream.ClientByID(mediaSource.ServerID)
	if target == nil || !target.IsOnline() {
		a.writeRouteAccessError(w, http.StatusServiceUnavailable)
		return nil, "", false
	}
	setQueryValue(query, "MediaSourceId", mediaSource.OriginalID)
	originalID, owns := a.IDStore.ResourceItem(virtualItemID, mediaSource, "source")
	if !owns {
		if a.Logger != nil {
			a.Logger.Warnf("Stream: MediaSourceId %s is on server [%s] with no matching copy of the item", virtualMediaSourceID, target.Name)
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "MediaSource does not belong to this item"})
		return nil, "", false
	}
	if publicSession := queryValue(query, "PlaySessionId"); publicSession != "" {
		session, matches := a.IDStore.sessionForSource(publicSession, virtualItemID, originalID, mediaSource)
		if !matches {
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Play session and selected version disagree; refresh playback info"})
			return nil, "", false
		}
		setQueryValue(query, "PlaySessionId", session)
	}
	if a.Logger != nil && mediaSource.ServerID != resolved.ServerID {
		a.Logger.Infof("Stream: switching to server [%s] for MediaSourceId %s", target.Name, virtualMediaSourceID)
	}
	return target, originalID, true
}

// switchPlaybackSlot enforces the concurrency limit on the server that will serve
// the stream and releases the previously held unit. Writes 429 and returns false
// when the target server is already at its limit.
//
// This runs for every per-resource stream request, so the target unit must be an
// idempotent touch: bumping its version per segment would invalidate the Started
// claim. The previous unit is released only after the ownership/version checks
// in ReleaseSwitchedSource, because a late segment of an older playback must not
// delete a newer session's unit on the server it switched away from.
func (a *App) switchPlaybackSlot(w http.ResponseWriter, r *http.Request, targetID, previousID string, virtualItemID string) bool {
	reqCtx := requestContextFrom(r.Context())
	identity := playbackSessionIdentityFromPlaySessionID(queryValue(r.URL.Query(), "PlaySessionId"))
	if !a.ensurePlaybackSlot(reqCtx, targetID, previousID, virtualItemID, identity) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "已达到最大同时播放数限制"})
		return false
	}
	return true
}

func (a *App) ensurePlaybackSlot(reqCtx *RequestContext, targetID, previousID, virtualItemID string, identity playbackSessionIdentity) bool {
	if a.PlaybackLimiter == nil || reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.ProxyUser.Role == "admin" {
		return true
	}
	cfg := a.ConfigStore.Snapshot()
	var maxConcurrent int
	found := false
	for _, u := range cfg.Upstream {
		if u.ID == targetID {
			maxConcurrent = u.MaxConcurrent
			found = true
			break
		}
	}
	if !found {
		return true
	}
	// A server with no configured limit still needs a recorded unit: the
	// compatibility cleanup endpoint proves ownership from the limiter, and
	// without a unit a legitimate unlimited session had no ownership path at all
	// (review F-11 remainder). A very large cap records/touches the unit without
	// enforcing a limit this server does not have; enforcement elsewhere reads the
	// configured value, not this call.
	previousVersion, ok := a.PlaybackLimiter.EnsureStreamSlot(reqCtx.ProxyUser.UserID, targetID, virtualItemID, playbackTrackingCap(maxConcurrent), identity)
	if !ok {
		return false
	}
	if targetID != previousID {
		a.PlaybackLimiter.ReleaseSwitchedSource(reqCtx.ProxyUser.UserID, previousID, virtualItemID, identity, previousVersion)
	}
	return true
}

// streamPlaybackMode returns the effective playback mode for an upstream, falling
// back to the global setting.
func (a *App) streamPlaybackMode(client *UpstreamClient) string {
	if mode := client.Config.PlaybackMode; mode != "" {
		return mode
	}
	return a.ConfigStore.Snapshot().Playback.Mode
}

// resolvePlaySessionID rewrites a virtual PlaySessionId in place and reports the
// upstream server that owns it.
func (a *App) resolvePlaySessionID(query url.Values) (string, bool) {
	playSessionID := queryValue(query, "PlaySessionId")
	if playSessionID == "" {
		return "", false
	}
	resolved := a.IDStore.ResolveVirtualID(playSessionID)
	if resolved == nil {
		return "", false
	}
	setQueryValue(query, "PlaySessionId", resolved.OriginalID)
	return resolved.ServerID, true
}

// streamRequestHeaders forwards the client headers needed for seeking and
// partial content.
func streamRequestHeaders(r *http.Request) http.Header {
	headers := http.Header{}
	names := []string{"Range"}
	// Viewer content negotiation must not override the selected upstream device.
	if administratorIdentityRequest(requestContextFrom(r.Context())) {
		names = append(names, "Accept-Encoding")
	}
	for _, name := range names {
		if value := r.Header.Get(name); value != "" {
			headers.Set(name, value)
		}
	}
	return headers
}

// streamRedirectTimelineSession keeps the same server/item/upstream-session scope
// forwardStream uses, so an HLS segment fetched through the controlled redirect
// resource still restores its fMP4 timeline position.
func streamRedirectTimelineSession(client *UpstreamClient, virtualItemID string, query url.Values) string {
	session := queryValue(query, "PlaySessionId")
	if client == nil || virtualItemID == "" || session == "" {
		return ""
	}
	return client.ID + "\x00" + virtualItemID + "\x00" + session
}

// isMediaStreamRest reports whether a /Videos|/Audio sub-path is the media body
// itself rather than a subtitle or attachment side resource: only the body may
// count as the playback-start observation.
func isMediaStreamRest(rest string) bool {
	lower := strings.ToLower(rest)
	return !strings.HasPrefix(lower, "subtitles/") && !strings.HasPrefix(lower, "attachments/") &&
		!strings.Contains(lower, "/subtitles/") && !strings.Contains(lower, "/attachments/")
}

// isPlaylistResponse accepts a route or a full URL as rest. Media types are
// case-insensitive, and Emby itself answers "application/x-mpegURL".
func isPlaylistResponse(contentType, rest string) bool {
	rest, _, _ = strings.Cut(rest, "?")
	return strings.Contains(strings.ToLower(contentType), "mpegurl") || strings.HasSuffix(strings.ToLower(rest), ".m3u8")
}

// streamResponseHeaders are the upstream headers worth passing through. Chunked
// transfer encoding is deliberately absent: the proxy re-frames every response
// with its own framing (io.Copy to an http.ResponseWriter), and copying the
// upstream's Transfer-Encoding verbatim would declare framing the body does not
// follow.
var streamResponseHeaders = []string{
	"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges",
	"Cache-Control", "ETag", "Last-Modified",
	"Content-Disposition", "Content-Encoding",
}

func copyStreamResponseHeaders(w http.ResponseWriter, resp *http.Response) {
	for _, name := range streamResponseHeaders {
		value := resp.Header.Get(name)
		if value == "" {
			continue
		}
		w.Header().Set(name, value)
	}
	// A throttled upstream (429/503) is the only response whose Retry-After the
	// client can act on: forwarding it lets the HLS loader back off for exactly
	// as long as the upstream asked instead of guessing. Any other status keeps
	// dropping it like every other upstream-only header.
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		if value := resp.Header.Get("Retry-After"); value != "" {
			w.Header().Set("Retry-After", value)
		}
	}
}

func (a *App) handleDeleteActiveEncodings(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	query := cloneValues(r.URL.Query())
	// The legacy cleanup endpoint has no session proof of its own: the upstream
	// shared account performs whatever the client names. Scope it to this account's
	// own counted playback units. Admin broadcast is safe only on idle servers.
	admin := reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role == "admin"
	userID := ""
	if reqCtx != nil && reqCtx.ProxyUser != nil {
		userID = reqCtx.ProxyUser.UserID
	}
	playSessionID := strings.TrimSpace(queryValue(query, "PlaySessionId"))
	ownsSession := func(serverID string) bool {
		if !admin && (a.PlaybackLimiter == nil || !a.PlaybackLimiter.OwnsPlaySession(userID, serverID, playSessionID)) {
			return false
		}
		return a.sharedSessionScope(reqCtx, serverID, playSessionID, queryValue(query, "PlaySessionId")) == sessionAllowed
	}
	// Administrators have no limiter reservation to prove a device-wide
	// deletion belongs to them. Never broadcast it on the shared device.
	if admin && playSessionID == "" {
		for key := range query {
			if outboundClientField(key) == "X-Emby-Device-Id" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
	}
	if !admin {
		if playSessionID == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		setQueryValue(query, "PlaySessionId", playSessionID)
		// Only the owned play session authorizes cleanup. The outbound
		// projection replaces any supplied DeviceId with the selected identity.
	}
	serverID, found := a.resolvePlaySessionID(query)
	if !found {
		// A regular account can clean an explicitly owned session by its native
		// ID too. Cleanup with no session proof is reserved for administrators.
		for _, client := range a.Upstream.OnlineClients() {
			if a.isServerAllowed(reqCtx, client.ID) && ownsSession(client.ID) {
				_ = a.forwardNoContent(r, client, http.MethodDelete, "/Videos/ActiveEncodings", query, nil)
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.isServerAllowed(reqCtx, serverID) || !ownsSession(serverID) {
		// Unknown, already-finished or another account's session: a stable no-op,
		// never a forwarded cleanup.
		if a.Logger != nil && !admin {
			a.Logger.Debugf("ActiveEncodings cleanup ignored: no active playback unit for the caller")
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if client := a.Upstream.ClientByID(serverID); client != nil && client.IsOnline() {
		_ = a.forwardNoContent(r, client, http.MethodDelete, "/Videos/ActiveEncodings", query, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}
