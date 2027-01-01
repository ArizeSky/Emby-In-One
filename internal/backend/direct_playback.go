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

func isSubtitleStreamRest(rest string) bool {
	lower := "/" + strings.ToLower(rest)
	return strings.Contains(lower, "/subtitles/") && !strings.Contains(lower, "/attachments/") && !strings.Contains(lower, "/images/")
}

func isDirectStreamRest(rest string) bool {
	return isMediaStreamRest(rest) || isSubtitleStreamRest(rest)
}

func isSubtitleResourceURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	return err == nil && isSubtitleStreamRest(parsed.Path)
}

func isDirectResourceURL(rawURL string) bool {
	return isMediaResourceURL(rawURL) || isSubtitleResourceURL(rawURL)
}

func (a *App) directPlaybackEligible(r *http.Request, client *UpstreamClient, route streamRoute, qualifying bool) bool {
	return qualifying && (route.pathPrefix == videoStreamRoute.pathPrefix || route.pathPrefix == audioStreamRoute.pathPrefix) && a.directPlaybackAllowed(r, client)
}

// All redirects carrying the shared upstream token require the same grant.
func (a *App) directPlaybackAllowed(r *http.Request, client *UpstreamClient) bool {
	if a == nil || r == nil || client == nil {
		return false
	}
	if a.streamPlaybackMode(client) != playbackModeDirect {
		return false
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.Playback != nil {
		return false
	}
	if maxR, blockUnrated := a.parentalPolicyFor(r); maxR != 0 || blockUnrated {
		return false
	}
	return a.directPlaybackGranted(reqCtx)
}

// streamDirectRedirectEffective reports whether a safe external upstream
// redirect may be handed to the player under the proxy-mode directRedirect switch.
func (a *App) streamDirectRedirectEffective(r *http.Request, client *UpstreamClient) bool {
	if client == nil || !client.Config.DirectRedirect || a.streamPlaybackMode(client) != playbackModeProxy {
		return false
	}
	if maxR, blockUnrated := a.parentalPolicyFor(r); maxR > 0 || blockUnrated {
		return false
	}
	reqCtx := requestContextFrom(r.Context())
	return reqCtx == nil || reqCtx.Playback == nil
}

func directRedirectTargetSafe(r *http.Request, client *UpstreamClient, target string) bool {
	if client == nil || target == "" {
		return false
	}
	parsed, err := url.Parse(target)
	if err != nil || parsed == nil || parsed.Host == "" || parsed.User != nil {
		return false
	}
	if client.classifyOutboundTarget(parsed) != outboundTargetTrusted {
		return false
	}
	return r == nil || !clientResourceBounces(r.Host, parsed)
}

// serveDirectPlayback answers a direct-mode stream request with a 302 to the
// upstream URL built by the regular BuildURL rules. Returns false when the
// target fails final safety checks so the caller can fall back to proxying.
func (a *App) serveDirectPlayback(w http.ResponseWriter, r *http.Request, client *UpstreamClient, upstreamPath string, query url.Values, virtualItemID string, activity func()) bool {
	target, err := client.BuildURL(upstreamPath, query, true, requestContextFrom(r.Context()))
	if err != nil {
		if !writePreparationError(w, err) {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to prepare upstream stream URL"})
		}
		return true
	}
	if !directRedirectTargetSafe(r, client, target) {
		return false
	}
	a.writeDirectRedirect(w, r, "direct_playback", client, virtualItemID, target)
	if activity != nil {
		activity()
	}
	return true
}

func (a *App) writeDirectRedirect(w http.ResponseWriter, r *http.Request, kind string, client *UpstreamClient, virtualItemID, target string) {
	if a.Logger != nil {
		a.Logger.Infof("%s trace=%s item=%s server=%s method=%s", kind,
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
	lower := strings.ToLower(path)
	if !strings.HasPrefix(lower, "/videos/") && !strings.HasPrefix(lower, "/audio/") {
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

func (a *App) directImageEligible(r *http.Request, client *UpstreamClient) bool {
	return a.directPlaybackAllowed(r, client) && client.Config.DirectImages
}

func (a *App) serveDirectImage(w http.ResponseWriter, r *http.Request, client *UpstreamClient, itemID, imagePath string, imageQuery url.Values) bool {
	target, err := client.BuildURL(imagePath, imageQuery, true, requestContextFrom(r.Context()))
	if err != nil {
		return writePreparationError(w, err)
	}
	if !directRedirectTargetSafe(r, client, target) {
		return false
	}
	a.writeDirectRedirect(w, r, "direct_image", client, itemID, target)
	return true
}
