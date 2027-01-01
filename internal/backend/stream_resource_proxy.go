package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

var (
	errRelativeResourceWithoutBase = errors.New("relative resource without a base URL")
	errUnsupportedResourceScheme   = errors.New("unsupported resource scheme")
	errUnsupportedResourceURL      = errors.New("unsupported resource URL")
	errResourceStoreFull           = errors.New("stream resource store is full")
	errMissingResourceIdentity     = errors.New("missing stream resource identity")
)

func streamResourceUserID(reqCtx *RequestContext) string {
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return ""
	}
	if reqCtx.ProxyUser.UserID != "" {
		return reqCtx.ProxyUser.UserID
	}
	if reqCtx.ProxyUser.Role == "admin" {
		return "admin"
	}
	return ""
}

// resourceRewriteContext identifies the item a manifest belongs to so every
// rewritten resource can be re-authorized per request (plan §8.6.1).
type resourceRewriteContext struct {
	UserID            string
	VirtualItemID     string
	ServerID          string
	OriginalID        string
	VersionID         string
	DeclaredVersionID string
	Selection         streamVersionSelection
	TimelineSession   string
	AttemptID         string
	Capability        string
	// ManifestKey identifies the authorized fetch before any redirect. Resource
	// resolution still uses the final URL; rotating CDN signatures do not move
	// a stable origin request or resource handle to a different playlist window.
	ManifestKey string
	// Provenance is the registered manifest's authority. Resource URIs inherit
	// its private credential values, so a refreshed token cannot survive in a
	// newly bound external resource.
	Provenance *resourceQueryProvenance
}

// RewriteM3U8ForItemWithResources rewrites fetchable manifest URIs to local
// handles for an authenticated request. Unsupported URI-bearing tags and
// non-http(s) resources fail closed instead of reaching the player directly.
func (a *App) RewriteM3U8ForItemWithResources(content, upstreamBase, proxyToken string, ctx resourceRewriteContext) (string, error) {
	if strings.TrimSpace(ctx.UserID) == "" {
		return "", errMissingResourceIdentity
	}
	baseURL, baseErr := url.Parse(upstreamBase)
	authToken := ""
	if a.Upstream != nil {
		if client := a.Upstream.ClientByID(ctx.ServerID); client != nil {
			authToken = client.authSnapshot().AccessToken
		}
	}
	privateTokens := resourceQueryPrivateTokens(nil, authToken)
	privateTokens = append(privateTokens, proxyToken, ctx.Capability)
	if ctx.Provenance != nil {
		privateTokens = append(privateTokens, ctx.Provenance.private...)
	}
	lines := strings.Split(content, "\n")
	type replacement struct{ line, start, end int }
	var replacements []replacement
	var entries []streamResourceEntry
	rolling := false
	ended := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#EXT-X-ENDLIST") {
			ended = true
		}
		if strings.HasPrefix(trimmed, "#EXT-X-MEDIA-SEQUENCE:") || strings.HasPrefix(trimmed, "#EXT-X-PART:") || strings.HasPrefix(trimmed, "#EXT-X-PRELOAD-HINT:") || strings.HasPrefix(trimmed, "#EXT-X-RENDITION-REPORT:") {
			rolling = true
		}
		var attrs []hlsURIAttribute
		if strings.HasPrefix(trimmed, "#") {
			var err error
			attrs, err = extractHLSURIAttributes(line)
			if err != nil {
				return "", err
			}
			if len(attrs) == 0 {
				continue
			}
		}
		resolveAndRecord := func(raw string, start, end int) error {
			resolved, err := url.Parse(strings.TrimSpace(raw))
			if err != nil {
				return err
			}
			if !resolved.IsAbs() {
				if baseErr != nil || baseURL == nil || !baseURL.IsAbs() {
					return errRelativeResourceWithoutBase
				}
				resolved = baseURL.ResolveReference(resolved)
			}
			if !strings.EqualFold(resolved.Scheme, "http") && !strings.EqualFold(resolved.Scheme, "https") {
				return errUnsupportedResourceScheme
			}
			if resolved.Host == "" || resolved.User != nil {
				return errUnsupportedResourceURL
			}
			resourceURL := resolved.String()
			entries = append(entries, streamResourceEntry{
				UserID: ctx.UserID, VirtualItemID: ctx.VirtualItemID, ServerID: ctx.ServerID,
				OriginalID: ctx.OriginalID, VersionID: ctx.VersionID, DeclaredVersionID: ctx.DeclaredVersionID, Selection: ctx.Selection, ResourceURL: resourceURL, TimelineSession: ctx.TimelineSession,
				AttemptID:  ctx.AttemptID,
				Provenance: newResourceQueryProvenance(resourceQueryProvenanceManifest, resourceURL, privateTokens...),
			})
			replacements = append(replacements, replacement{i, start, end})
			return nil
		}
		if len(attrs) > 0 {
			for _, attr := range attrs {
				if err := resolveAndRecord(attr.value, attr.valueStart, attr.valueEnd); err != nil {
					return "", err
				}
			}
			continue
		}
		leading := len(line) - len(strings.TrimLeft(line, " \t\r"))
		start := leading
		end := len(strings.TrimRight(line, " \t\r"))
		if err := resolveAndRecord(trimmed, start, end); err != nil {
			return "", err
		}
	}
	manifestKey := ""
	if rolling && !ended {
		manifestKey = ctx.ManifestKey
		if manifestKey == "" && baseErr == nil && baseURL != nil {
			identity := *baseURL
			identity.Fragment = ""
			manifestKey = "url:" + identity.String()
		}
	}
	ids, ok := a.StreamResources.registerManifest(entries, manifestKey)
	if !ok {
		return "", errResourceStoreFull
	}
	for i := len(replacements) - 1; i >= 0; i-- {
		edit := replacements[i]
		local := "/Videos/" + ctx.VirtualItemID + "/eio-resource/" + ids[i]
		if ctx.AttemptID != "" {
			local = "/eio/playback/v1/" + ctx.AttemptID + local
			proxyToken = ctx.Capability
		}
		if proxyToken != "" {
			local += "?api_key=" + url.QueryEscape(proxyToken)
		}
		line := lines[edit.line]
		lines[edit.line] = line[:edit.start] + local + line[edit.end:]
	}
	return strings.Join(lines, "\n"), nil
}

// A full map is retryable capacity pressure, not an upstream protocol failure.
func writeStreamResourceRewriteError(w http.ResponseWriter, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if errors.Is(err, errResourceStoreFull) {
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"message": "HLS resource capacity exhausted; retry later"})
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to rewrite HLS manifest"})
}

// serveStreamResource re-checks the bound user, live server grant and actual
// instance rating for every authenticated resource request.
func (a *App) serveStreamResource(w http.ResponseWriter, r *http.Request, virtualItemID, opaqueID string, route streamRoute) {
	opaqueID = streamResourceHandleID(opaqueID)
	reqCtx := requestContextFrom(r.Context())
	entry, ok := a.StreamResources.peek(opaqueID)
	if !ok {
		w.WriteHeader(http.StatusGone)
		return
	}
	if entry.AttemptID != playbackAttemptFromContext(reqCtx) {
		writeJSON(w, http.StatusConflict, map[string]any{"kind": "playback-resource-attempt-mismatch"})
		return
	}
	if streamResourceUserID(reqCtx) == "" || streamResourceUserID(reqCtx) != entry.UserID || entry.VirtualItemID != virtualItemID {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !a.isServerAllowed(reqCtx, entry.ServerID) || !a.canUseAggregatedServer(reqCtx, entry.ServerID) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	client := a.Upstream.ClientByID(entry.ServerID)
	if client == nil || !client.IsOnline() {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	allowed, confirmed := a.checkInstanceParentalAccess(r, client, entry.OriginalID)
	versionID := entry.VersionID
	if allowed && a.parentalSessionFor(r).restricted() {
		if entry.Selection != (streamVersionSelection{}) && !a.allowStreamVersion(w, r, client, entry.OriginalID, entry.Selection, "") {
			return
		}
		if entry.DeclaredVersionID != "" {
			allowed, confirmed = a.checkInstanceParentalAccess(r, client, entry.DeclaredVersionID)
		}
		if allowed && versionID != "" {
			allowed, confirmed = a.checkInstanceParentalAccess(r, client, versionID)
		}
		if target := versionResourceItem(client, entry.OriginalID, entry.ResourceURL); allowed && target != "" && target != versionID {
			allowed, confirmed = a.checkInstanceParentalAccess(r, client, target)
			if versionID == "" {
				versionID = target
			}
		}
	}
	if !allowed {
		if !confirmed {
			w.WriteHeader(http.StatusBadGateway)
		} else {
			w.WriteHeader(http.StatusForbidden)
		}
		return
	}
	var mediaLease *mediaStreamReadLease
	if r.Method == http.MethodGet && isMediaResourceURL(entry.ResourceURL) {
		var admitted bool
		mediaLease, admitted = a.beginMediaStream(w, r, entry.ServerID, virtualItemID)
		if !admitted {
			return
		}
		defer mediaLease.Release()
	}
	if !a.StreamResources.touch(opaqueID) {
		w.WriteHeader(http.StatusGone)
		return
	}
	if r.Method == http.MethodGet && a.StreamResources.observePlayback(opaqueID) {
		sourceID := entry.SourceID
		if source := a.IDStore.ResolveVirtualID(sourceID); source != nil && source.ServerID == entry.ServerID {
			sourceID = source.OriginalID
		}
		a.logPlaybackSelection(r, "media", virtualItemID, entry.ServerID, entry.OriginalID, sourceID, nil)
	}
	if reqCtx != nil {
		reqCtx.ResourceQueryProvenance = entry.Provenance.withKnownPrivate(reqCtx.ProxyToken, reqCtx.PlaybackCredential)
	}
	// Direct mode answers a qualifying media resource with a 302 to the real
	// upstream URL. Every authorization check and the resource observation above
	// have already passed.
	if a.directPlaybackEligible(r, client, route, isDirectResourceURL(entry.ResourceURL)) {
		if target, ok, err := directResourceTarget(client, entry.ResourceURL, reqCtx); ok {
			if err != nil {
				if !writePreparationError(w, err) {
					writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to prepare upstream stream URL"})
				}
				return
			}
			if directRedirectTargetSafe(r, client, target) {
				a.writeDirectRedirect(w, r, "direct_playback", client, virtualItemID, target)
				mediaLease.Activity()
				return
			}
		}
	}
	// With directRedirect on, a hop to a proven external URL goes to the player.
	// Everyone else keeps the unconditional server-side follow of this route.
	var handOff *clientResourceDecision
	var stop func(*http.Response, *resourceQueryProvenance) bool
	if isMediaResourceURL(entry.ResourceURL) && a.streamDirectRedirectEffective(r, client) {
		stop = func(hop *http.Response, provenance *resourceQueryProvenance) bool {
			hopCtx := &RequestContext{}
			if reqCtx != nil {
				*hopCtx = *reqCtx
			}
			hopCtx.ResourceQueryProvenance = provenance
			decision := a.decideStreamRedirect(r, client, hopCtx, hop)
			a.logClientResourceDecision(r, "stream-resource-redirect", decision)
			if decision.Outcome == clientResourceExactURL {
				handOff = &decision
			}
			return handOff != nil
		}
	}
	// The controlled resource fetch gets the same cancelable child context as the
	// native stream exit: the parent request cancels the upstream body, and the
	// copy layer's per-read idle guard can abort one blocked read through the
	// shared cancel func.
	resourceCtx, cancelResource := context.WithCancel(r.Context())
	defer cancelResource()
	resp, err := a.fetchResourceRedirectsUntil(r.WithContext(resourceCtx), client, entry.ResourceURL, stop)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if writePreparationError(w, err) {
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if resp.Request != nil {
		if responseCtx := requestContextFrom(resp.Request.Context()); responseCtx != nil {
			reqCtx = responseCtx
		}
	}
	defer resp.Body.Close()
	if handOff != nil {
		writeClientResourceRedirect(w, resp, handOff.URL, resp.StatusCode)
		mediaLease.Activity()
		return
	}
	if isRedirectStatus(resp.StatusCode) {
		// fetchResourceFollowingRedirects already used the approved server-side
		// follow for every hop; a still-unresolved redirect is a protocol failure.
		// The upstream Location — and any HTML body that restates it with the
		// shared credential — never reaches the client from a controlled route.
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to follow upstream redirect"})
		return
	}
	contentType := resp.Header.Get("Content-Type")
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && isPlaylistResponse(contentType, entry.ResourceURL) {
		if r.Method == http.MethodHead {
			// HEAD must answer with the manifest headers only; the body is never
			// buffered or rewritten downstream. The GET for this URL is rewritten,
			// so the upstream length/validators/cache policy do not describe the
			// bytes GET returns.
			copyStreamResponseHeaders(w, resp)
			for _, name := range []string{"Content-Length", "ETag", "Last-Modified", "Cache-Control"} {
				w.Header().Del(name)
			}
			w.WriteHeader(resp.StatusCode)
			return
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxHLSManifestSize+1))
		if rerr != nil || len(body) > maxHLSManifestSize {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		base := entry.ResourceURL
		if resp.Request != nil && resp.Request.URL != nil {
			base = resp.Request.URL.String()
		}
		rewritten, rerr := a.RewriteM3U8ForItemWithResources(string(body), base, reqCtx.ProxyToken, resourceRewriteContext{
			UserID:            entry.UserID,
			VirtualItemID:     entry.VirtualItemID,
			ServerID:          entry.ServerID,
			OriginalID:        entry.OriginalID,
			VersionID:         versionID,
			DeclaredVersionID: entry.DeclaredVersionID, Selection: entry.Selection,
			TimelineSession: entry.TimelineSession,
			AttemptID:       entry.AttemptID,
			Capability:      playbackCapabilityFromContext(reqCtx),
			ManifestKey:     "resource:" + opaqueID,
			Provenance:      entry.Provenance,
		})
		if rerr != nil {
			writeStreamResourceRewriteError(w, rerr)
			return
		}
		storeHLSSegmentPositions(entry.TimelineSession, "", rewritten)
		w.Header().Set("Content-Type", "application/x-mpegURL")
		w.Header().Del("Content-Length")
		w.WriteHeader(resp.StatusCode)
		if written, _ := io.WriteString(w, rewritten); written > 0 {
			mediaLease.Activity()
		}
		return
	}
	if r.Method == http.MethodHead {
		copyStreamResponseHeaders(w, resp)
		w.WriteHeader(resp.StatusCode)
		return
	}
	resourceURL, _ := url.Parse(entry.ResourceURL)
	originalPath := ""
	if resourceURL != nil {
		originalPath = resourceURL.Path
	}
	body, rewritten, readErr := rewriteHLSSegmentBody(r, resp, entry.TimelineSession, "eio-resource/"+opaqueID, originalPath)
	if readErr != nil {
		if r.Context().Err() != nil {
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	copyStreamResponseHeaders(w, resp)
	if rewritten {
		w.WriteHeader(resp.StatusCode)
		if written, _ := w.Write(body); resp.StatusCode >= 200 && resp.StatusCode < 300 && written > 0 {
			mediaLease.Activity()
		}
		return
	}
	w.WriteHeader(resp.StatusCode)
	var activity func()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		activity = mediaLease.Activity
	}
	a.copyMediaStreamBodyWithCancelAndActivity(w, r, resp, "stream-resource", nil, nil, cancelResource, activity)
}

// streamResourceHandleID strips the cosmetic extension suffix from a resource
// route. The suffix exists only so clients can sniff the container; the opaque
// handle itself is hex, so a trailing safe extension is never part of it.
func streamResourceHandleID(raw string) string {
	if dot := strings.LastIndexByte(raw, '.'); dot > 0 {
		if sanitizeStreamExtension(raw[dot+1:]) != "" {
			return raw[:dot]
		}
	}
	return raw
}

// fetchResourceRedirectTarget is the method-preserving variant of
// fetchRedirectTarget: resource requests keep HEAD and Range semantics instead of
// always issuing a GET. Credential rules are shared with every other hop — the
// upstream's own identity and current token on a canonical self-origin target,
// public headers everywhere else. URL credentials are independently governed by
// provenance, including exact media redirect delegation; external credentials
// are never automatically installed or refreshed.
func (c *UpstreamClient) fetchResourceRedirectTarget(ctx context.Context, method, rawURL string, headers http.Header) (*http.Response, error) {
	return c.fetchResourceRedirectTargetWithProvenance(ctx, method, rawURL, headers, nil)
}

func (c *UpstreamClient) fetchResourceRedirectTargetWithProvenance(ctx context.Context, method, rawURL string, headers http.Header, provenance *resourceQueryProvenance) (*http.Response, error) {
	return c.sendOutboundHop(ctx, requestContextFrom(ctx), rawURL, outboundHop{
		Method:     method,
		Headers:    headers,
		Provenance: provenance,
	})
}

// fetchResourceFollowingRedirects follows bounded redirects and only attaches
// upstream credential headers on trusted hops. Explicit media URL delegation
// remains single-hop. Range headers are preserved.
func (a *App) fetchResourceFollowingRedirects(r *http.Request, client *UpstreamClient, rawURL string) (*http.Response, error) {
	return a.fetchResourceRedirectsUntil(r, client, rawURL, nil)
}

// fetchResourceRedirectsUntil is fetchResourceFollowingRedirects with an
// optional check before each hop. When stop reports true, the redirect answer
// itself is returned unfollowed.
func (a *App) fetchResourceRedirectsUntil(r *http.Request, client *UpstreamClient, rawURL string, stop func(*http.Response, *resourceQueryProvenance) bool) (*http.Response, error) {
	headers := client.identityHeaders(requestContextFrom(r.Context()), a.Identity)
	mergePublicOutboundHeaders(headers, streamRequestHeaders(r))
	method := http.MethodGet
	if r.Method == http.MethodHead {
		// A HEAD must reach the upstream as HEAD; sending a GET on behalf of a
		// HEAD client and closing its body unread wastes the full response.
		method = http.MethodHead
	}
	reqCtx := requestContextFrom(r.Context())
	provenance := requestContextResourceQueryProvenance(reqCtx)
	resp, err := client.fetchResourceRedirectTargetWithProvenance(r.Context(), method, rawURL, headers, provenance)
	if err != nil {
		return nil, err
	}
	for hop := 0; isRedirectStatus(resp.StatusCode) && hop < maxStreamRedirectHops; hop++ {
		location := resp.Header.Get("Location")
		if location == "" {
			break
		}
		if stop != nil && stop(resp, provenance) {
			break
		}
		var base *url.URL
		if resp.Request != nil {
			base = resp.Request.URL
		}
		abs, rerr := resolveRedirectTarget(base, location)
		if rerr != nil || abs == nil {
			break
		}
		provenance = client.mediaRedirectProvenance(provenance, resp.Request, abs, reqCtx, true)
		followed, ferr := client.fetchResourceRedirectTargetWithProvenance(r.Context(), method, abs.String(), headers, provenance)
		if ferr != nil {
			resp.Body.Close()
			return nil, ferr
		}
		resp.Body.Close()
		resp = followed
	}
	if resp != nil && resp.Request != nil && reqCtx != nil {
		copyCtx := *reqCtx
		copyCtx.ResourceQueryProvenance = provenance.deriveRedirect(resp.Request.URL.String(), resourceQueryPrivateTokens(reqCtx, resp.Request.Header.Get("X-Emby-Token"))...)
		resp.Request = resp.Request.WithContext(context.WithValue(resp.Request.Context(), requestContextKey{}, &copyCtx))
	}
	return resp, nil
}
