package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// Web external playback handoff (plan §A1).
//
// The Web client asks the server for a short-lived, single-file URL it can hand
// to an external player (IINA and friends). The URL carries one handoff ticket as
// its only credential; the ticket names one already frozen playback source, so the
// external player never learns an upstream host, an upstream token or an EIO
// session, and the link cannot be widened into another item, another version or a
// client-chosen URL.
//
// POST /eio/handoff/v1/Items/{itemId}
//   - ordinary local login (withContext/requireAuth); only the authenticated
//     context identifies the user,
//   - resolves exactly one authorized source: the requested virtual version when
//     given, otherwise the first usable instance negotiated on the caller's
//     behalf,
//   - negotiates a server-managed direct-play PlaybackInfo (no transcoding, no
//     live stream), freezes that source on a dedicated single-source attempt and
//     only then mints the ticket,
//   - answers 201 with the site-relative MediaPath, the virtual version ID and the
//     OpenBefore deadline.
//
// GET/HEAD /eio/handoff/v1/Media/{id}/{filename}
//   - authenticates with the ticket in the URL only; an ordinary local session or
//     a strict playback capability never authorizes this route,
//   - re-reads the live local session, its grants, the serving instance and the
//     parental decision on every request,
//   - proxies one file with Range support, activating the ticket on the first
//     readable media GET and renewing it only on confirmed transfer activity.
//
// DELETE /eio/handoff/v1/Links/{id}
//   - ordinary local login; the id is the LinkId returned by the 201, never the
//     ticket or the MediaPath handoff id,
//   - retires exactly that one link: the current in-flight response keeps its
//     lease, every later HEAD/GET answers the existing terminal error, and the
//     playback attempt and its capacity unit are reclaimed outside the store lock,
//   - 404 for unknown ids, another user's link and the same user's other login
//     session (deliberately indistinguishable), 204 for a successful revoke and
//     for a repeated revoke of a link this session already retired.
const (
	handoffIngressPrefix = "/eio/handoff/v1/"
	handoffMediaPrefix   = handoffIngressPrefix + "Media/"
	// handoffTouchInterval throttles ticket/attempt/limiter renewal during a long
	// media copy: a range read is activity, but not one renewal per buffer.
	handoffTouchInterval = 30 * time.Second
	// handoffReadBufferSize is both the pre-read that proves a media response has
	// content before the status line is written and the copy buffer.
	handoffReadBufferSize = 32 * 1024
)

// handoffFailure is one client-visible handoff error: a stable kind, an HTTP
// status and an explicit retryability. It never carries a request URL, a ticket,
// an upstream error string or an upstream credential.
type handoffFailure struct {
	Status    int
	Kind      string
	Message   string
	Retryable bool
}

func writeHandoffError(w http.ResponseWriter, failure *handoffFailure) {
	if failure == nil {
		failure = &handoffFailure{Status: http.StatusServiceUnavailable, Kind: "handoff-unavailable", Message: "playback handoff is unavailable", Retryable: true}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	payload := map[string]any{"kind": failure.Kind, "message": failure.Message}
	if failure.Retryable {
		payload["retryable"] = true
	}
	writeJSON(w, failure.Status, payload)
}

// handoffTicketError maps a ticket lifecycle error to the frozen protocol:
// 401 for a missing, wrong or retired ticket, 410 for a matched but expired one.
func handoffTicketError(err error) *handoffFailure {
	switch {
	case errors.Is(err, ErrHandoffTicketExpired):
		return &handoffFailure{Status: http.StatusGone, Kind: "handoff-ticket-expired", Message: "this playback link has expired; request a new one", Retryable: true}
	case errors.Is(err, ErrHandoffTicketBusy):
		return &handoffFailure{Status: http.StatusTooManyRequests, Kind: "handoff-concurrency", Message: "this playback link has too many parallel reads", Retryable: true}
	case errors.Is(err, ErrHandoffTicketRetired), errors.Is(err, ErrHandoffTicketInvalid):
		return &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-ticket-invalid", Message: "this playback link is invalid or has ended; request a new one"}
	default:
		return &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-ticket-invalid", Message: "this playback link is invalid or has ended; request a new one"}
	}
}

// handoffBindingError maps a playback attempt lifecycle error to the protocol.
// A finished attempt is a 410: the ticket is recognizable, the attempt behind it
// is over. Owner and authorization mismatches are 403, capacity is retryable.
func handoffBindingError(err error) *handoffFailure {
	switch {
	case errors.Is(err, ErrPlaybackIdentityTerminal), errors.Is(err, ErrPlaybackIdentityStopping):
		return &handoffFailure{Status: http.StatusGone, Kind: "handoff-ticket-expired", Message: "the playback attempt behind this link has ended; request a new one", Retryable: true}
	case errors.Is(err, ErrPlaybackIdentityOwnerMismatch), errors.Is(err, ErrPlaybackIdentityAuthIncompatible):
		return &handoffFailure{Status: http.StatusForbidden, Kind: "handoff-authorization-changed", Message: "access to this playback attempt has changed"}
	case errors.Is(err, ErrPlaybackIdentityCapacity):
		return &handoffFailure{Status: http.StatusServiceUnavailable, Kind: "handoff-capacity", Message: "playback capacity is exhausted; retry later", Retryable: true}
	case errors.Is(err, ErrPlaybackIdentityNotFound):
		return &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-ticket-invalid", Message: "this playback link is invalid or has ended; request a new one"}
	default:
		return &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-ticket-invalid", Message: "this playback link is invalid or has ended; request a new one"}
	}
}

// handoffUpstreamError maps an upstream answer/preparation failure. Preparation
// errors keep their classification but never their text: authorization drift is a
// 403, everything else is an upstream failure reported as 502.
func handoffUpstreamError(err error) *handoffFailure {
	status, ok := preparationErrorStatus(err)
	if ok {
		switch status {
		case http.StatusForbidden, http.StatusConflict, http.StatusUnauthorized:
			return &handoffFailure{Status: http.StatusForbidden, Kind: "handoff-authorization-changed", Message: "the upstream account or identity behind this link changed; request a new one"}
		}
	}
	return &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-upstream-failed", Message: "the upstream playback request failed", Retryable: true}
}

// registerPlaybackHandoffRoutes wires the frozen handoff interface. The media
// route is deliberately registered without withContext/requireAuth: its only
// credential is the ticket in the URL.
func (a *App) registerPlaybackHandoffRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /eio/handoff/v1/Items/{itemId}", a.withContext(a.requireAuth(a.handlePlaybackHandoffIssue)))
	// Go's ServeMux serves "GET ..." for HEAD as well; the handler forwards the
	// probe upstream as HEAD and never activates or renews the ticket for it.
	mux.HandleFunc("GET /eio/handoff/v1/Media/{id}/{filename}", a.handlePlaybackHandoffMedia)
	// Revoking one issued link is an ordinary authenticated write: the LinkId is
	// only a handle, and the local session (not the ticket in MediaPath) proves
	// that the caller may retire it.
	mux.HandleFunc("DELETE /eio/handoff/v1/Links/{id}", a.withContext(a.requireAuth(a.handlePlaybackHandoffRevoke)))
	// Unknown handoff paths must never fall through to the legacy fallback proxy.
	mux.HandleFunc("/eio/handoff/", func(w http.ResponseWriter, r *http.Request) {
		writeHandoffError(w, &handoffFailure{Status: http.StatusNotFound, Kind: "handoff-route-not-found", Message: "unknown handoff route"})
	})
}

// handoffIssueResponse is the frozen 201 body. MediaPath is always a site-relative
// path; the client joins it with the browser origin.
type handoffIssueResponse struct {
	MediaPath     string `json:"MediaPath"`
	MediaSourceID string `json:"MediaSourceId"`
	OpenBefore    string `json:"OpenBefore"`
	// LinkID is an independent opaque random value used only by the revoke
	// route. MediaPath and every existing field keep their previous meaning.
	LinkID string `json:"LinkId"`
}

// handoffTarget is the one physical copy an external link is allowed to play.
// Its original item/source IDs are resolved here and never taken from the client.
type handoffTarget struct {
	OriginalItemID string
	ServerID       string
	Client         *UpstreamClient
	// SourceID is the upstream media source ID. It is frozen when the caller
	// requested a virtual version and empty when the first usable instance is
	// negotiated on the caller's behalf.
	SourceID string
}

// handoffStream is the validated direct-play target behind one ticket.
type handoffStream struct {
	DeclaredItemID   string
	OriginalSourceID string
	VirtualSourceID  string
	ResourceURL      string
	Provenance       *resourceQueryProvenance
	Container        string
	Filename         string
}

// handlePlaybackHandoffIssue issues one external link for one item.
func (a *App) handlePlaybackHandoffIssue(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		writeHandoffError(w, &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-auth-required", Message: "authentication is required"})
		return
	}
	if a.IDStore == nil || a.Upstream == nil || a.ConfigStore == nil || a.PlaybackIdentities == nil || a.PlaybackHandoffs == nil {
		writeHandoffError(w, &handoffFailure{Status: http.StatusServiceUnavailable, Kind: "handoff-unavailable", Message: "playback handoff is unavailable", Retryable: true})
		return
	}
	userID := streamResourceUserID(reqCtx)
	if userID == "" {
		writeHandoffError(w, &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-auth-required", Message: "authentication is required"})
		return
	}
	// Recycle deadlines that already passed before reserving another attempt.
	a.reclaimPlaybackHandoffs()
	itemID := r.PathValue("itemId")
	requestedSource, failure := handoffRequestedSource(r)
	if failure != nil {
		writeHandoffError(w, failure)
		return
	}
	target, failure := a.resolveHandoffTarget(r, reqCtx, itemID, requestedSource)
	if failure != nil {
		writeHandoffError(w, failure)
		return
	}
	// One user and one server hold at most one pending link. A link that already
	// served media is left to the read-time limiter, which is what enforces one
	// active handoff without killing a running external player.
	for _, reclaimed := range a.PlaybackHandoffs.revokePendingForKey(userID, target.ServerID) {
		a.finalizeHandoffAttempt(reclaimed)
	}
	owner := newPlaybackIdentityOwner(userID, reqCtx.ProxyToken)
	binding, err := a.reservePlaybackCandidate(reqCtx, target.Client, owner, itemID, target.OriginalItemID, "")
	if err != nil {
		if errors.Is(err, ErrPlaybackIdentityCapacity) {
			writeHandoffError(w, &handoffFailure{Status: http.StatusServiceUnavailable, Kind: "handoff-capacity", Message: "playback capacity is exhausted; retry later", Retryable: true})
			return
		}
		writeHandoffError(w, handoffUpstreamError(err))
		return
	}
	published := false
	defer func() {
		if published {
			return
		}
		// The ticket was not handed out: fail the attempt so neither the identity
		// store nor the slot limiter keeps an orphan.
		_ = a.PlaybackIdentities.fail(binding.AttemptID, owner)
		a.PlaybackHandoffs.revokeByAttempt(binding.AttemptID)
	}()
	stream, failure := a.negotiateHandoffStream(r, reqCtx, target, binding)
	if failure != nil {
		writeHandoffError(w, failure)
		return
	}
	// Freeze the final version on the attempt before any ticket exists: later
	// media reads re-check that the attempt still names exactly this source.
	if err := a.PlaybackIdentities.setPendingSource(binding.AttemptID, owner, stream.OriginalSourceID); err != nil {
		writeHandoffError(w, handoffBindingError(err))
		return
	}
	ticket, err := a.PlaybackHandoffs.issue(playbackHandoffIssueRequest{
		Owner:          owner,
		ParentToken:    reqCtx.ProxyToken,
		UserID:         userID,
		ServerID:       target.ServerID,
		VirtualItemID:  itemID,
		OriginalItemID: target.OriginalItemID,
		SourceID:       stream.OriginalSourceID,
		DeclaredItemID: stream.DeclaredItemID,
		AttemptID:      binding.AttemptID,
		Filename:       stream.Filename,
		ResourceURL:    stream.ResourceURL,
		Provenance:     stream.Provenance,
	})
	if err != nil {
		if errors.Is(err, ErrHandoffCapacity) {
			writeHandoffError(w, &handoffFailure{Status: http.StatusServiceUnavailable, Kind: "handoff-capacity", Message: "playback link capacity is exhausted; retry later", Retryable: true})
		} else {
			writeHandoffError(w, &handoffFailure{Status: http.StatusServiceUnavailable, Kind: "handoff-unavailable", Message: "playback handoff could not be prepared", Retryable: true})
		}
		return
	}
	published = true
	mediaPath := handoffMediaPrefix + ticket.HandoffID + "/" + ticket.Filename + "?api_key=" + url.QueryEscape(ticket.Token)
	writeJSON(w, http.StatusCreated, handoffIssueResponse{
		MediaPath:     mediaPath,
		MediaSourceID: stream.VirtualSourceID,
		OpenBefore:    binding.CreatedAt.Add(playbackHandoffPendingTTL).UTC().Format(time.RFC3339),
		LinkID:        ticket.LinkID,
	})
}

// handlePlaybackHandoffRevoke retires one issued link for the local session that
// owns it. The route is an ordinary authenticated write: the LinkId is only a
// handle and the ticket in MediaPath is never accepted here.
func (a *App) handlePlaybackHandoffRevoke(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		writeHandoffError(w, &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-auth-required", Message: "authentication is required"})
		return
	}
	if a.PlaybackHandoffs == nil {
		writeHandoffError(w, &handoffFailure{Status: http.StatusServiceUnavailable, Kind: "handoff-unavailable", Message: "playback handoff is unavailable", Retryable: true})
		return
	}
	linkID := r.PathValue("id")
	if !validPlaybackHandoffID(linkID) {
		writeHandoffError(w, &handoffFailure{Status: http.StatusBadRequest, Kind: "handoff-request-invalid", Message: "the playback link id is invalid"})
		return
	}
	userID := streamResourceUserID(reqCtx)
	if userID == "" {
		writeHandoffError(w, &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-auth-required", Message: "authentication is required"})
		return
	}
	owner := newPlaybackIdentityOwner(userID, reqCtx.ProxyToken)
	reclaimed, err := a.PlaybackHandoffs.revokeOwned(linkID, owner)
	if err != nil {
		// Unknown, foreign and other-session links share one answer: the route
		// must not reveal whether another account or session holds this id.
		writeHandoffError(w, &handoffFailure{Status: http.StatusNotFound, Kind: "handoff-link-not-found", Message: "unknown playback link"})
		return
	}
	// The attempt and the capacity slot are retired outside the store lock. Both
	// calls are idempotent and run at most once per truly new revocation, so a
	// repeated DELETE finalizes nothing twice.
	if reclaimed.AttemptID != "" {
		a.finalizeHandoffAttempt(reclaimed)
	}
	if a.PlaybackLimiter != nil && reclaimed.HandoffID != "" {
		a.PlaybackLimiter.revokeHandoff(streamKey{UserID: reclaimed.UserID, ServerID: reclaimed.ServerID}, reclaimed.HandoffID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handoffRequestedSource decodes the optional version selector. No other field is
// accepted: a client-supplied URL, user ID or upstream ID must never influence
// what the server resolves.
func handoffRequestedSource(r *http.Request) (string, *handoffFailure) {
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		return "", &handoffFailure{Status: http.StatusBadRequest, Kind: "handoff-request-invalid", Message: "the request body is not valid JSON"}
	}
	if payload == nil {
		return "", nil
	}
	body, ok := asBodyMap(payload)
	if !ok {
		return "", &handoffFailure{Status: http.StatusBadRequest, Kind: "handoff-request-invalid", Message: "the request body must be a JSON object"}
	}
	for key := range body {
		if key != "MediaSourceId" {
			return "", &handoffFailure{Status: http.StatusBadRequest, Kind: "handoff-request-invalid", Message: "the request body carries an unsupported field"}
		}
	}
	raw, _ := body["MediaSourceId"].(string)
	return strings.TrimSpace(raw), nil
}

// resolveHandoffTarget picks the one physical copy the link will play. A
// requested version must belong to this item, be authorized, online and pass the
// parental policy; otherwise the first usable instance is negotiated.
func (a *App) resolveHandoffTarget(r *http.Request, reqCtx *RequestContext, itemID, requestedSource string) (handoffTarget, *handoffFailure) {
	if requestedSource != "" {
		source := a.IDStore.ResolveVirtualID(requestedSource)
		if source == nil {
			return handoffTarget{}, &handoffFailure{Status: http.StatusBadRequest, Kind: "handoff-source-unknown", Message: "the selected version is unknown"}
		}
		originalItemID, ok := a.IDStore.ResourceItem(itemID, source, "source")
		if !ok {
			return handoffTarget{}, &handoffFailure{Status: http.StatusBadRequest, Kind: "handoff-source-unknown", Message: "the selected version does not belong to this item"}
		}
		if !a.canUseAggregatedServer(reqCtx, source.ServerID) {
			return handoffTarget{}, &handoffFailure{Status: http.StatusForbidden, Kind: "handoff-source-forbidden", Message: "the selected version is not available to this account"}
		}
		client := a.Upstream.ClientByID(source.ServerID)
		if client == nil || !client.IsOnline() {
			return handoffTarget{}, &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-source-unavailable", Message: "the selected version is not available right now", Retryable: true}
		}
		if failure := a.handoffParentalFailure(r, client, originalItemID); failure != nil {
			return handoffTarget{}, failure
		}
		return handoffTarget{OriginalItemID: originalItemID, ServerID: source.ServerID, Client: client, SourceID: source.OriginalID}, nil
	}
	resolved, status := a.resolveRouteForRequest(reqCtx, itemID)
	switch status {
	case 0:
	case http.StatusNotFound:
		return handoffTarget{}, &handoffFailure{Status: http.StatusNotFound, Kind: "handoff-item-not-found", Message: "the item is unknown"}
	case http.StatusForbidden:
		return handoffTarget{}, &handoffFailure{Status: http.StatusForbidden, Kind: "handoff-source-forbidden", Message: "the item is not available to this account"}
	default:
		return handoffTarget{}, &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-source-unavailable", Message: "no version of the item is available right now", Retryable: true}
	}
	if resolved == nil || resolved.Client == nil {
		return handoffTarget{}, &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-source-unavailable", Message: "no version of the item is available right now", Retryable: true}
	}
	if failure := a.handoffParentalFailure(r, resolved.Client, resolved.OriginalID); failure != nil {
		return handoffTarget{}, failure
	}
	return handoffTarget{OriginalItemID: resolved.OriginalID, ServerID: resolved.ServerID, Client: resolved.Client}, nil
}

// handoffParentalFailure applies the per-instance parental decision. An
// unconfirmable rating fails closed with a retryable 502.
func (a *App) handoffParentalFailure(r *http.Request, client *UpstreamClient, originalItemID string) *handoffFailure {
	return handoffRatingFailure(a.checkInstanceParentalAccess(r, client, originalItemID))
}

func handoffRatingFailure(allowed, confirmed bool) *handoffFailure {
	if allowed {
		return nil
	}
	if !confirmed {
		return &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-rating-unconfirmed", Message: "the content rating could not be verified", Retryable: true}
	}
	return &handoffFailure{Status: http.StatusForbidden, Kind: "handoff-forbidden", Message: "the content is restricted by parental policy"}
}

// negotiateHandoffStream asks the fixed instance for its direct-play answer with
// server-managed parameters (no transcoding, no live stream) and validates that
// exactly one frozen source can be served as a single file.
func (a *App) negotiateHandoffStream(r *http.Request, reqCtx *RequestContext, target handoffTarget, binding playbackIdentityBinding) (handoffStream, *handoffFailure) {
	query := url.Values{}
	setQueryValue(query, "UserId", target.Client.clientUserID())
	body := map[string]any{
		"UserId":             target.Client.clientUserID(),
		"EnableTranscoding":  false,
		"AutoOpenLiveStream": false,
	}
	if target.SourceID != "" {
		body["MediaSourceId"] = target.SourceID
		setQueryValue(query, "MediaSourceId", target.SourceID)
	}
	boundCtx := *reqCtx
	boundCtx.Playback = &binding
	payload, err := target.Client.RequestJSON(r.Context(), &boundCtx, a.Identity, http.MethodPost, "/Items/"+target.OriginalItemID+"/PlaybackInfo", query, body)
	if err != nil {
		return handoffStream{}, handoffUpstreamError(err)
	}
	data, ok := payload.(map[string]any)
	if !ok {
		return handoffStream{}, &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-upstream-failed", Message: "the upstream answered an unexpected playback info payload", Retryable: true}
	}
	session := playbackStringField(data, "PlaySessionId")
	sources := asItems(map[string]any{"Items": data["MediaSources"]})
	if len(sources) == 0 {
		return handoffStream{}, &handoffFailure{Status: http.StatusUnsupportedMediaType, Kind: "handoff-source-unsupported", Message: "the upstream offered no directly playable version"}
	}
	var denied *handoffFailure
	var chosen handoffStream
	found := false
	for _, source := range sources {
		if target.SourceID != "" && playbackStringField(source, "Id") != target.SourceID {
			continue
		}
		if a.parentalSessionFor(r).restricted() {
			if failure := handoffRatingFailure(a.versionRatingAllowed(r, target.Client, target.OriginalItemID, source)); failure != nil {
				if target.SourceID != "" {
					return handoffStream{}, failure
				}
				denied = failure
				continue
			}
		}
		planned, ok := planHandoffStream(source, target.Client, target.OriginalItemID)
		if !ok {
			continue
		}
		chosen, found = planned, true
		break
	}
	if !found {
		if denied != nil {
			return handoffStream{}, denied
		}
		if target.SourceID != "" {
			// The requested version was not returned with the frozen identity, or it
			// cannot be served as a directly playable single file.
			for _, source := range sources {
				if playbackStringField(source, "Id") == target.SourceID {
					return handoffStream{}, &handoffFailure{Status: http.StatusUnsupportedMediaType, Kind: "handoff-source-unsupported", Message: "the selected version cannot be handed to an external player"}
				}
			}
			return handoffStream{}, &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-source-mismatch", Message: "the upstream playback info did not contain the selected version", Retryable: true}
		}
		return handoffStream{}, &handoffFailure{Status: http.StatusUnsupportedMediaType, Kind: "handoff-source-unsupported", Message: "no version of this item can be handed to an external player"}
	}
	if chosen.OriginalSourceID != "" {
		a.IDStore.registerVersion(target.ServerID, target.OriginalItemID, mediaSourceVersion{sourceID: chosen.OriginalSourceID, itemID: chosen.DeclaredItemID}, nil)
	}
	chosen.VirtualSourceID = a.IDStore.GetOrCreateVirtualID(chosen.OriginalSourceID, target.ServerID)
	if chosen.VirtualSourceID == "" {
		return handoffStream{}, &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-upstream-failed", Message: "the upstream media source could not be identified", Retryable: true}
	}
	if session != "" {
		if _, err := a.PlaybackIdentities.bindAlias(binding.AttemptID, binding.Owner, session); err != nil {
			return handoffStream{}, handoffBindingError(err)
		}
	}
	return chosen, nil
}

// planHandoffStream validates one upstream MediaSource into a directly playable
// single file. A DirectStreamUrl is preferred and must pass the existing
// direct-stream planner; a real Emby that only advertises SupportsDirectPlay gets
// the canonical static file path, validated by the same layer. Live, HLS/DASH and
// transcode-only sources are unsupported instead of being handed over blindly.
func planHandoffStream(source map[string]any, client *UpstreamClient, originalItemID string) (handoffStream, bool) {
	if source == nil || client == nil || originalItemID == "" {
		return handoffStream{}, false
	}
	if playbackBoolField(source, "IsLiveStream") || playbackStringField(source, "LiveStreamId") != "" {
		return handoffStream{}, false
	}
	switch strings.ToLower(playbackStringField(source, "Protocol")) {
	case "hls", "dash":
		return handoffStream{}, false
	}
	originalSourceID := playbackStringField(source, "Id")
	if originalSourceID == "" {
		return handoffStream{}, false
	}
	container := handoffSourceContainer(source)
	if !handoffContainerPlayable(container) {
		return handoffStream{}, false
	}
	var plan playbackDirectStream
	if directURL := playbackStringField(source, "DirectStreamUrl"); directURL != "" {
		plan = planPlaybackDirectStream(source, directURL, client, originalItemID, mediaSourceVersionOf(source))
	} else if playbackBoolField(source, "SupportsDirectPlay") {
		staticPath := "/Videos/" + originalItemID + "/stream." + container +
			"?Static=true&MediaSourceId=" + url.QueryEscape(originalSourceID)
		plan = planPlaybackDirectStream(source, staticPath, client, originalItemID, mediaSourceVersionOf(source))
	} else {
		// Direct stream through the transcoder is not a single-file handoff.
		return handoffStream{}, false
	}
	if plan.resourceURL == "" {
		return handoffStream{}, false
	}
	return handoffStream{
		OriginalSourceID: originalSourceID,
		DeclaredItemID:   playbackStringField(source, "ItemId"),
		ResourceURL:      plan.resourceURL,
		Provenance:       plan.provenance,
		Container:        container,
		Filename:         "video." + container,
	}, true
}

// handoffSourceContainer derives the client-visible file extension from the
// declared container and, if absent, from a URL-like Path. An empty or
// non-playable container is unsupported: the extension is part of the frozen URL
// shape, so it is never guessed.
func handoffSourceContainer(source map[string]any) string {
	for _, part := range strings.Split(playbackStringField(source, "Container"), ",") {
		if container := sanitizeStreamExtension(part); container != "" {
			return container
		}
	}
	for _, key := range []string{"DirectStreamUrl", "Path"} {
		raw := playbackStringField(source, key)
		if raw == "" {
			continue
		}
		if cut := strings.IndexAny(raw, "?#"); cut >= 0 {
			raw = raw[:cut]
		}
		if container := sanitizeStreamExtension(strings.TrimPrefix(path.Ext(raw), ".")); container != "" {
			return container
		}
	}
	return ""
}

// handoffContainerPlayable rejects containers an external player cannot receive as
// one static file: manifests of every protocol and the raw HLS fragment type.
func handoffContainerPlayable(container string) bool {
	switch container {
	case "", "m3u8", "mpd", "hls", "dash", "m4s", "strm":
		return false
	default:
		return true
	}
}

func playbackBoolField(m map[string]any, key string) bool {
	value, _ := m[key].(bool)
	return value
}

// handlePlaybackHandoffMedia serves one handed-over file. It authenticates with
// the URL ticket only; ordinary local sessions and strict playback capabilities
// are not accepted here.
func (a *App) handlePlaybackHandoffMedia(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if a.PlaybackHandoffs == nil || a.PlaybackIdentities == nil || a.Auth == nil || a.Upstream == nil {
		writeHandoffError(w, &handoffFailure{Status: http.StatusServiceUnavailable, Kind: "handoff-unavailable", Message: "playback handoff is unavailable", Retryable: true})
		return
	}
	handoffID, filename := r.PathValue("id"), r.PathValue("filename")
	if !validPlaybackHandoffID(handoffID) || !validPlaybackHandoffFilename(filename) {
		writeHandoffError(w, &handoffFailure{Status: http.StatusNotFound, Kind: "handoff-route-not-found", Message: "unknown handoff route"})
		return
	}
	token, failure := playbackHandoffTicketFromQuery(r.URL.Query())
	if failure != nil {
		writeHandoffError(w, failure)
		return
	}
	entry, err := a.PlaybackHandoffs.lookup(handoffID, filename, token)
	if err != nil {
		if errors.Is(err, ErrHandoffTicketExpired) {
			a.finalizeHandoffAttempt(playbackHandoffReclaimed{AttemptID: entry.attemptID, Owner: entry.owner})
		}
		writeHandoffError(w, handoffTicketError(err))
		return
	}
	// Re-read the live local session behind the ticket on every request: a revoked
	// token, a disabled account or a narrowed grant applies immediately.
	proxyUser := a.validateStrictParentSession(entry.parentToken)
	if proxyUser == nil {
		status := http.StatusUnauthorized
		if a.Auth.ValidateToken(entry.parentToken) != nil {
			status = http.StatusForbidden
		}
		writeHandoffError(w, &handoffFailure{Status: status, Kind: "handoff-session-invalid", Message: "the session that created this link is no longer valid"})
		return
	}
	reqCtx := a.newStrictPlaybackContext(r, proxyUser, entry.parentToken, token)
	r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, reqCtx))
	userID := streamResourceUserID(reqCtx)
	if userID == "" || userID != entry.userID {
		writeHandoffError(w, &handoffFailure{Status: http.StatusForbidden, Kind: "handoff-forbidden", Message: "this playback link does not belong to this account"})
		return
	}
	if !a.canUseAggregatedServer(reqCtx, entry.serverID) {
		writeHandoffError(w, &handoffFailure{Status: http.StatusForbidden, Kind: "handoff-source-forbidden", Message: "the source of this playback link is no longer available to this account"})
		return
	}
	client := a.Upstream.ClientByID(entry.serverID)
	if client == nil || !client.IsOnline() {
		writeHandoffError(w, &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-source-unavailable", Message: "the source of this playback link is offline", Retryable: true})
		return
	}
	owner := newPlaybackIdentityOwner(userID, entry.parentToken)
	if r.Method == http.MethodHead {
		a.serveHandoffProbe(w, r, reqCtx, client, owner, entry, token)
		return
	}
	a.serveHandoffRead(w, r, reqCtx, client, owner, entry, token)
}

// serveHandoffProbe answers HEAD from the upstream's own HEAD answer. It reads the
// frozen attempt but never activates, renews or reserves anything.
func (a *App) serveHandoffProbe(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext, client *UpstreamClient, owner playbackIdentityOwner, entry playbackHandoffEntry, token string) {
	if !a.PlaybackHandoffs.allowProbe(entry.handoffID) {
		writeHandoffError(w, &handoffFailure{Status: http.StatusTooManyRequests, Kind: "handoff-probe-rate", Message: "too many probe requests for this playback link", Retryable: true})
		return
	}
	binding, err := a.PlaybackIdentities.resolve(entry.attemptID, owner)
	if err != nil {
		writeHandoffError(w, handoffBindingError(err))
		return
	}
	if failure := a.validateHandoffBinding(r, reqCtx, client, entry, binding); failure != nil {
		writeHandoffError(w, failure)
		return
	}
	boundCtx := *reqCtx
	boundCtx.Playback = &binding
	boundCtx.ResourceQueryProvenance = entry.provenance.withKnownPrivate(entry.parentToken, token)
	resp, failure := a.fetchHandoffResource(r, client, &boundCtx, entry)
	if failure != nil {
		writeHandoffError(w, failure)
		return
	}
	defer resp.Body.Close()
	if failure := handoffResponseGate(resp, entry.resourceURL); failure != nil {
		writeHandoffError(w, failure)
		return
	}
	copyStreamResponseHeaders(w, resp)
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(resp.StatusCode)
}

// serveHandoffRead proxies one media GET with Range support. Capacity is claimed
// before the upstream is opened; the ticket is activated only after readable media
// content was proven, so a failed attempt never leaves an active handoff behind.
func (a *App) serveHandoffRead(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext, client *UpstreamClient, owner playbackIdentityOwner, entry playbackHandoffEntry, token string) {
	maxConcurrent := a.handoffMaxConcurrent(reqCtx, entry.serverID)
	var slotLease *handoffReadLease
	if maxConcurrent > 0 {
		lease, ok := a.PlaybackLimiter.beginHandoffRead(streamKey{UserID: streamResourceUserID(reqCtx), ServerID: entry.serverID}, entry.handoffID, maxConcurrent)
		if !ok {
			writeHandoffError(w, &handoffFailure{Status: http.StatusTooManyRequests, Kind: "handoff-capacity", Message: "the concurrent playback limit of this server is reached", Retryable: true})
			return
		}
		slotLease = lease
		defer slotLease.Release()
	}
	ticketLease, err := a.PlaybackHandoffs.lease(entry.handoffID, entry.filename, token)
	if err != nil {
		writeHandoffError(w, handoffTicketError(err))
		return
	}
	defer ticketLease.Release()
	bindingLease, err := a.PlaybackIdentities.lease(entry.attemptID, owner)
	if err != nil {
		writeHandoffError(w, handoffBindingError(err))
		return
	}
	defer bindingLease.Release()
	binding := bindingLease.Binding()
	if failure := a.validateHandoffBinding(r, reqCtx, client, entry, binding); failure != nil {
		writeHandoffError(w, failure)
		return
	}
	boundCtx := *reqCtx
	boundCtx.Playback = &binding
	boundCtx.ResourceQueryProvenance = entry.provenance.withKnownPrivate(entry.parentToken, token)
	resp, failure := a.fetchHandoffResource(r, client, &boundCtx, entry)
	if failure != nil {
		writeHandoffError(w, failure)
		return
	}
	defer resp.Body.Close()
	if failure := handoffResponseGate(resp, entry.resourceURL); failure != nil {
		writeHandoffError(w, failure)
		return
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		// A range miss is a valid player probe, not a playing handoff: forward it
		// without activating the ticket or confirming the slot.
		copyStreamResponseHeaders(w, resp)
		w.Header().Set("Cache-Control", "private, no-store")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	// Prove the media answer has content before the status line is written, so an
	// empty response or a failed first read cannot leave an active handoff.
	buffer := make([]byte, handoffReadBufferSize)
	read, readErr := readHandoffPrefix(resp.Body, buffer)
	if read == 0 {
		if readErr != nil {
			writeHandoffError(w, &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-stream-failed", Message: "the upstream media answer had no content", Retryable: true})
			return
		}
	}
	// The first readable media GET activates the ticket and its attempt, and only
	// now confirms the capacity unit.
	if err := ticketLease.Activate(); err != nil {
		writeHandoffError(w, handoffTicketError(err))
		return
	}
	if _, err := a.PlaybackIdentities.activate(entry.attemptID, owner, ""); err != nil {
		// The ticket was just activated but the attempt could not be: without this
		// compensation the activated ticket would sit on a failed attempt and keep
		// serving bytes (review 04/P3-7). Revoke it for this attempt and finalize
		// the derived state before answering.
		a.PlaybackHandoffs.revokeByAttempt(entry.attemptID)
		a.finalizeHandoffAttempt(playbackHandoffReclaimed{AttemptID: entry.attemptID, Owner: owner})
		writeHandoffError(w, handoffBindingError(err))
		return
	}
	if slotLease != nil {
		slotLease.Confirm()
	}
	lastTouch := time.Now()
	copyStreamResponseHeaders(w, resp)
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(resp.StatusCode)
	// The shared copy entry writes the prefetched prefix and the rest of the body
	// with the same rules as every other media exit: n>0 is written before the
	// same read's error, a trusted short body is truncation and a canceled client
	// is attributed first. Its activity hook is the only place the ticket, the
	// binding lease and the capacity unit are renewed, at the existing interval;
	// the copy layer never synthesizes a playback event or a lease change.
	result := copyStreamBody(w, streamCopyRequest{
		Ctx:         r.Context(),
		Body:        resp.Body,
		Prefix:      buffer[:read],
		PrefixErr:   readErr,
		ExpectedLen: streamCopyExpectedLength(resp),
		Activity: func() {
			if time.Since(lastTouch) < handoffTouchInterval {
				return
			}
			ticketLease.Touch()
			_, _ = a.PlaybackIdentities.touch(entry.attemptID, owner)
			if slotLease != nil {
				slotLease.Touch()
			}
			lastTouch = time.Now()
		},
	})
	a.logStreamCopy(r, "handoff-read", result)
}

// validateHandoffBinding re-checks the frozen source, the live parental decision
// and the current upstream identity/authorization generation for one read.
func (a *App) validateHandoffBinding(r *http.Request, reqCtx *RequestContext, client *UpstreamClient, entry playbackHandoffEntry, binding playbackIdentityBinding) *handoffFailure {
	if binding.ServerID != entry.serverID || binding.VirtualItemID != entry.virtualItemID || binding.SourceID != entry.sourceID {
		return &handoffFailure{Status: http.StatusUnauthorized, Kind: "handoff-ticket-invalid", Message: "this playback link is invalid or has ended; request a new one"}
	}
	originalItemID, ok := a.originalItemForBinding(binding)
	if !ok || originalItemID != entry.originalItemID {
		return &handoffFailure{Status: http.StatusForbidden, Kind: "handoff-authorization-changed", Message: "the source of this playback link has changed"}
	}
	if failure := a.handoffParentalFailure(r, client, originalItemID); failure != nil {
		return failure
	}
	if a.parentalSessionFor(r).restricted() {
		version := mediaSourceVersion{sourceID: entry.sourceID, itemID: entry.declaredItemID}
		if failure := handoffRatingFailure(a.checkVersionOwner(r, client, originalItemID, version)); failure != nil {
			return failure
		}
		if id := versionResourceItem(client, originalItemID, entry.resourceURL); id != "" {
			if failure := a.handoffParentalFailure(r, client, id); failure != nil {
				return failure
			}
		}
	}
	boundCtx := *reqCtx
	boundCtx.Playback = &binding
	if err := client.validatePlaybackAuth(&boundCtx, client.authSnapshot()); err != nil {
		return &handoffFailure{Status: http.StatusForbidden, Kind: "handoff-authorization-changed", Message: "the upstream account or identity behind this link changed; request a new one"}
	}
	return nil
}

// fetchHandoffResource fetches the stored upstream target. The request carries the
// pinned identity/auth snapshot and the stored resource provenance; the absolute
// ticket deadline bounds the fetch (and therefore any long body read).
func (a *App) fetchHandoffResource(r *http.Request, client *UpstreamClient, boundCtx *RequestContext, entry playbackHandoffEntry) (*http.Response, *handoffFailure) {
	deadline := entry.createdAt.Add(playbackHandoffAbsoluteTTL)
	if !time.Now().Before(deadline) {
		return nil, &handoffFailure{Status: http.StatusGone, Kind: "handoff-ticket-expired", Message: "this playback link has expired; request a new one", Retryable: true}
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	resp, err := a.fetchResourceFollowingRedirects(r.WithContext(context.WithValue(ctx, requestContextKey{}, boundCtx)), client, entry.resourceURL)
	if err != nil {
		cancel()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-stream-failed", Message: "the upstream media request did not complete", Retryable: true}
		}
		return nil, handoffUpstreamError(err)
	}
	// The absolute deadline must also bound the streaming copy: closing the body
	// releases the fetch context (and its timer) once the caller is done.
	resp.Body = &handoffCancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// handoffCancelBody releases the fetch context when the response body is closed.
type handoffCancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *handoffCancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// handoffResponseGate rejects answers that are not one file: unresolved redirects,
// manifests, JSON/HTML documents and upstream failures. application/octet-stream
// is accepted because a verified file source may legitimately answer it.
func handoffResponseGate(resp *http.Response, resourceURL string) *handoffFailure {
	if resp == nil {
		return &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-stream-failed", Message: "the upstream media request failed", Retryable: true}
	}
	if isRedirectStatus(resp.StatusCode) {
		return &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-stream-redirected", Message: "the upstream media answer is an unresolved redirect"}
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
	default:
		return &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-stream-failed", Message: "the upstream did not return media", Retryable: true}
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return nil
	}
	contentType := resp.Header.Get("Content-Type")
	if isPlaylistResponse(contentType, resourceURL) {
		return &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-stream-manifest", Message: "the upstream answered with a manifest instead of a file"}
	}
	if isJSONContentType(contentType) || looksLikeHTMLDocument(nil, contentType) {
		return &handoffFailure{Status: http.StatusBadGateway, Kind: "handoff-stream-not-media", Message: "the upstream answered with a non-media document"}
	}
	return nil
}

// readHandoffPrefix reads at most len(buffer) bytes and reports a success when any
// byte arrived, so a short file is not mistaken for an empty answer.
func readHandoffPrefix(body io.Reader, buffer []byte) (int, error) {
	read, err := io.ReadFull(body, buffer)
	if read > 0 && (err == nil || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)) {
		return read, nil
	}
	return read, err
}

// handoffMaxConcurrent returns the server's concurrent-playback limit for the
// requesting account, or 0 for the documented exemptions (admins, no limit).
func (a *App) handoffMaxConcurrent(reqCtx *RequestContext, serverID string) int {
	if reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.ProxyUser.Role == "admin" || a.PlaybackLimiter == nil || a.ConfigStore == nil {
		return 0
	}
	for _, upstream := range a.ConfigStore.Snapshot().Upstream {
		if upstream.ID == serverID {
			return upstream.MaxConcurrent
		}
	}
	return 0
}

// finalizeHandoffAttempt fails the PlaybackInfo attempt behind a recycled ticket
// and drops its derived state. Every step is idempotent.
func (a *App) finalizeHandoffAttempt(reclaimed playbackHandoffReclaimed) {
	if reclaimed.AttemptID == "" {
		return
	}
	if a.PlaybackIdentities != nil {
		_ = a.PlaybackIdentities.fail(reclaimed.AttemptID, reclaimed.Owner)
	}
	if a.PlaybackCapabilities != nil {
		a.PlaybackCapabilities.revokeByAttempt(reclaimed.AttemptID)
	}
	if a.StreamResources != nil {
		a.StreamResources.removeAttempt(reclaimed.AttemptID)
	}
}

// reclaimPlaybackHandoffs expires tickets and fails their attempts. It is called
// from the App's existing stream-state ticker.
func (a *App) reclaimPlaybackHandoffs() int {
	if a.PlaybackHandoffs == nil {
		return 0
	}
	reclaimed := a.PlaybackHandoffs.cleanup()
	for _, item := range reclaimed {
		a.finalizeHandoffAttempt(item)
	}
	return len(reclaimed)
}
