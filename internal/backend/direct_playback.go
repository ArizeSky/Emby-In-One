package backend

import (
	"net/http"
	"net/url"
	"strings"
)

const (
	playbackModeProxy  = "proxy"
	playbackModeDirect = "direct"
)

// directPlaybackEligible reports whether a media stream request has already
// passed every authorization check and may be answered with a 302 to the real
// upstream. Only the video media route qualifies; the built-in web player,
// restricted users and ungranted users always stay proxied.
func (a *App) directPlaybackEligible(r *http.Request, client *UpstreamClient, route streamRoute, media bool) bool {
	if a == nil || client == nil || route.pathPrefix != videoStreamRoute.pathPrefix || !media {
		return false
	}
	if a.streamPlaybackMode(client) != playbackModeDirect {
		return false
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.Playback != nil {
		return false
	}
	if maxR, blockUnrated := a.parentalPolicyFor(r); maxR > 0 || blockUnrated {
		return false
	}
	return a.directPlaybackGranted(reqCtx)
}

// streamDirectRedirectEffective reports whether a safe external upstream
// redirect may be handed to the player under the directRedirect switch.
func (a *App) streamDirectRedirectEffective(r *http.Request, client *UpstreamClient) bool {
	if client == nil || !client.Config.DirectRedirect {
		return false
	}
	if maxR, blockUnrated := a.parentalPolicyFor(r); maxR > 0 || blockUnrated {
		return false
	}
	reqCtx := requestContextFrom(r.Context())
	return reqCtx == nil || reqCtx.Playback == nil
}

// serveDirectPlayback answers a direct-mode stream request with a 302 to the
// upstream URL built by the regular BuildURL rules.
func (a *App) serveDirectPlayback(w http.ResponseWriter, r *http.Request, client *UpstreamClient, upstreamPath string, query url.Values, virtualItemID string) {
	target, err := client.BuildURL(upstreamPath, query, true, requestContextFrom(r.Context()))
	if err != nil {
		if !writePreparationError(w, err) {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to prepare upstream stream URL"})
		}
		return
	}
	a.writeDirectPlaybackRedirect(w, r, client, virtualItemID, target)
}

func (a *App) writeDirectPlaybackRedirect(w http.ResponseWriter, r *http.Request, client *UpstreamClient, virtualItemID, target string) {
	if a.Logger != nil {
		a.Logger.Infof("direct_playback trace=%s item=%s server=%s method=%s",
			playbackTraceID(r), virtualItemID, client.ID, r.Method)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusFound)
}

// directResourceTarget builds the upstream URL a direct 302 carries for a
// bound eio-resource URL. It reports false when the resource URL is outside the
// upstream's configured origins; such resources keep going through the proxy.
func directResourceTarget(client *UpstreamClient, rawURL string, reqCtx *RequestContext) (string, bool, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed == nil || parsed.Host == "" || parsed.User != nil {
		return "", false, nil
	}
	if client.classifyOutboundTarget(parsed) != outboundTargetTrusted {
		return "", false, nil
	}
	segments := strings.Split(parsed.EscapedPath(), "/")
	if len(segments) < 2 || segments[0] != "" {
		return "", false, nil
	}
	path := strings.Join(stripDirectStreamBasePath(segments, client), "/")
	if !strings.HasPrefix(strings.ToLower(path), "/videos/") {
		return "", false, nil
	}
	target, err := client.BuildURL(path, parsed.Query(), true, reqCtx)
	if err != nil {
		return "", true, err
	}
	return target, target != "", nil
}

// isMediaResourceURL reports whether a bound resource URL addresses media
// rather than a subtitle or attachment side resource.
func isMediaResourceURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed == nil {
		return false
	}
	lower := strings.ToLower(parsed.Path)
	return !strings.Contains(lower, "/subtitles/") && !strings.Contains(lower, "/attachments/") &&
		!strings.Contains(lower, "/images/")
}
