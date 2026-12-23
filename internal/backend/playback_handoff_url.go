package backend

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// validHandoffTarget accepts an absolute HTTP(S) URL issued by the
// selected upstream, while refusing userinfo, a redirect back to EIO, rejected
// outbound destinations. Address policy is shared with other upstream reads so
// explicitly configured private origins and reachable private CDNs still work.
func validHandoffTarget(r *http.Request, client *UpstreamClient, rawURL string) bool {
	target := parseClientResourceTarget(rawURL)
	if target == nil || client == nil || target.Hostname() == "" || strings.ContainsAny(rawURL, "\\\r\n\t #") {
		return false
	}
	if r != nil && r.Host != "" {
		if clientResourceBounces(r.Host, target) {
			return false
		}
		proxyScheme := "http"
		if r.TLS != nil || r.URL != nil && strings.EqualFold(r.URL.Scheme, "https") {
			proxyScheme = "https"
		}
		proxyOrigin := canonicalURLOrigin(&url.URL{Scheme: proxyScheme, Host: r.Host})
		if proxyOrigin != "" && proxyOrigin == canonicalURLOrigin(target) {
			return false
		}
	}
	return client.classifyOutboundTarget(target) != outboundTargetRejected
}

// Native clients expect relative playback URLs. Give them the same media
// entry point in all three modes and redirect only after access is checked.
var errHandoffProxyFallback = errors.New("redirect handoff would expose upstream credential; proxy instead")

func (a *App) writePlaybackHandoff(w http.ResponseWriter, r *http.Request, client *UpstreamClient, raw, mode string, kind streamHandoff) bool {
	handled, _ := a.writePlaybackHandoffOrProxy(w, r, client, raw, mode, kind)
	return handled
}

// writePlaybackHandoffOrProxy reports proxyFallback=true (nothing written)
// when redirect mode would otherwise hand the client a self-source URL
// carrying the upstream credential. Direct mode is unchanged.
func (a *App) writePlaybackHandoffOrProxy(w http.ResponseWriter, r *http.Request, client *UpstreamClient, raw, mode string, kind streamHandoff) (handled, proxyFallback bool) {
	w.Header().Set("Cache-Control", "no-store")
	r = r.WithContext(withOutboundTrace(r.Context()))
	req := requestContextFrom(r.Context())
	location, reason := "", "unproven-target"
	status := http.StatusBadGateway
	switch {
	case !validHandoffTarget(r, client, raw):
		reason = "invalid-target"
	case kind == externalHandoff:
		// These exact bytes came from PlaybackInfo. An origin change requires
		// renegotiation, never adding upstream authentication to a CDN URL.
		provenance := requestContextResourceQueryProvenance(req)
		if !client.isSelfURL(raw) && provenance.matches(parseClientResourceTarget(raw)) && provenance.source == resourceQueryProvenancePlaybackInfo {
			reason = handoffLocationCredentialIssue(raw, req, client.authSnapshot().AccessToken)
			if reason == "" {
				location, reason = raw, "issued-external"
			}
		}
	case !client.isSelfURL(raw):
		reason = "upstream-changed"
	case mode == "redirect" && r.Method == http.MethodHead && kind == upstreamHandoff:
		// HEAD must not fall through to directHandoffURL, which embeds the
		// upstream credential. Let the caller proxy it instead.
		return false, true
	case mode == "redirect" && r.Method != http.MethodHead:
		var err error
		location, err = a.resolveUpstreamHandoffURLForPlayback(r.Context(), r, client, raw)
		if errors.Is(err, errHandoffProxyFallback) {
			return false, true
		}
		reason = "resolved"
		if err != nil {
			location, reason = "", "resolution-failed"
			var retry *handoffRetryError
			if errors.As(err, &retry) {
				status = retry.status
				if retry.after != "" {
					w.Header().Set("Retry-After", retry.after)
				}
			}
		}
	default:
		location, reason = directHandoffURL(client, raw, requestContextResourceQueryProvenance(req)), "upstream"
		if location == "" {
			reason = "client-facing-url-empty"
		}
	}
	if location != "" {
		status = http.StatusFound
	}
	if a.Logger != nil {
		a.Logger.Infof("playback_delivery trace=%s server=%s mode=%s method=%s status=%d reason=%s", playbackTraceID(r), client.ID, mode, r.Method, status, reason)
	}
	if status != http.StatusFound {
		writeJSON(w, status, map[string]any{"message": "Upstream playback URL unavailable"})
		return false, false
	}
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusFound)
	return true, false
}

// Refresh a known, rotated credential only on an unsigned Emby media route.
// The upstream may have issued a different, independently scoped credential.
func directHandoffURL(client *UpstreamClient, raw string, proof *resourceQueryProvenance) string {
	u := parseClientResourceTarget(raw)
	if proof.matches(u) && managedEmbyResourcePath(u.Path) && !clientResourceHasTargetSignature(u) {
		auth := client.authSnapshot()
		for name, values := range u.Query() {
			if !isProxyCredentialQueryKey(name) {
				continue
			}
			for _, v := range values {
				if proof.knowsPrivate(v) && auth.AccessToken != v {
					if auth.AccessToken == "" {
						return ""
					}
					u.RawQuery, _ = rewriteRawQueryCredentials(u.RawQuery, auth.AccessToken)
					return u.String()
				}
			}
		}
	}
	return clientFacingPlaybackURL(client, raw)
}

type handoffRetryError struct {
	status int
	after  string
}

func (e *handoffRetryError) Error() string { return "upstream media temporarily unavailable" }

// Only rebase an unsigned Emby media URL which starts at a configured stream
// line. Keep every path/query byte after the deployment prefix. Never retry a
// later redirect or an HTTP refusal on a different line.
func handoffStreamLines(client *UpstreamClient, raw string) (string, []string) {
	u := parseClientResourceTarget(raw)
	if u == nil || !managedEmbyResourcePath(u.Path) || clientResourceHasTargetSignature(u) {
		return "", nil
	}
	client.mu.RLock()
	line := ""
	for _, base := range client.StreamBaseURLs {
		base = strings.TrimRight(base, "/")
		if len(base) > len(line) && strings.HasPrefix(raw, base+"/") {
			line = base
		}
	}
	client.mu.RUnlock()
	if line == "" {
		return "", nil
	}
	candidates := client.streamBaseCandidates()
	// Respect a specifically issued backup URL if that line is still live.
	for i, base := range candidates {
		if strings.TrimRight(base, "/") == line && i > 0 {
			copy(candidates[1:i+1], candidates[:i])
			candidates[0] = base
			break
		}
	}
	return line, candidates
}

func (a *App) logPlaybackHandoffHop(traceID, serverID string, hop int, method, requestRange string, status int, location, outcome, reason string) {
	if a == nil || a.Logger == nil {
		return
	}
	statusLabel := "none"
	if status != 0 {
		statusLabel = intToString(status)
	}
	a.Logger.Infof("playback_handoff_hop trace=%s server=%s hop=%d method=%s range=%s status=%s location=%s outcome=%s reason=%s",
		traceID, serverID, hop, method, requestRange, statusLabel, location, outcome, reason)
}

func (a *App) logPlaybackHandoffSummary(traceID, serverID, outcome, reason string, hops, status int) {
	if a == nil || a.Logger == nil {
		return
	}
	statusLabel := "none"
	if status != 0 {
		statusLabel = intToString(status)
	}
	a.Logger.Infof("playback_handoff trace=%s server=%s outcome=%s reason=%s hops=%d status=%s",
		traceID, serverID, outcome, reason, hops, statusLabel)
}

func playbackHandoffTraceID(ctx context.Context, r *http.Request) string {
	if ctx != nil {
		if trace, _ := ctx.Value(outboundTraceKey{}).(*outboundTrace); trace != nil {
			return trace.id
		}
	}
	if r == nil {
		return "none"
	}
	return playbackTraceID(r)
}

// probeHandoff sends requests to the configured upstream only. Some Emby
// servers reject a one-byte range even on files that support ordinary GET.
// Retry once without Range on 416, closing both response bodies unread.
func (a *App) probeHandoff(ctx context.Context, r *http.Request, client *UpstreamClient, raw string, headers http.Header, proof *resourceQueryProvenance, hop int) (*http.Response, string, string, error) {
	trace := playbackHandoffTraceID(ctx, r)
	var line string
	var lines []string
	if hop == 1 {
		line, lines = handoffStreamLines(client, raw)
	}
	if len(lines) == 0 {
		lines = []string{""}
	}
	tail := strings.TrimPrefix(raw, line)
	requestRange := "bytes=0-0"
	for i, base := range lines {
		current := strings.TrimRight(base, "/") + tail
		if !validHandoffTarget(r, client, current) || !client.isSelfURL(current) {
			return nil, current, "none", errUnsupportedOutboundTarget
		}
		headers.Set("Range", requestRange)
		resp, err := client.fetchResourceRedirectTargetWithProvenance(ctx, http.MethodGet, current, headers, proof)
		headers.Del("Range")
		if err != nil {
			// A URL parse failure after a response is not a failed dial.
			var networkErr net.Error
			var urlErr *url.Error
			cause := err
			if errors.As(err, &urlErr) {
				cause = urlErr.Err
			}
			if base == "" || ctx.Err() != nil || errors.Is(err, context.Canceled) || !errors.As(cause, &networkErr) && !errors.Is(cause, io.EOF) {
				return nil, current, requestRange, err
			}
			client.markStreamBaseFailed(base)
			if i+1 == len(lines) {
				return nil, current, requestRange, err
			}
			a.logPlaybackHandoffHop(trace, client.ID, hop, http.MethodGet, requestRange, 0, "none", "retry-line", diagnosticError(err))
			continue
		}
		if base != "" {
			client.markStreamBaseAlive(base)
		}
		if resp != nil && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			_ = resp.Body.Close()
			a.logPlaybackHandoffHop(trace, client.ID, hop, http.MethodGet, requestRange, resp.StatusCode, "none", "retry", "range-rejected")
			requestRange = "none"
			resp, err = client.fetchResourceRedirectTargetWithProvenance(ctx, http.MethodGet, current, headers, proof)
		}
		return resp, current, requestRange, err
	}
	return nil, raw, "none", errUnsupportedOutboundTarget
}

// Resolve only configured upstream origins. The first external Location is
// handed to the player without opening a CDN connection or changing signatures.
func (a *App) resolveUpstreamHandoffURL(ctx context.Context, r *http.Request, client *UpstreamClient, rawURL string) (string, error) {
	return a.resolveUpstreamHandoffURLMode(ctx, r, client, rawURL, false)
}

// Playback variant: a self-source direct response must not be handed to the
// client with the upstream credential embedded; signal proxy fallback.
func (a *App) resolveUpstreamHandoffURLForPlayback(ctx context.Context, r *http.Request, client *UpstreamClient, rawURL string) (string, error) {
	return a.resolveUpstreamHandoffURLMode(ctx, r, client, rawURL, true)
}

func (a *App) resolveUpstreamHandoffURLMode(ctx context.Context, r *http.Request, client *UpstreamClient, rawURL string, forbidSelfSource bool) (string, error) {
	ctx = withOutboundTrace(ctx)
	traceID := playbackHandoffTraceID(ctx, r)
	serverID := "none"
	if client != nil && client.ID != "" {
		serverID = client.ID
	}
	finish := func(target, reason string, hops, status int, err error) (string, error) {
		outcome := "success"
		if err != nil {
			outcome = "failure"
		}
		a.logPlaybackHandoffSummary(traceID, serverID, outcome, reason, hops, status)
		return target, err
	}
	if client == nil || strings.TrimSpace(rawURL) == "" {
		return finish("", "missing-url", 0, 0, errors.New("missing upstream handoff URL"))
	}
	if !validHandoffTarget(r, client, rawURL) || !client.isSelfURL(rawURL) {
		return finish("", "invalid-request-url", 0, 0, errors.New("invalid upstream handoff URL"))
	}
	timeout := time.Duration(client.timeouts.API) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reqCtx := requestContextFrom(ctx)
	headers := client.identityHeaders(reqCtx, a.Identity)
	provenance := requestContextResourceQueryProvenance(reqCtx)
	current := rawURL
	visited := map[string]bool{}
	lastStatus := 0
	for hop := 0; hop < maxStreamRedirectHops; hop++ {
		if visited[current] {
			a.logPlaybackHandoffHop(traceID, serverID, hop+1, "none", "none", 0, "same-upstream", "failure", "redirect-loop")
			return finish("", "redirect-loop", hop, lastStatus, errors.New("upstream handoff redirect loop"))
		}
		resp, probed, requestRange, err := a.probeHandoff(ctx, r, client, current, headers, provenance, hop+1)
		current = probed
		visited[current] = true
		if err != nil {
			reason := diagnosticError(err)
			a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, 0, "none", "failure", reason)
			return finish("", reason, hop+1, 0, err)
		}
		if resp == nil {
			a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, 0, "none", "failure", "empty-response")
			return finish("", "empty-response", hop+1, 0, errors.New("empty upstream handoff response"))
		}
		location, redirected := upstreamHandoffLocation(resp)
		status := resp.StatusCode
		lastStatus = status
		_ = resp.Body.Close()
		if isRedirectStatus(status) {
			if !redirected || !validHandoffTarget(r, client, location) {
				locationClass := "invalid"
				if strings.TrimSpace(resp.Header.Get("Location")) == "" {
					locationClass = "missing"
				}
				a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, status, locationClass, "failure", "invalid-location")
				return finish("", "invalid-location", hop+1, status, errors.New("invalid upstream handoff Location"))
			}
			if client.isSelfURL(location) {
				a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, status, "same-upstream", "follow", "same-upstream-redirect")
				provenance = provenance.deriveRedirect(location, resourceQueryPrivateTokens(reqCtx, client.authSnapshot().AccessToken)...)
				current = location
				continue
			}
			if issue := handoffLocationCredentialIssue(location, reqCtx, client.authSnapshot().AccessToken); issue != "" {
				a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, status, "external", "failure", issue)
				errorMessage := "upstream handoff Location contains a private credential"
				if issue == "malformed-query" {
					errorMessage = "upstream handoff Location query is malformed"
				}
				return finish("", issue, hop+1, status, errors.New(errorMessage))
			}
			a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, status, "external", "success", "external-location")
			// The first CDN Location is already the direct URL. EIO never opens
			// that media connection or reconstructs its signed query.
			return finish(location, "external-location", hop+1, status, nil)
		}
		if status < 200 || status >= 300 {
			a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, status, "none", "failure", "upstream-status")
			if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
				return finish("", "upstream-status", hop+1, status, &handoffRetryError{status, resp.Header.Get("Retry-After")})
			}
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				client.requestAuthRecovery()
			}
			return finish("", "upstream-status", hop+1, status, errors.New("upstream handoff request failed"))
		}
		// The transport can refresh stale Emby auth on a managed route.
		// Hand out the URL which actually succeeded, not the stale input.
		if resp.Request != nil && resp.Request.URL != nil && client.isSelfURL(resp.Request.URL.String()) {
			current = resp.Request.URL.String()
		}
		if forbidSelfSource {
			a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, status, "same-upstream", "failure", "direct-response-proxy-fallback")
			return finish("", "direct-response-proxy-fallback", hop+1, status, errHandoffProxyFallback)
		}
		target := clientFacingPlaybackURL(client, current)
		if target == "" {
			a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, status, "none", "failure", "client-facing-url-empty")
			return finish("", "client-facing-url-empty", hop+1, status, errors.New("upstream handoff URL could not be made client-facing"))
		}
		a.logPlaybackHandoffHop(traceID, serverID, hop+1, http.MethodGet, requestRange, status, "none", "success", "direct-response")
		return finish(target, "direct-response", hop+1, status, nil)
	}
	return finish("", "hop-limit", maxStreamRedirectHops, lastStatus, errors.New("upstream handoff redirect limit reached"))
}

func handoffLocationCredentialIssue(rawURL string, reqCtx *RequestContext, upstreamToken string) string {
	target, err := url.Parse(rawURL)
	if err != nil {
		return "malformed-query"
	}
	query, err := url.ParseQuery(target.RawQuery)
	if err != nil {
		return "malformed-query"
	}
	private := map[string]bool{}
	for _, token := range resourceQueryPrivateTokens(reqCtx, upstreamToken) {
		private[token] = true
	}
	for _, values := range query {
		for _, value := range values {
			if value != "" && (private[value] || requestContextResourceQueryProvenance(reqCtx).knowsPrivate(value)) {
				return "private-token-location"
			}
		}
	}
	return ""
}

func upstreamHandoffLocation(resp *http.Response) (string, bool) {
	if resp == nil || !isRedirectStatus(resp.StatusCode) {
		return "", false
	}
	location := strings.TrimSpace(resp.Header.Get("Location"))
	if location == "" {
		return "", false
	}
	var base *url.URL
	if resp.Request != nil {
		base = resp.Request.URL
	}
	abs, err := resolveRedirectTarget(base, location)
	if err != nil || abs == nil || abs.User != nil || abs.Host == "" || (abs.Scheme != "http" && abs.Scheme != "https") {
		return "", false
	}
	// Keep an absolute Location byte-for-byte so CDN signatures remain valid.
	if parsed, parseErr := url.Parse(location); parseErr == nil && parsed.IsAbs() {
		return location, true
	}
	return abs.String(), true
}
