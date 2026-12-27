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
	selectedSource, _ := body["MediaSourceId"].(string)
	if selectedSource == "" {
		selectedSource = queryValue(query, "MediaSourceId")
	}
	explicitSelected := selectedSource != ""
	var droppedSource error
	pinnedDropped, pinnedAvailable := false, false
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
				if index != requiredIndex || version.sourceID != selectedSource {
					droppedSource = err
					if index == requiredIndex {
						pinnedDropped = true
					}
					continue
				}
				releaseSlot()
				a.refusePlaybackInfo(w, r, inst.ServerID, inst.OriginalID, err)
				return
			}
			if index == requiredIndex {
				pinnedAvailable = true
			}
			delete(mediaSource, "ItemId")
			originalMSID, _ := mediaSource["Id"].(string)
			a.IDStore.registerVersion(inst.ServerID, inst.OriginalID, version, batch)
			if session, _ := data["PlaySessionId"].(string); session != "" && originalMSID != "" {
				sourceSessions = append(sourceSessions, nativeSourceSession{inst.ServerID, originalMSID, session})
				a.IDStore.registerResourceParent("session-source", inst.ServerID, session, originalMSID, batch)
			}
			virtualMSID := originalMSID
			if originalMSID != "" {
				virtualMSID = a.IDStore.virtualSourceID(originalMSID, inst.OriginalID, inst.ServerID, batch)
				mediaSource["Id"] = virtualMSID
			}
			if directURL, ok := mediaSource["DirectStreamUrl"].(string); ok && directURL != "" {
				// Keep the upstream URL's own path and required query parameters by
				// binding it to an opaque resource handle; only URLs this proxy can
				// map onto the item's own stream route are accepted (playback_url.go).
				// Purpose: client media address; proof: same-version/same-server route
				// plus the PlaybackInfo provenance; failure: the field is dropped and
				// EioDirectStreamUnavailable marks the source, so the client cannot
				// fall back to a fabricated extension route.
				plan := planPlaybackDirectStream(mediaSource, directURL, inst.Client, inst.OriginalID, version)
				if plan.resourceURL == "" {
					a.logDroppedPlaybackField(r, inst.Client, inst.OriginalID, directStreamField, directURL, version)
				}
				directStreams = append(directStreams, plan)
			}
			if reqCtx == nil || reqCtx.PlaybackNegotiation == nil {
				directStreams = append(directStreams, takeVersionResourceFields(mediaSource, inst.Client, inst.OriginalID, version)...)
			}
			if transcodingURL, ok := mediaSource["TranscodingUrl"].(string); ok && transcodingURL != "" {
				delete(mediaSource, "TranscodingUrl")
				parsed, err := url.Parse(transcodingURL)
				if err == nil {
					proxyPath := localTranscodePath(parsed, inst.Client, inst.OriginalID, r.PathValue("itemId"))
					if proxyPath != "" {
						queryValues := parsed.Query()
						stripProxyCredentialQuery(queryValues)
						if originalMSID != "" {
							setQueryValue(queryValues, "MediaSourceId", virtualMSID)
						}
						if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyToken != "" {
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
			if protocol, _ := mediaSource["Protocol"].(string); protocol == "Http" && !isUserRestricted(r) && (reqCtx == nil || reqCtx.PlaybackNegotiation == nil) {
				if msPath, ok := mediaSource["Path"].(string); ok && msPath != "" {
					// Purpose: the same client media address as DirectStreamUrl, in
					// the HTTP-protocol Path field. Proof: the identical controlled
					// planner. Failure: an unproven Path is only removed (it is not a
					// media fallback, so it never sets EioDirectStreamUnavailable).
					plan := planPlaybackDirectStream(mediaSource, msPath, inst.Client, inst.OriginalID, version)
					plan.field = playbackPathField
					directStreams = append(directStreams, plan)
				}
			}
			token := ""
			if reqCtx != nil {
				token = reqCtx.ProxyToken
			}
			rewriteMediaSourceSubtitles(mediaSource, inst.OriginalID, r.PathValue("itemId"), originalMSID, virtualMSID, token)
			allMediaSources = append(allMediaSources, mediaSource)
		}
	}
	if reqCtx != nil && reqCtx.PlaybackNegotiation != nil {
		if len(allMediaSources) == 0 && droppedSource != nil {
			releaseSlot()
			a.refusePlaybackInfo(w, r, resolved.ServerID, resolved.OriginalID, droppedSource)
			return
		}
		// A pinned copy may regenerate its source IDs between requests.
		if requiredIndex >= 0 && pinnedDropped && !pinnedAvailable {
			releaseSlot()
			a.refusePlaybackInfo(w, r, resolved.ServerID, resolved.OriginalID, hopQueryError("playback-unbound-source"))
			return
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
	writeJSON(w, http.StatusOK, base)
}

// Ordinary clients follow our own stream route, without the upstream deployment prefix.
func localTranscodePath(target *url.URL, client *UpstreamClient, original, virtual string) string {
	if !strings.HasPrefix(target.Path, "/") {
		target.Path = "/" + target.Path
		if target.RawPath != "" {
			target.RawPath = "/" + target.RawPath
		}
	}
	_, root, ok := validatedDirectStreamTarget(target, original, client, mediaSourceVersion{})
	if !ok {
		return ""
	}
	parts := stripBuiltInAPIPrefix(stripDirectStreamBasePath(strings.Split(target.EscapedPath(), "/"), client))
	return "/" + root + "/" + url.PathEscape(virtual) + "/" + strings.Join(parts[3:], "/")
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
