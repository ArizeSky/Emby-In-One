package backend

import (
	"net/http"
	"net/url"
	"strings"
)

// This file is the single client-URL decision entry: every URL this proxy is
// about to expose to a client passes through decideClientResource first. The
// input names the purpose (media redirect, resource DTO, public profile), the
// fixed source and the exact target; the answer says whether the target may be
// emitted byte-for-byte, must be replaced by a same-origin controlled media
// route, must be fetched server-side, or must fail explicitly.
//
// It deliberately reuses the existing policy layers instead of re-deriving
// trust: outbound_hop.go classifies the target origin, outbound_resource_query.go
// and resource_query_provenance.go supply the exact-URL authority and the private
// credential values, and playback_url.go builds the local controlled route. A
// URL that would expose the shared upstream account to a client (an upstream
// origin, or an external URL carrying our access token) is never emitted.

// clientResourcePurpose names why a URL is about to leave this proxy.
type clientResourcePurpose uint8

const (
	// clientResourceForMediaRedirect is a media Location handed to a player, or
	// returned by a stream exit in place of the bytes.
	clientResourceForMediaRedirect clientResourcePurpose = iota + 1
	// clientResourceForResourceDTO is a MediaSource media address inside a DTO
	// (Path, DirectStreamUrl, TranscodingUrl, DeliveryUrl). Only a same-origin
	// controlled route may be emitted for it.
	clientResourceForResourceDTO
	// clientResourceForPublicProfile is a display-only link (ExternalUrls): it is
	// not fetched by this proxy, so it only has to be a clean public address that
	// carries none of our credentials and none of our private origins.
	clientResourceForPublicProfile
)

func (p clientResourcePurpose) String() string {
	switch p {
	case clientResourceForMediaRedirect:
		return "media-redirect"
	case clientResourceForResourceDTO:
		return "resource-dto"
	case clientResourceForPublicProfile:
		return "public-profile"
	default:
		return "unknown"
	}
}

// clientResourceOutcome is what the response boundary must do with the target.
type clientResourceOutcome uint8

const (
	// clientResourceUnavailable means no URL may be emitted and the caller must
	// return an explicit error/drop result rather than guess a target.
	clientResourceUnavailable clientResourceOutcome = iota
	// clientResourceExactURL means the target is the target's own answer and may
	// be emitted with its original URI bytes preserved (a delegated signature
	// keeps verifying).
	clientResourceExactURL
	// clientResourceLocalMedia means the caller must emit this proxy's own
	// controlled media route for the fixed source/item instead of the target.
	clientResourceLocalMedia
	// clientResourceServerFollow means the caller must fetch the target itself
	// and relay the bytes; the client never sees the URL.
	clientResourceServerFollow
)

func (o clientResourceOutcome) String() string {
	switch o {
	case clientResourceExactURL:
		return "exact-url"
	case clientResourceLocalMedia:
		return "local-media"
	case clientResourceServerFollow:
		return "server-follow"
	default:
		return "unavailable"
	}
}

// clientResourceReason is the safe failure/decision category. Reasons never carry
// a URL fragment, host, query value or credential, so they can be logged as-is.
type clientResourceReason string

const (
	clientResourceReasonNotAuthorized        clientResourceReason = "not-authorized"
	clientResourceReasonSourceUnbound        clientResourceReason = "source-unbound"
	clientResourceReasonUnresolvedTarget     clientResourceReason = "unresolved-target"
	clientResourceReasonUnsupportedTarget    clientResourceReason = "unsupported-target"
	clientResourceReasonProxyLoop            clientResourceReason = "proxy-bounce"
	clientResourceReasonLocalMediaRequired   clientResourceReason = "local-media-required"
	clientResourceReasonLocalMediaCapacity   clientResourceReason = "local-media-capacity"
	clientResourceReasonUpstreamOriginFollow clientResourceReason = "upstream-origin-follow"
	clientResourceReasonSharedCredential     clientResourceReason = "shared-credential-in-target"
	clientResourceReasonUnprovenTarget       clientResourceReason = "unproven-external-target"
	clientResourceReasonPublicOrigin         clientResourceReason = "public-profile-private-origin"
	clientResourceReasonPublicCredential     clientResourceReason = "public-profile-credential"
	clientResourceReasonExactTarget          clientResourceReason = "target-own-signature"
	clientResourceReasonLocalMediaMinted     clientResourceReason = "controlled-local-media"
)

// clientResourceRequest is one response-boundary decision. Target must already be
// resolved to an absolute URL by the caller; ResourceURI is the raw URI as
// issued (used only for diagnostics and provenance matching by the caller).
type clientResourceRequest struct {
	Purpose clientResourcePurpose
	// Client is the fixed upstream the resource was issued by.
	Client *UpstreamClient
	// Authorized reports that this request's live local session may receive a
	// playable URL for the resource (auth, server grant and parental decision).
	Authorized bool
	// ProxyHost is r.Host. A target pointing back at this proxy is a bounce loop,
	// never a client URL.
	ProxyHost      string
	VirtualItemID  string
	OriginalItemID string
	ResourceURI    string
	Target         *url.URL
	// Provenance is the exact-URL authority carried by the issuing answer.
	Provenance *resourceQueryProvenance
	// PrivateValues are credential values this proxy knows to be private (shared
	// account token, local session token, playback capability).
	PrivateValues []string
	// AllowServerFollow permits the server-follow outcome when the target cannot
	// be exposed but may be fetched by this proxy.
	AllowServerFollow bool
	// MintLocalMedia mints this proxy's controlled route for exactly this target.
	// nil means the caller cannot mint one immediately.
	MintLocalMedia func() (string, bool)
	// CanMintLocalMedia reports that the caller's pipeline will mint a controlled
	// route later (the PlaybackInfo planner registers all handles atomically), so
	// the contract is local-media with an empty URL.
	CanMintLocalMedia bool
}

// clientResourceDecision is the answer to one clientResourceRequest.
type clientResourceDecision struct {
	Purpose clientResourcePurpose
	Outcome clientResourceOutcome
	// URL is the exact target for clientResourceExactURL and the minted local
	// route for clientResourceLocalMedia when MintLocalMedia ran; otherwise empty.
	URL    string
	Reason clientResourceReason
}

// decideClientResource is the single policy for a URL about to be exposed to a
// client. It never writes a response and never logs a URL.
func decideClientResource(req clientResourceRequest) clientResourceDecision {
	decision := clientResourceDecision{Purpose: req.Purpose}
	fail := func(reason clientResourceReason) clientResourceDecision {
		decision.Outcome, decision.Reason = clientResourceUnavailable, reason
		return decision
	}
	if !req.Authorized {
		return fail(clientResourceReasonNotAuthorized)
	}
	if req.Client == nil {
		return fail(clientResourceReasonSourceUnbound)
	}
	target := req.Target
	if target == nil || target.Host == "" {
		return fail(clientResourceReasonUnresolvedTarget)
	}
	if clientResourceBounces(req.ProxyHost, target) {
		// Handing the player a URL back to this proxy would make it request the
		// same media again (a redirect loop), and following it here would make the
		// proxy call itself.
		return fail(clientResourceReasonProxyLoop)
	}
	class := req.Client.classifyOutboundTarget(target)
	switch class {
	case outboundTargetRejected:
		return fail(clientResourceReasonUnsupportedTarget)
	case outboundTargetTrusted:
		return decideTrustedClientResource(req, decision)
	default:
		return decideExternalClientResource(req, decision)
	}
}

// decideTrustedClientResource handles a target on one of the fixed upstream's own
// configured origins. It is always this proxy's private media endpoint: emitting
// it would hand out the upstream address and, on the media routes, the shared
// account credential. It must become a controlled local route or be relayed.
func decideTrustedClientResource(req clientResourceRequest, decision clientResourceDecision) clientResourceDecision {
	if req.Purpose == clientResourceForPublicProfile {
		// A private upstream address is not a public profile link.
		decision.Outcome, decision.Reason = clientResourceUnavailable, clientResourceReasonPublicOrigin
		return decision
	}
	if req.MintLocalMedia != nil {
		if local, ok := req.MintLocalMedia(); ok && local != "" {
			decision.Outcome, decision.URL, decision.Reason = clientResourceLocalMedia, local, clientResourceReasonLocalMediaMinted
			return decision
		}
		decision.Outcome, decision.Reason = clientResourceUnavailable, clientResourceReasonLocalMediaCapacity
		return decision
	}
	if req.CanMintLocalMedia {
		decision.Outcome, decision.Reason = clientResourceLocalMedia, clientResourceReasonLocalMediaMinted
		return decision
	}
	if req.AllowServerFollow {
		decision.Outcome, decision.URL, decision.Reason = clientResourceServerFollow, req.Target.String(), clientResourceReasonUpstreamOriginFollow
		return decision
	}
	decision.Outcome, decision.Reason = clientResourceUnavailable, clientResourceReasonLocalMediaRequired
	return decision
}

// decideExternalClientResource handles a target outside the configured origins.
// Only the target's own signature may reach the client: a credential value this
// proxy knows to be private (or one the upstream delegated into a media Location)
// would expose the shared account, so it is server-followed or refused instead.
func decideExternalClientResource(req clientResourceRequest, decision clientResourceDecision) clientResourceDecision {
	if req.Purpose == clientResourceForResourceDTO {
		// A MediaSource field must address this proxy for the fixed item; an
		// external address there is unproven and would bypass per-request
		// re-authorization.
		decision.Outcome, decision.Reason = clientResourceUnavailable, clientResourceReasonUnprovenTarget
		return decision
	}
	if clientResourceExposesSharedCredential(req.Target, req.Provenance, req.PrivateValues) {
		return decideUnprovenExternalClientResource(req, decision, clientResourceReasonSharedCredential)
	}
	proven := req.Provenance != nil && req.Provenance.matches(req.Target)
	if req.Purpose == clientResourceForPublicProfile {
		// Display-only link: no exact-URL authority is needed, but it must be a
		// plain public address and it must not be issued from a trusted media
		// answer with our credential attached.
		if clientResourceHasCredentialQuery(req.Target) {
			decision.Outcome, decision.Reason = clientResourceUnavailable, clientResourceReasonPublicCredential
			return decision
		}
		decision.Outcome, decision.URL, decision.Reason = clientResourceExactURL, clientResourceIssuedBytes(req.ResourceURI, req.Target), clientResourceReasonExactTarget
		return decision
	}
	if !proven {
		return decideUnprovenExternalClientResource(req, decision, clientResourceReasonUnprovenTarget)
	}
	decision.Outcome, decision.URL, decision.Reason = clientResourceExactURL, clientResourceIssuedBytes(req.ResourceURI, req.Target), clientResourceReasonExactTarget
	return decision
}

// decideUnprovenExternalClientResource chooses between the approved server-side
// follow and an explicit failure when the target cannot be exposed as-is.
func decideUnprovenExternalClientResource(req clientResourceRequest, decision clientResourceDecision, reason clientResourceReason) clientResourceDecision {
	if req.AllowServerFollow {
		decision.Outcome, decision.URL, decision.Reason = clientResourceServerFollow, req.Target.String(), reason
		return decision
	}
	decision.Outcome, decision.Reason = clientResourceUnavailable, reason
	return decision
}

// parseClientResourceTarget parses an absolute http(s) URL for a decision; a
// malformed, relative or userinfo-carrying value yields nil so the decision fails
// instead of guessing a host.
func parseClientResourceTarget(raw string) *url.URL {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Scheme == "" {
		return nil
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		return parsed
	default:
		return nil
	}
}

// clientResourceBounces reports whether the target points back at this proxy's
// own client-visible origin.
func clientResourceBounces(proxyHost string, target *url.URL) bool {
	if target == nil || target.Host == "" {
		return false
	}
	if proxyHost == "" {
		return false
	}
	return strings.EqualFold(target.Host, proxyHost)
}

// clientResourceIssuedBytes preserves the target's original URI bytes when the
// URI that was issued already names this exact absolute target: a signature some
// CDN built over its own encoding keeps verifying. A relative or differently
// rendered URI falls back to the resolved absolute form.
func clientResourceIssuedBytes(raw string, target *url.URL) string {
	if target == nil {
		return ""
	}
	if raw != "" {
		if parsed, err := url.Parse(raw); err == nil && parsed.IsAbs() && parsed.String() == target.String() {
			return raw
		}
	}
	return target.String()
}

// clientResourceExposesSharedCredential reports whether the target's query
// carries a credential this proxy must not reveal. It checks the values this
// request knows are private and any upstream credential the Location explicitly
// delegated: both are usable by a client against the shared upstream account.
func clientResourceExposesSharedCredential(target *url.URL, provenance *resourceQueryProvenance, private []string) bool {
	if target == nil || target.RawQuery == "" {
		return false
	}
	for key, values := range target.Query() {
		if !isProxyCredentialQueryKey(key) {
			continue
		}
		for _, value := range values {
			if value == "" {
				continue
			}
			if provenance != nil && provenance.delegated != "" && value == provenance.delegated {
				return true
			}
			if provenance != nil && provenance.knowsPrivate(value) {
				return true
			}
			for _, secret := range private {
				if secret != "" && value == secret {
					return true
				}
			}
		}
	}
	return false
}

// clientResourceHasCredentialQuery reports whether a governing credential
// parameter appears at all, without needing to know its value.
func clientResourceHasCredentialQuery(target *url.URL) bool {
	if target == nil || target.RawQuery == "" {
		return false
	}
	for key := range target.Query() {
		if isProxyCredentialQueryKey(key) {
			return true
		}
	}
	return false
}

// logClientResourceDecision records the purpose, outcome and safe reason of one
// client URL decision. The target, its host, its query and every credential are
// deliberately absent.
func (a *App) logClientResourceDecision(r *http.Request, exit string, decision clientResourceDecision) {
	if a.Logger == nil {
		return
	}
	a.Logger.Infof("client_resource trace=%s exit=%s purpose=%s outcome=%s reason=%s",
		playbackTraceID(r), exit, decision.Purpose, decision.Outcome, decision.Reason)
}

// writeClientResourceFailure answers a stream exit whose redirect target could
// not be exposed. Capacity pressure is retryable; every other refusal is a
// definite 502, never a guessed or partially sanitized URL.
func (a *App) writeClientResourceFailure(w http.ResponseWriter, decision clientResourceDecision) {
	if decision.Reason == clientResourceReasonLocalMediaCapacity {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"message": "Stream resource capacity exhausted; retry later"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream redirect cannot be safely exposed to the client"})
}

// writeClientResourceRedirect hands a redirect to the client only after the
// decision allowed the exact Location. The upstream redirect's HTML body is
// never relayed — it can restate the upstream URL and its embedded credential —
// and the framing headers describing that body are dropped so net/http computes
// this response itself.
func writeClientResourceRedirect(w http.ResponseWriter, resp *http.Response, target string, status int) {
	if resp != nil {
		copyStreamResponseHeaders(w, resp)
	}
	w.Header().Del("Content-Length")
	w.Header().Del("Content-Type")
	w.Header().Del("Content-Encoding")
	w.Header().Set("Location", target)
	w.WriteHeader(clientResourceRedirectStatus(status))
}

// clientResourceRedirectStatus keeps the upstream status only when it is a real
// redirect; anything else is not a redirect this helper may emit.
func clientResourceRedirectStatus(status int) int {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return status
	default:
		return http.StatusFound
	}
}

// decideStreamRedirect evaluates one upstream Location for a media stream. The
// target is resolved against the response that issued it and its authority is the
// redirect provenance bound to exactly that URL, so a previous hop's signature
// never authorizes a new target.
func (a *App) decideStreamRedirect(r *http.Request, client *UpstreamClient, reqCtx *RequestContext, resp *http.Response) clientResourceDecision {
	if client == nil || resp == nil {
		return decideClientResource(clientResourceRequest{Purpose: clientResourceForMediaRedirect, Authorized: true})
	}
	location := strings.TrimSpace(resp.Header.Get("Location"))
	if location == "" {
		return decideClientResource(clientResourceRequest{Purpose: clientResourceForMediaRedirect, Client: client, Authorized: true})
	}
	var base *url.URL
	if resp.Request != nil {
		base = resp.Request.URL
	}
	abs, err := resolveRedirectTarget(base, location)
	if err != nil || abs == nil {
		return decideClientResource(clientResourceRequest{Purpose: clientResourceForMediaRedirect, Client: client, Authorized: true})
	}
	provenance := client.mediaRedirectProvenance(requestContextResourceQueryProvenance(reqCtx), resp.Request, abs, reqCtx, true)
	return decideClientResource(clientResourceRequest{
		Purpose:           clientResourceForMediaRedirect,
		Client:            client,
		Authorized:        true,
		ProxyHost:         r.Host,
		ResourceURI:       location,
		Target:            abs,
		Provenance:        provenance,
		PrivateValues:     resourceQueryPrivateTokens(reqCtx, client.authSnapshot().AccessToken),
		AllowServerFollow: true,
	})
}

// mintStreamRedirectMediaURL registers the exact target a legacy redirect-mode
// response would have handed to the client and returns this proxy's same-origin
// media route for it. The upstream URL (with the shared account credential) then
// never leaves the server; the client's follow is served by serveStreamResource
// with the normal per-request re-authorization. A failed registration is a
// capacity failure the caller reports explicitly.
func (a *App) mintStreamRedirectMediaURL(reqCtx *RequestContext, client *UpstreamClient, redirectURL, virtualItemID, originalID, routeRoot, timelineSession, container string, playbackMedia bool) (string, bool) {
	if a == nil || a.StreamResources == nil || client == nil || redirectURL == "" || virtualItemID == "" {
		return "", false
	}
	userID := streamResourceUserID(reqCtx)
	if userID == "" {
		return "", false
	}
	authToken := client.authSnapshot().AccessToken
	provenance := newResourceQueryProvenance(resourceQueryProvenanceStreamRedirect, redirectURL,
		resourceQueryPrivateTokens(reqCtx, authToken)...)
	if !provenance.attested() {
		return "", false
	}
	ids, ok := a.StreamResources.registerAll([]streamResourceEntry{{
		UserID:          userID,
		VirtualItemID:   virtualItemID,
		ServerID:        client.ID,
		OriginalID:      originalID,
		PlaybackMedia:   playbackMedia,
		ResourceURL:     redirectURL,
		Provenance:      provenance,
		TimelineSession: timelineSession,
	}})
	if !ok {
		return "", false
	}
	proxyToken := ""
	if reqCtx != nil {
		proxyToken = reqCtx.ProxyToken
	}
	return streamResourceClientURL(routeRoot, virtualItemID, ids[0], container, proxyToken), true
}
