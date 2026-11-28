package backend

import (
	"net"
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
	clientResourceReasonUnprovenSignature    clientResourceReason = "unproven-target-signature"
	clientResourceReasonUnsignedTarget       clientResourceReason = "unsigned-external-target"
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
// Only the target's own delivery evidence may reach the client: a credential
// value this proxy knows to be private (or one the upstream delegated into a
// media Location) would expose the shared account, so it is server-followed or
// refused instead.
//
// Beyond the exact-URL provenance record, a media target must independently
// prove that its own signature belongs to the bytes about to be emitted:
//   - a target carrying a signed query is only exposed from the exact URI bytes
//     the issuing answer carried (a re-encoded or reordered query would not
//     verify against the signature), and
//   - an unsigned external target is only exposed when the provenance is an
//     authoritative resource registration, not a hop derived while resolving a
//     redirect.
//
// Anything else is followed server-side or fails explicitly; a guessed or
// partially sanitized external URL is never returned.
// 中文：外域媒体只能交付目标自身签名的原始字节，或已登记来源证明；否则服务端跟随/失败。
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
	issuedURL := clientResourceIssuedBytes(req.ResourceURI, req.Target)
	// issuedExact means the caller can still render the exact byte sequence the
	// issuing answer carried, which is the only form a signature can cover.
	issuedExact := req.ResourceURI != "" && issuedURL == req.ResourceURI
	if req.Purpose == clientResourceForPublicProfile {
		// Display-only link: it is never fetched by this proxy, so the evidence is
		// only that the address itself is a clean public one. It must not be a
		// loopback/private address literal, must not carry a credential parameter,
		// and is emitted with its original bytes so it still opens as authored.
		if !clientResourcePublicAddressAllowed(req.Target) {
			decision.Outcome, decision.Reason = clientResourceUnavailable, clientResourceReasonPublicOrigin
			return decision
		}
		if clientResourceHasCredentialQuery(req.Target) {
			decision.Outcome, decision.Reason = clientResourceUnavailable, clientResourceReasonPublicCredential
			return decision
		}
		decision.Outcome, decision.URL, decision.Reason = clientResourceExactURL, issuedURL, clientResourceReasonExactTarget
		return decision
	}
	proven := req.Provenance != nil && req.Provenance.attested() && req.Provenance.matches(req.Target)
	if !proven {
		return decideUnprovenExternalClientResource(req, decision, clientResourceReasonUnprovenTarget)
	}
	signed := clientResourceHasTargetSignature(req.Target)
	if signed && !issuedExact {
		// The signature covers the issued bytes; re-serializing the URL would
		// change them and silently break the target's own verification.
		return decideUnprovenExternalClientResource(req, decision, clientResourceReasonUnprovenSignature)
	}
	if !signed && !req.Provenance.registeredResourceAnswer() {
		// A redirect hop's derivation is not delivery authority: without the
		// target's own signed query or an authoritative resource registration,
		// the URL has no evidence that it may be handed to the client.
		return decideUnprovenExternalClientResource(req, decision, clientResourceReasonUnsignedTarget)
	}
	decision.Outcome, decision.URL, decision.Reason = clientResourceExactURL, issuedURL, clientResourceReasonExactTarget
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

// clientResourceTargetSignatureKeys are the query parameter names a target's own
// origin uses to sign one delivery URL. The list mirrors the signed-query
// classification of outbound_resource_query.go so a URL that the outbound policy
// treats as signed is also treated as signed for client delivery: its bytes must
// be preserved exactly.
var clientResourceTargetSignatureKeys = map[string]bool{
	"sig": true, "signature": true, "hmac": true, "hash": true, "policy": true,
	"key-pair-id": true, "x-amz-signature": true, "x-goog-signature": true,
	"expires": true, "expire": true, "sv": true, "se": true,
}

// clientResourceHasTargetSignature reports whether the target carries a query
// parameter its own origin used to sign the delivery. A malformed escape is
// treated as signed (fail closed): the bytes are then only emitted when the
// issued byte sequence can be preserved exactly.
// 中文：签名参数只有配合原始字节一起交付才成立，重排 query 会让签名失效。
func clientResourceHasTargetSignature(target *url.URL) bool {
	if target == nil || target.RawQuery == "" {
		return false
	}
	for _, field := range strings.Split(target.RawQuery, "&") {
		key, _, _ := strings.Cut(field, "=")
		decoded, err := url.QueryUnescape(key)
		if err != nil {
			return true
		}
		if clientResourceTargetSignatureKeys[strings.ToLower(strings.TrimSpace(decoded))] {
			return true
		}
	}
	return false
}

// registeredResourceAnswer reports whether this provenance bound the exact URL as
// an authoritative registration — a validated PlaybackInfo answer, a manifest
// this proxy fetched itself, or a resource this proxy minted — rather than by
// merely deriving one redirect hop. A derived hop is not independent evidence
// that an unsigned external target may be delivered.
func (p *resourceQueryProvenance) registeredResourceAnswer() bool {
	if !p.attested() {
		return false
	}
	switch p.source {
	case resourceQueryProvenancePlaybackInfo, resourceQueryProvenanceManifest, resourceQueryProvenanceStreamRedirect:
		return true
	default:
		return false
	}
}

// clientResourcePublicAddressAllowed rejects a display-only link whose host is a
// loopback, private, link-local or multicast address literal. External hostnames
// are not resolved here (this is not an outbound fetch); a private upstream
// origin is already rejected by the trusted-origin classification.
func clientResourcePublicAddressAllowed(target *url.URL) bool {
	if target == nil {
		return false
	}
	host := strings.Trim(target.Hostname(), "[]")
	if host == "" {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return true
	}
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast())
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

// --- Client DTO exits -------------------------------------------------------
//
// The two helpers below are the callable entries for response DTOs that carry
// URLs a client would render or fetch. Both run every known field through
// decideClientResource, log only the safe decision triple and never emit a URL
// this proxy cannot account for. They do not decide authorization: the caller
// has already proven the account may read the item.

// clientMediaSourceFieldKeys are the MediaSource keys that carry a fetchable
// media address. Path exposes the upstream node's filesystem layout; it and the
// two delivery URLs are the same keys the detail/playback privacy layers already
// treat as controlled resource addresses.
var clientMediaSourceFieldKeys = []string{playbackPathField, directStreamField, "TranscodingUrl"}

// clientDeliveryStreamFieldKey is the MediaStream key that names a fetchable
// subtitle/attachment resource.
const clientDeliveryStreamFieldKey = "DeliveryUrl"

// sanitizeClientItemMediaFields is the media-field controlled exit for a list of
// item DTOs (the attachment/Intros/AdditionalParts children were the known gap).
// IDs, Container, UserData and stream metadata stay intact; only a media address
// the single client-URL policy can prove as this proxy's own controlled route is
// kept. In the current policy that means every upstream Path / DirectStreamUrl /
// TranscodingUrl / DeliveryUrl is removed: the client negotiates playback through
// its normal PlaybackInfo call, which registers controlled routes with their own
// per-request re-authorization. Removing rather than rewriting is deliberate —
// an attachment child DTO has no planner registration of its own.
//
// The caller must pass the upstream client that issued the DTOs so a private
// upstream origin is classified as such; a nil client fails every field closed.
// 中文：附件/Intros 子 DTO 的媒体地址没有自己的注册计划，只能删除，客户端改走 PlaybackInfo。
func (a *App) sanitizeClientItemMediaFields(r *http.Request, sourceClient *UpstreamClient, items []map[string]any) []clientResourceDecision {
	decisions := make([]clientResourceDecision, 0, len(items))
	for _, item := range items {
		decisions = append(decisions, a.sanitizeClientDTOMediaFields(r, sourceClient, item)...)
	}
	return decisions
}

// sanitizeClientDTOMediaFields is the single-DTO form of
// sanitizeClientItemMediaFields: the DTO's own media keys, every MediaSources
// entry and every MediaStreams DeliveryUrl are adjudicated and cleared when the
// policy cannot prove them.
func (a *App) sanitizeClientDTOMediaFields(r *http.Request, sourceClient *UpstreamClient, dto map[string]any) []clientResourceDecision {
	if dto == nil {
		return nil
	}
	reqCtx := requestContextFrom(r.Context())
	authToken := ""
	if sourceClient != nil {
		authToken = sourceClient.authSnapshot().AccessToken
	}
	privateValues := resourceQueryPrivateTokens(reqCtx, authToken)
	decisions := make([]clientResourceDecision, 0, 4)
	decideField := func(raw string) bool {
		var target *url.URL
		if raw != "" {
			target = parseClientResourceTarget(raw)
		}
		decision := decideClientResource(clientResourceRequest{
			Purpose:       clientResourceForResourceDTO,
			Client:        sourceClient,
			Authorized:    true,
			ProxyHost:     r.Host,
			ResourceURI:   raw,
			Target:        target,
			PrivateValues: privateValues,
		})
		a.logClientResourceDecision(r, "item-media-field", decision)
		decisions = append(decisions, decision)
		return decision.Outcome == clientResourceExactURL
	}
	sanitizeKeys := func(target map[string]any, keys ...string) {
		if target == nil {
			return
		}
		for _, key := range keys {
			raw, exists := target[key]
			if !exists {
				continue
			}
			value, _ := raw.(string)
			if value == "" || !decideField(value) {
				delete(target, key)
			}
		}
	}
	sanitizeKeys(dto, clientMediaSourceFieldKeys...)
	for _, source := range clientMediaSourceMaps(dto["MediaSources"]) {
		sanitizeKeys(source, clientMediaSourceFieldKeys...)
		for _, stream := range clientMediaSourceMaps(source["MediaStreams"]) {
			sanitizeKeys(stream, clientDeliveryStreamFieldKey)
		}
	}
	return decisions
}

// clientMediaSourceMaps normalizes the []any / []map shapes a DTO list can have.
// Upstream JSON decodes to []any; tests and in-process builders may hand over the
// typed slice directly, and a field the sanitizer cannot enumerate must fail
// closed rather than be skipped.
func clientMediaSourceMaps(raw any) []map[string]any {
	switch typed := raw.(type) {
	case []any:
		maps := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			if item, ok := entry.(map[string]any); ok {
				maps = append(maps, item)
			}
		}
		return maps
	case []map[string]any:
		return typed
	default:
		return nil
	}
}

// 中文：资料链接只做展示，不代理抓取；只放行 http(s)、无 userinfo、无凭据参数、
// 非私有源/私网地址，并保留原始字节。
// sanitizeClientPublicProfileLinks is the production entry for display-only
// profile links (BaseItemDto.ExternalUrls, e.g. a Person/Studio page linking to
// IMDb). They are not fetched by this proxy, so the public-profile purpose only
// validates the address: http(s) only, no userinfo, no credential query value, no
// private upstream origin, no loopback/private address literal, and no bounce
// back to this proxy. A link that passes keeps its original bytes so it still
// opens exactly as authored; the rest are dropped.
func (a *App) sanitizeClientPublicProfileLinks(r *http.Request, sourceClient *UpstreamClient, dto map[string]any) []clientResourceDecision {
	raw, exists := dto["ExternalUrls"]
	if !exists {
		return nil
	}
	entries := clientMediaSourceMaps(raw)
	if len(entries) == 0 {
		// An already empty list is clean and keeps its shape; a value this
		// sanitizer cannot enumerate fails closed instead of passing through.
		switch raw.(type) {
		case []any, []map[string]any:
		default:
			delete(dto, "ExternalUrls")
		}
		return nil
	}
	kept := make([]any, 0, len(entries))
	decisions := make([]clientResourceDecision, 0, len(entries))
	for _, link := range entries {
		linkURL, _ := link["Url"].(string)
		var target *url.URL
		if linkURL != "" {
			target = parseClientResourceTarget(linkURL)
		}
		decision := decideClientResource(clientResourceRequest{
			Purpose:     clientResourceForPublicProfile,
			Client:      sourceClient,
			Authorized:  true,
			ProxyHost:   r.Host,
			ResourceURI: linkURL,
			Target:      target,
		})
		a.logClientResourceDecision(r, "public-profile-link", decision)
		decisions = append(decisions, decision)
		if decision.Outcome != clientResourceExactURL || decision.URL == "" {
			continue
		}
		link["Url"] = decision.URL
		kept = append(kept, link)
	}
	if len(kept) == 0 {
		delete(dto, "ExternalUrls")
	} else {
		dto["ExternalUrls"] = kept
	}
	return decisions
}
