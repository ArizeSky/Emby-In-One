package backend

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
)

func (a *App) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	resolved, routeStatus := a.resolveRouteForRequest(requestContextFrom(r.Context()), r.PathValue("itemId"))
	if routeStatus != 0 {
		if routeStatus == http.StatusNotFound && a.Logger != nil {
			a.Logger.Warnf("PlaybackInfo: itemId=%s not found in mappings", r.PathValue("itemId"))
		}
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	query := cloneValues(r.URL.Query())
	body := map[string]any{}
	if r.Method == http.MethodPost && r.Body != nil {
		// A malformed body must not be silently dropped: forwarding an empty body
		// upstream would produce a confusing result. Report it as a bad request.
		decoded, _, ok := readPlaybackInfoBody(r)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid request body"})
			return
		}
		body = decoded
	}
	var selected bool
	resolved, selected = a.selectedPlaybackSource(w, r, resolved, body, query)
	if !selected {
		return
	}
	// Concurrent playback limit check for regular users. The reservation token binds
	// this PlaybackInfo attempt to its unit so the failure paths below cannot
	// release a unit a later reservation already replaced (W05).
	var reservation playbackSlotReservation
	if limiterUserID, ok := a.playbackLimiterKey(reqCtx, r, resolved.ServerID); ok {
		var maxConcurrent int
		for _, u := range a.ConfigStore.Snapshot().Upstream {
			if u.ID == resolved.ServerID {
				maxConcurrent = u.MaxConcurrent
				break
			}
		}
		var allowed bool
		reservation, allowed = a.PlaybackLimiter.TryReserve(limiterUserID, resolved.ServerID, r.PathValue("itemId"), playbackTrackingCap(maxConcurrent))
		if !allowed {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "已达到最大同时播放数限制"})
			return
		}
	}
	if reqCtx != nil && reqCtx.PlaybackNegotiation != nil {
		reqCtx.PlaybackNegotiation.reservation = reservation
	}
	instances := a.collectAllowedInstances(reqCtx, resolved)
	if a.Logger != nil {
		a.Logger.Debugf("PlaybackInfo: itemId=%s → server=[%s] originalId=%s, instances=%d",
			r.PathValue("itemId"), resolved.Client.Name, resolved.OriginalID, len(instances))
	}

	// Remove proxy token from query before forwarding to upstream
	stripProxyCredentialQuery(query)

	var base map[string]any
	baseServerID := resolved.ServerID
	allMediaSources := []map[string]any{}
	var sourceSessions []nativeSourceSession
	// Direct stream URLs are rewritten once the whole candidate set is known, so
	// the resource registration is atomic and a full store fails the request
	// instead of silently handing the client an unbound URL.
	directStreams := []playbackDirectStream{}
	maxR, blockUnrated := a.parentalPolicyFor(r)
	restricted := maxR > 0 || blockUnrated
	_, hasBodySelection := body["MediaSourceId"]
	explicitSelected := hasBodySelection || queryValue(query, "MediaSourceId") != ""
	selectedServerID := resolved.ServerID
	anyDenied := false
	anyUnconfirmed := false
	releaseSlot := func() {
		if a.PlaybackLimiter != nil {
			a.PlaybackLimiter.ReleaseReservation(reservation)
		}
	}
	// Copies are asked concurrently; a slow copy no longer holds back the
	// others (playback_fanout.go). Everything below runs serially in copy order.
	waitAll := queryValue(query, waitAllSourcesParam) == "1"
	query.Del(waitAllSourcesParam)
	// The explicitly selected copy is pinned by server and original ID: one
	// server may hold two copies of the same item.
	requiredIndex := -1
	if explicitSelected {
		for index, inst := range instances {
			if inst.ServerID == selectedServerID && inst.OriginalID == resolved.OriginalID {
				requiredIndex = index
				break
			}
		}
	}
	fan := a.fetchPlaybackCandidates(r, instances, restricted, query, body, requiredIndex, waitAll)
	if reqCtx != nil && reqCtx.PlaybackNegotiation != nil {
		reqCtx.PlaybackNegotiation.pending = append(reqCtx.PlaybackNegotiation.pending, fan.bindings...)
	}
	if r.Context().Err() != nil {
		// The client left: nothing is persisted and its unit is returned.
		releaseSlot()
		return
	}
	// Every source/session binding and media-source ID of this response joins one
	// transaction instead of one commit each. The batch only queues rows, so no
	// database lock is held across the upstream requests below. An early return
	// still persists what it registered; the success path commits before the
	// response and fails closed, like the unbatched writes did.
	batch := a.IDStore.beginWriteBatch()
	defer func() { _ = batch.commit() }()
	for index, inst := range instances {
		candidate := fan.results[index]
		if candidate == nil {
			continue
		}
		// Per-instance parental check (plan §8.4): an explicit selection of a
		// denied instance is a hard 403 (not masked by an allowed sibling), an
		// unconfirmable rating fails closed with 502, and otherwise denied
		// instances are simply dropped from the returned MediaSources.
		if restricted && !candidate.allowed {
			if index == requiredIndex {
				releaseSlot()
				if !candidate.confirmed {
					writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Cannot verify content rating"})
				} else {
					writeJSON(w, http.StatusForbidden, map[string]any{"message": "Content restricted by parental rating"})
				}
				return
			}
			if candidate.confirmed {
				anyDenied = true
			} else {
				anyUnconfirmed = true
			}
			continue
		}
		payload, err := candidate.payload, candidate.err
		if err == nil {
			data, _ := payload.(map[string]any)
			if err = a.bindPlaybackCandidate(r, inst.Client, inst.OriginalID, candidate.binding, data); err != nil {
				payload = nil
			}
		}
		if err != nil {
			// An unusable answer from one copy must not stop the others, unless
			// it is the copy the user selected; local refusals (capacity, identity) still end the request.
			status, _ := preparationErrorStatus(err)
			sibling := index != requiredIndex && len(instances) > 1 && status == http.StatusBadGateway
			if reqCtx != nil && reqCtx.PlaybackNegotiation != nil && !sibling {
				if a.refusePlaybackInfo(w, r, inst.ServerID, inst.OriginalID, err) {
					releaseSlot()
					return
				}
			}
			if a.Logger != nil {
				a.Logger.Warnf("PlaybackInfo: server=[%s] originalId=%s failed: %s", inst.Client.Name, inst.OriginalID, redactURLInError(err))
			}
			continue
		}
		data, ok := payload.(map[string]any)
		if !ok {
			continue
		}
		if base == nil {
			base = cloneCatalogRawMap(data)
			baseServerID = inst.ServerID
		}
		if session, _ := data["PlaySessionId"].(string); session != "" {
			a.IDStore.registerResourceParent("session", inst.ServerID, session, inst.OriginalID, batch)
		}
		for _, raw := range asItems(map[string]any{"Items": data["MediaSources"]}) {
			mediaSource := cloneCatalogRawMap(raw)
			version := mediaSourceVersionOf(raw)
			annotateMediaSource(mediaSource, inst.Client)
			if err := a.captureStrictPlaybackFields(r, mediaSource, inst.Client, inst.OriginalID); err != nil {
				if index != requiredIndex && len(instances) > 1 {
					continue
				}
				releaseSlot()
				a.refusePlaybackInfo(w, r, inst.ServerID, inst.OriginalID, err)
				return
			}
			originalMSID, _ := mediaSource["Id"].(string)
			a.IDStore.registerResourceParent("source", inst.ServerID, originalMSID, inst.OriginalID, batch)
			if session, _ := data["PlaySessionId"].(string); session != "" && originalMSID != "" {
				sourceSessions = append(sourceSessions, nativeSourceSession{inst.ServerID, originalMSID, session})
				a.IDStore.registerResourceParent("session-source", inst.ServerID, session, originalMSID, batch)
			}
			virtualMSID := originalMSID
			if originalMSID != "" {
				virtualMSID = batch.GetOrCreateVirtualID(originalMSID, inst.ServerID)
				mediaSource["Id"] = virtualMSID
			}
			playbackMode := a.playbackModeForRequest(r, inst.Client)
			// Keep the strict web fallback and relay negotiation unchanged. In
			// particular a raw HTTP Path must not break the strict fallback.
			if playbackMode != "proxy" && playbackStringField(mediaSource, directStreamField) == "" {
				if sourceURL := nativePlaybackSourceURL(mediaSource, inst.OriginalID, originalMSID); sourceURL != "" {
					mediaSource[directStreamField] = sourceURL
				}
			}
			if directURL, ok := mediaSource["DirectStreamUrl"].(string); ok && directURL != "" {
				plan := planPlaybackStreamForMode(r, mediaSource, directURL, inst.Client, inst.OriginalID, playbackMode, version)
				if plan.resourceURL == "" {
					a.logDroppedPlaybackField(r, inst.Client, inst.OriginalID, directStreamField, directURL, version)
				}
				if plan.handoff != relayResource {
					plan.session = playbackStringField(data, "PlaySessionId")
					plan.reservedServer = resolved.ServerID
				}
				if a.Logger != nil {
					outcome := "relay"
					switch {
					case plan.resourceURL == "":
						outcome = "rejected-url"
					case plan.handoff == upstreamHandoff:
						outcome = "upstream"
					case plan.handoff == externalHandoff:
						outcome = "external"
					}
					a.Logger.Infof("playback_plan trace=%s server=%s mode=%s target=%s", playbackTraceID(r), inst.ServerID, playbackMode, outcome)
				}
				directStreams = append(directStreams, plan)
			} else if a.Logger != nil && playbackMode != "proxy" {
				a.Logger.Infof("playback_plan trace=%s server=%s mode=%s target=missing-direct-url transcode=%t", playbackTraceID(r), inst.ServerID, playbackMode, playbackStringField(mediaSource, "TranscodingUrl") != "")
			}
			if playbackMode == "proxy" && (reqCtx == nil || reqCtx.PlaybackNegotiation == nil) {
				directStreams = append(directStreams, takeVersionResourceFields(mediaSource, inst.Client, inst.OriginalID, version)...)
			}
			if transcodingURL, ok := mediaSource["TranscodingUrl"].(string); ok && transcodingURL != "" {
				if playbackMode != "proxy" {
					plan := planPlaybackStreamForMode(r, mediaSource, transcodingURL, inst.Client, inst.OriginalID, playbackMode, version)
					plan.field = transcodingField
					directStreams = append(directStreams, plan)
				} else {
					delete(mediaSource, "TranscodingUrl")
					parsed, err := url.Parse(transcodingURL)
					if err == nil {
						if parsed.Scheme == "" {
							parsed, _ = url.Parse(inst.Client.StreamBaseURL + transcodingURL)
						}
						proxyPath := parsed.Path
						// Emby serves transcoding manifests from a lowercase
						// /videos/ root while direct-stream URLs use /Videos/;
						// the item id swap must catch both spellings so the
						// client-facing URL always carries the virtual id this
						// proxy can route.
						proxyPath = replacePathItemID(proxyPath, "videos", inst.OriginalID, r.PathValue("itemId"))
						proxyPath = replacePathItemID(proxyPath, "audio", inst.OriginalID, r.PathValue("itemId"))
						queryValues := parsed.Query()
						stripProxyCredentialQuery(queryValues)
						if originalMSID != "" {
							setQueryValue(queryValues, "MediaSourceId", virtualMSID)
						}
						if reqCtx != nil && reqCtx.ProxyToken != "" {
							setQueryValue(queryValues, "api_key", reqCtx.ProxyToken)
						}
						mediaSource["TranscodingUrl"] = proxyPath + "?" + queryValues.Encode()
					}
				}
			}
			// An HTTP-protocol upstream may put an absolute stream address in
			// Path; OpenList's /@emby API does, with its own shared api_key
			// embedded. Replacing item IDs in that text (the previous behaviour)
			// still returned the upstream host and credential to the client, so
			// plan the address like DirectStreamUrl instead: a validated address
			// becomes this proxy's own opaque resource URL for the same media,
			// and an address that cannot be proven to belong to this item's
			// stream on this upstream is dropped. Strict negotiation removes the
			// HTTP Path at commit and a restricted viewer loses it in
			// privacyPlaybackMediaSources, so only the ordinary pass-through path
			// needs a plan here.
			if protocol, _ := mediaSource["Protocol"].(string); strings.EqualFold(protocol, "Http") && !isUserRestricted(r) && (reqCtx == nil || reqCtx.PlaybackNegotiation == nil) {
				if msPath, ok := mediaSource["Path"].(string); ok && msPath != "" {
					// Purpose: the same client media address as DirectStreamUrl, in
					// the HTTP-protocol Path field. Proof: the identical controlled
					// planner. Failure: an unproven Path is only removed (it is not a
					// media fallback, so it never sets EioDirectStreamUnavailable).
					plan := planPlaybackStreamForMode(r, mediaSource, msPath, inst.Client, inst.OriginalID, playbackMode, version)
					plan.field = playbackPathField
					directStreams = append(directStreams, plan)
				}
			}
			if playbackMode != "proxy" {
				for _, stream := range asItems(map[string]any{"Items": mediaSource["MediaStreams"]}) {
					if deliveryURL := playbackStringField(stream, subtitleDeliveryField); deliveryURL != "" {
						plan := planPlaybackStreamForMode(r, mediaSource, deliveryURL, inst.Client, inst.OriginalID, playbackMode, version)
						plan.target = stream
						plan.field = subtitleDeliveryField
						directStreams = append(directStreams, plan)
					}
				}
			}
			token := ""
			if reqCtx != nil {
				token = reqCtx.ProxyToken
			}
			if playbackMode == "proxy" {
				rewriteMediaSourceSubtitles(mediaSource, inst.OriginalID, r.PathValue("itemId"), originalMSID, virtualMSID, token)
			}
			allMediaSources = append(allMediaSources, mediaSource)
		}
	}
	// Record which server served this virtual item so Sessions/Playing routes back correctly
	if len(allMediaSources) > 0 {
		if virtualItemID := r.PathValue("itemId"); virtualItemID != "" {
			a.IDStore.SetActiveStream(virtualItemID, baseServerID)
		}
	}
	if base == nil {
		if a.Logger != nil {
			a.Logger.Errorf("PlaybackInfo: all upstream requests failed for itemId=%s", r.PathValue("itemId"))
		}
		// Nothing will play, so release the unit this request reserved. Clients retry
		// PlaybackInfo on failure, and holding the unit kept the user counted against
		// the server's capacity for the full heartbeat timeout while they could not
		// actually start a stream. Releasing by reservation token means a concurrent
		// later reservation is left untouched.
		if a.PlaybackLimiter != nil {
			a.PlaybackLimiter.ReleaseReservation(reservation)
		}
		if anyDenied && !anyUnconfirmed {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Content restricted by parental rating"})
		} else {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to fetch playback info from upstream"})
		}
		return
	}
	if a.Logger != nil {
		a.Logger.Debugf("PlaybackInfo: returning %d MediaSources for itemId=%s", len(allMediaSources), r.PathValue("itemId"))
	}
	if len(directStreams) > 0 {
		proxyToken := ""
		if reqCtx != nil {
			proxyToken = reqCtx.ProxyToken
		}
		playSessionID := queryValue(query, "PlaySessionId")
		if playSessionID == "" {
			if raw, ok := body["PlaySessionId"].(string); ok {
				playSessionID = raw
			}
		}
		if !a.applyPlaybackDirectStreams(w, r.PathValue("itemId"), proxyToken, playSessionID, streamResourceUserID(reqCtx), directStreams) {
			// Fail closed: capacity pressure is retryable, exposing or
			// synthesising a different stream target is not.
			releaseSlot()
			return
		}
	}
	cfg := a.ConfigStore.Snapshot()
	// Rewrite top-level fields (excluding MediaSources which were already virtualised per-server above)
	delete(base, "MediaSources")
	rewriteResponseIDsInto(base, baseServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r), batch)
	if session, _ := base["PlaySessionId"].(string); session != "" {
		for _, source := range sourceSessions {
			a.IDStore.registerResourceParent("source-session", source.serverID, session+"|"+source.sourceID, source.sessionID, batch)
		}
	}
	if err := batch.commit(); err != nil {
		releaseSlot()
		if a.Logger != nil {
			a.Logger.Warnf("PlaybackInfo: itemId=%s identity bindings not persisted: %v", r.PathValue("itemId"), err)
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"message": "Playback identity could not be saved", "retryable": true})
		return
	}
	// Bind the unit to the PlaySessionId this response hands to the client, so
	// only that playback attempt can claim it. Late Started/segment events of the
	// attempt this reservation replaced still carry the previous PlaySessionId.
	if a.PlaybackLimiter != nil {
		if playSessionID, _ := base["PlaySessionId"].(string); playSessionID != "" {
			a.PlaybackLimiter.BindReservationPlaySession(reservation, playSessionID)
		}
	}
	if reqCtx != nil && reqCtx.PlaybackNegotiation != nil {
		if err := a.registerStrictPlaybackFields(r, allMediaSources); err != nil {
			releaseSlot()
			a.refusePlaybackInfo(w, r, resolved.ServerID, resolved.OriginalID, err)
			return
		}
	}
	allMediaSources = privacyPlaybackMediaSources(r, allMediaSources, r.PathValue("itemId"))
	if err := a.commitPlaybackNegotiation(r, allMediaSources); err != nil {
		releaseSlot()
		if !a.refusePlaybackInfo(w, r, resolved.ServerID, resolved.OriginalID, err) {
			writeJSON(w, http.StatusBadGateway, map[string]any{"kind": "playback-negotiation-failed"})
		}
		return
	}
	if fan.truncated {
		// Slow copies were dropped at the grace deadline; EioWaitAllSources=1
		// waits for every copy.
		base["EioIncompleteSources"] = true
		w.Header().Set("X-EIO-Results-Incomplete", "true")
	}
	base["MediaSources"] = make([]any, 0, len(allMediaSources))
	for _, mediaSource := range allMediaSources {
		base["MediaSources"] = append(base["MediaSources"].([]any), mediaSource)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, base)
}

// nativePlaybackSourceURL uses an HTTP source's Path when present, or supplies
// the standard Emby direct-play endpoint when an upstream only advertises
// direct-play support and leaves DirectStreamUrl empty. IDs remain upstream-
// native because this URL addresses that server.
func nativePlaybackSourceURL(source map[string]any, originalItemID, originalSourceID string) string {
	if strings.EqualFold(playbackStringField(source, "Protocol"), "Http") {
		if raw := playbackStringField(source, "Path"); raw != "" {
			return raw
		}
	}
	if playbackBoolField(source, "IsLiveStream") || playbackStringField(source, "LiveStreamId") != "" {
		return ""
	}
	switch strings.ToLower(playbackStringField(source, "Protocol")) {
	case "hls", "dash":
		return ""
	}
	if !playbackBoolField(source, "SupportsDirectPlay") || originalItemID == "" || originalSourceID == "" {
		return ""
	}
	root := playbackSourceRouteRoot(source)
	query := url.Values{"Static": {"true"}, "MediaSourceId": {originalSourceID}}
	return "/" + root + "/" + url.PathEscape(originalItemID) + "/stream." + directStreamContainer("", source) + "?" + query.Encode()
}

func playbackSourceRouteRoot(source map[string]any) string {
	hasAudio, hasVideo := false, false
	for _, stream := range asItems(map[string]any{"Items": source["MediaStreams"]}) {
		switch strings.ToLower(playbackStringField(stream, "Type")) {
		case "audio":
			hasAudio = true
		case "video":
			hasVideo = true
		}
	}
	if strings.EqualFold(playbackStringField(source, "MediaType"), "Audio") || (hasAudio && !hasVideo) {
		return "Audio"
	}
	return "Videos"
}

// replacePathItemID swaps the item id segment of a /Videos/{id}/ or /Audio/{id}/
// path, matching the stream root case-insensitively (Emby mixes /Videos/ and
// /videos/ between its direct-stream and transcoding URLs). The rewritten path
// always carries the canonical capitalised root, because this proxy's own
// stream routes are registered as /Videos/ and /Audio/ — a lowercase root would
// fall through to the fallback proxy and fail to resolve.
func replacePathItemID(path, root, fromID, toID string) string {
	if fromID == "" || toID == "" {
		return path
	}
	root = strings.ToLower(root)
	canonical := strings.ToUpper(root[:1]) + root[1:]
	lower := strings.ToLower(path)
	idx := strings.Index(lower, "/"+root+"/")
	if idx < 0 {
		return path
	}
	idStart := idx + len(root) + 2
	idEnd := strings.IndexByte(path[idStart:], '/')
	if idEnd < 0 {
		return path
	}
	if path[idStart:idStart+idEnd] != fromID {
		return path
	}
	return path[:idx+1] + canonical + "/" + toID + path[idStart+idEnd:]
}

// maxPlaybackInfoBody bounds a PlaybackInfo request body; device profiles are
// a few tens of kilobytes.
const maxPlaybackInfoBody = 4 << 20

// readPlaybackInfoBody reads a POST PlaybackInfo body and accepts only a JSON
// object. "null", an array or a scalar would decode into a nil or foreign
// value that the handler later writes into after a slot has been reserved, so
// both PlaybackInfo entries reject them here, before any reservation. The raw
// bytes are returned so a wrapper can replay the body unchanged.
func readPlaybackInfoBody(r *http.Request) (map[string]any, []byte, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPlaybackInfoBody+1))
	if err != nil || len(raw) > maxPlaybackInfoBody {
		return nil, nil, false
	}
	// An empty body is the legacy "negotiate without a DeviceProfile" request
	// some trimmed clients send. It is not invalid input; reject only a non-empty
	// body that is not a JSON object (or a JSON null).
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, raw, true
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, nil, false
	}
	return body, raw, true
}

// resolveMediaSourceInPath resolves a virtual MediaSourceId embedded as the first path
// segment when followed by /Subtitles/ or /Attachments/ (e.g. "{msId}/Subtitles/0/Stream.srt").
func resolveMediaSourceInPath(rest string, idStore *IDStore) string {
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return rest
	}
	firstSeg := rest[:slash]
	after := rest[slash:] // includes leading '/'
	if !strings.HasPrefix(after, "/Subtitles/") && !strings.HasPrefix(after, "/Attachments/") {
		return rest
	}
	if resolved := idStore.ResolveVirtualID(firstSeg); resolved != nil {
		return resolved.OriginalID + after
	}
	// Emby clients (notably Android TV) build the subtitle/attachment path as
	// "mediasource_<itemId>" rather than echoing the MediaSourceId we issued.
	// Strip that prefix and resolve the embedded virtual item ID, then re-add
	// it because some upstreams also address their sources as "mediasource_<id>".
	if strings.HasPrefix(firstSeg, "mediasource_") {
		if resolved := idStore.ResolveVirtualID(strings.TrimPrefix(firstSeg, "mediasource_")); resolved != nil {
			return "mediasource_" + resolved.OriginalID + after
		}
	}
	return rest
}

// resolveMediaSourceInPathForServer rewrites the leading MediaSourceId segment of a
// subtitle/attachment path so it addresses the item on the server that will actually
// serve it. It is the server-aware counterpart of resolveMediaSourceInPath: the caller
// resolves the real target server first, then passes that server's id and the item's
// original id there, so a cross-source MediaSourceId ends up on the right server instead
// of the primary's id. Unknown ids are left untouched.
func resolveMediaSourceInPathForServer(rest string, idStore *IDStore, serverID, itemOriginalID string) string {
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return rest
	}
	firstSeg := rest[:slash]
	after := rest[slash:]
	if !strings.HasPrefix(after, "/Subtitles/") && !strings.HasPrefix(after, "/Attachments/") {
		return rest
	}
	// Exact virtual MediaSourceId match wins over the mediasource_ prefix form.
	if resolved := idStore.ResolveVirtualID(firstSeg); resolved != nil {
		if resolved.ServerID == serverID {
			return resolved.OriginalID + after
		}
		return rest
	}
	if strings.HasPrefix(firstSeg, "mediasource_") {
		if idStore.ResolveVirtualID(strings.TrimPrefix(firstSeg, "mediasource_")) != nil && itemOriginalID != "" {
			return "mediasource_" + itemOriginalID + after
		}
	}
	return rest
}
