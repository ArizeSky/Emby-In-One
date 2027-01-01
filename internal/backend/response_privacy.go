// response_privacy.go is the single place the scattered user-state privacy
// decisions get made: which responses must strip the shared upstream account's
// watch state, and how the local per-user view replaces it. The UserData
// rebuild itself lives in userdata_overlay.go.
package backend

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// privacyMode reports what a JSON response written to the requesting audience
// must do with the shared upstream watch state before it is served.
//
// privacyPassThrough — admins and anonymous callers: the shared upstream
// account's own state is the view this audience legitimately sees, unchanged
// from the pre-privacy behaviour.
//
// privacyLocal — non-admin proxy users: the server answers with that single
// user's own record; no field of the shared account's watch state may survive.
// A nil WatchStore (multi-user disabled, admin console) is not a skip for this
// audience: the clean default is still emitted instead of the shared state.
type privacyMode int

const (
	privacyPassThrough privacyMode = iota
	privacyLocal
)

// responsePrivacyMode resolves the privacy mode once per request.
func (a *App) responsePrivacyMode(r *http.Request) privacyMode {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.ProxyUser.Role == "admin" {
		return privacyPassThrough
	}
	return privacyLocal
}

// isUserRestricted reports whether the request must be answered from a single
// user's own view rather than the shared upstream account's (any non-admin
// proxy user, with or without a backing local account).
func isUserRestricted(r *http.Request) bool {
	reqCtx := requestContextFrom(r.Context())
	return reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin"
}

// localWatchReadError distinguishes "the WatchStore could not be read" from
// "there is no record": a caller that silently continues on a failed read would
// ship the shared upstream state, which is exactly what the privacy layer must
// never do. A caller answers 502 — the same code the proxy already uses for
// upstream-backed responses it cannot verify.
type localWatchReadError struct{ cause error }

func (e *localWatchReadError) Error() string {
	if e.cause == nil {
		return "local user-state store read failed"
	}
	return "local user-state store read failed: " + e.cause.Error()
}

func (e *localWatchReadError) Unwrap() error { return e.cause }

// asLocalWatchReadError extracts a local-read failure from an error chain.
func asLocalWatchReadError(err error) (*localWatchReadError, bool) {
	var read *localWatchReadError
	if errors.As(err, &read) {
		return read, true
	}
	return nil, false
}

// writeLocalWatchReadError answers 502 with a message that names the cause
// without repeating any URL or token.
func (a *App) writeLocalWatchReadError(w http.ResponseWriter, err error) {
	if a.Logger != nil {
		a.Logger.Warnf("local user-state read failed: %s", redactURLInError(err))
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Local user state is unavailable"})
}

// redactedMediaSourcePath is the value a restricted MediaSource keeps in its
// required Path field after the upstream address has been withheld. Some
// clients model Path as a non-null string even though they negotiate playback
// through PlaybackInfo; omitting the key makes their response decoder reject
// the whole item. An empty string preserves that wire contract without naming
// an upstream filesystem path or offering an address the client could fetch.
const redactedMediaSourcePath = ""

// redactMediaSourcePath replaces one MediaSource's upstream address while
// keeping the key present for clients that require it. A nil source is left
// alone so malformed upstream entries cannot panic the response cleanup.
func redactMediaSourcePath(source map[string]any) {
	if source == nil {
		return
	}
	delete(source, "Path")
	source["Path"] = redactedMediaSourcePath
}

// restrictedMediaSourceFields are the MediaSource delivery URLs a restricted
// viewer's detail/list payloads must not carry. Playback that genuinely needs a
// source issues its own PlaybackInfo request, which answers with locally routed
// URLs; removing these keys keeps the item's Container, Ids and stream list
// intact without dropping the whole block. Path is handled separately by
// redactMediaSourcePath because its key must remain present.
var restrictedMediaSourceFields = []string{"DirectStreamUrl", "TranscodingUrl"}

// restrictedMediaStreamFields are the MediaStreams keys a restricted viewer must
// not receive: an external track's Path is a file on the upstream node.
var restrictedMediaStreamFields = []string{"Path"}

// scrubRestrictedMediaSource removes the restricted keys from one MediaSource
// and from each of its MediaStreams. Only identified detail sources go through
// subtitle rewriting. An unidentified source or an empty localItemID therefore
// drops every DeliveryUrl, even when it matches a local route's shape.
func scrubRestrictedMediaSource(source map[string]any, localItemID string) {
	if source == nil {
		return
	}
	if itemID(source) == "" {
		localItemID = ""
	}
	for _, key := range restrictedMediaSourceFields {
		delete(source, key)
	}
	redactMediaSourcePath(source)
	for _, stream := range asItems(map[string]any{"Items": source["MediaStreams"]}) {
		for _, key := range restrictedMediaStreamFields {
			delete(stream, key)
		}
		if raw, ok := stream["DeliveryUrl"].(string); !ok || !isLocalPlaybackURL(raw, localItemID) {
			delete(stream, "DeliveryUrl")
		}
	}
}

// privacyDetailMediaSources strips the restricted MediaSource fields a detail
// response would otherwise leak to a non-admin viewer, handing back the same
// list so callers do not have to restructure their payloads. Admins and
// anonymous callers keep the shape they already had.
func privacyDetailMediaSources(r *http.Request, sources []map[string]any, virtualItemID string) []map[string]any {
	if !isUserRestricted(r) {
		return sources
	}
	for _, source := range sources {
		scrubRestrictedMediaSource(source, virtualItemID)
	}
	return sources
}

// privacyDetailItem applies the detail media privacy rules to a whole item DTO:
// its own upstream Path and every MediaSource it carries. Single-copy and
// multi-copy detail responses share this rule so switching between one and
// several versions never changes what a restricted viewer receives.
func privacyDetailItem(r *http.Request, item map[string]any, virtualItemID string) {
	if item == nil || !isUserRestricted(r) {
		return
	}
	delete(item, "Path")
	for _, source := range asItems(map[string]any{"Items": item["MediaSources"]}) {
		scrubRestrictedMediaSource(source, virtualItemID)
	}
}

// privacyListItemMedia is the list form for item DTOs whose subtitle addresses
// were never rewritten to local routes (Resume enrichment): the item Path, the
// MediaSource paths/URLs and every stream DeliveryUrl are removed, while IDs,
// Container and track metadata stay. Playback negotiates its own controlled
// URLs through PlaybackInfo.
func privacyListItemMedia(r *http.Request, items []map[string]any) {
	if !isUserRestricted(r) {
		return
	}
	for _, item := range items {
		if item == nil {
			continue
		}
		delete(item, "Path")
		for _, source := range asItems(map[string]any{"Items": item["MediaSources"]}) {
			scrubRestrictedMediaSource(source, "")
		}
	}
}

// lastPlayedUTC converts the WatchStore's millisecond stamp into a UTC time.
// A zero stamp stays the null time, which the formatter leaves out — the
// "never played" case has no date to express.
func lastPlayedUTC(millis int64) time.Time {
	if millis <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(millis).UTC()
}

// embyDateTimeLayout is the DateTime form Emby serialises: ISO with a
// fixed-width fraction and a Z offset.
const embyDateTimeLayout = "2006-01-02T15:04:05.0000000Z07:00"

// privacyPlaybackMediaSources differs deliberately from detail privacy: playback
// needs the rewritten local URLs, but never an upstream file path or an URL that
// failed rewriting. A URL is retained only within this item's proxy stream routes.
func privacyPlaybackMediaSources(r *http.Request, sources []map[string]any, virtualItemID string) []map[string]any {
	if !isUserRestricted(r) {
		return sources
	}
	for _, source := range sources {
		redactMediaSourcePath(source)
		for _, key := range []string{"DirectStreamUrl", "TranscodingUrl"} {
			if raw, ok := source[key].(string); !ok || !isLocalPlaybackURL(raw, virtualItemID) {
				delete(source, key)
			}
		}
		for _, stream := range asItems(map[string]any{"Items": source["MediaStreams"]}) {
			for _, key := range restrictedMediaStreamFields {
				delete(stream, key)
			}
			if raw, ok := stream["DeliveryUrl"].(string); !ok || !isLocalPlaybackURL(raw, virtualItemID) {
				delete(stream, "DeliveryUrl")
			}
		}
	}
	return sources
}

func isLocalPlaybackURL(raw, virtualItemID string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || virtualItemID == "" || parsed.IsAbs() || parsed.Host != "" || parsed.User != nil || parsed.Fragment != "" || strings.ContainsAny(parsed.Path, "\\") {
		return false
	}
	if !strings.HasPrefix(parsed.Path, "/Videos/"+virtualItemID+"/") && !strings.HasPrefix(parsed.Path, "/Audio/"+virtualItemID+"/") {
		return false
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}
