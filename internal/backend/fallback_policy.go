package backend

import (
	"net/http"
	"regexp"
	"strings"
)

// userFallbackAllowed is the default-deny policy for a non-admin user reaching
// the generic fallback proxy. The fallback forwards with the shared upstream
// account's token, so a user must only be able to reach the read and playback
// compatibility endpoints Emby clients need, never an upstream management API
// that has no dedicated handler in this proxy.
//
// Matching is case-insensitive, ignores the /emby compatibility prefix, a
// trailing slash and any query/fragment text, and refuses path traversal or
// repeated separators before consulting the allow table.
func userFallbackAllowed(method, path string) bool {
	normalized, ok := normalizeFallbackPolicyPath(path)
	if !ok {
		return false
	}
	method = strings.ToLower(strings.TrimSpace(method))

	for _, rule := range userFallbackDeniedRoutes {
		if rule.matches(method, normalized) {
			return false
		}
	}

	switch method {
	case "get", "head":
		for _, pattern := range userFallbackReadRoutes {
			if pattern.MatchString(normalized) {
				return true
			}
		}
	case "post":
		for _, pattern := range userFallbackPostRoutes {
			if pattern.MatchString(normalized) {
				return true
			}
		}
	}
	return false
}

// fallbackAllowedForRole is the role gate used at the top of the fallback
// handler. Admin behaviour is intentionally unchanged: an admin keeps the full
// passthrough surface. Every other role, including an empty or unknown one, is
// subject to userFallbackAllowed.
func fallbackAllowedForRole(role, method, path string) bool {
	if role == "admin" {
		return true
	}
	return userFallbackAllowed(method, path)
}

type fallbackPolicyRule struct {
	method  string // lower-case HTTP method, or "*" for every method
	pattern *regexp.Regexp
}

func (rule fallbackPolicyRule) matches(method, path string) bool {
	return (rule.method == "*" || rule.method == method) && rule.pattern.MatchString(path)
}

// userFallbackDeniedRoutes names management surfaces explicitly. The allow
// table below is already default deny, but these entries keep that guarantee
// local to the policy file and make the intent reviewable: no future widening of
// a read pattern can silently re-open an upstream admin endpoint.
var userFallbackDeniedRoutes = []fallbackPolicyRule{
	{"*", regexp.MustCompile(`^/system(?:/.*)?$`)},
	{"*", regexp.MustCompile(`^/library(?:/.*)?$`)},
	{"*", regexp.MustCompile(`^/scheduledtasks(?:/.*)?$`)},
	{"*", regexp.MustCompile(`^/plugins(?:/.*)?$`)},
	{"*", regexp.MustCompile(`^/startup(?:/.*)?$`)},
	{"*", regexp.MustCompile(`^/environment(?:/.*)?$`)},
	{"*", regexp.MustCompile(`^/users/new(?:/.*)?$`)},
	{"*", regexp.MustCompile(`^/users/[^/]+/(?:policy|password|configuration)(?:/.*)?$`)},
	{"post", regexp.MustCompile(`^/branding(?:/.*)?$`)},
	{"put", regexp.MustCompile(`^/branding(?:/.*)?$`)},
	{"patch", regexp.MustCompile(`^/branding(?:/.*)?$`)},
	{"delete", regexp.MustCompile(`^/branding(?:/.*)?$`)},
	{"delete", regexp.MustCompile(`^/items(?:/.*)?$`)},
}

// userFallbackReadRoutes are the item metadata, image, search and stream reads
// an Emby client performs outside the dedicated handlers. Only GET and HEAD may
// use them.
var userFallbackReadRoutes = []*regexp.Regexp{
	regexp.MustCompile(`^/users/[^/]+/items(?:/.*)?$`),
	regexp.MustCompile(`^/items(?:/.*)?$`),
	regexp.MustCompile(`^/shows(?:/.*)?$`),
	regexp.MustCompile(`^/persons(?:/.*)?$`),
	// Read-only taxonomy and filter lists the client asks for while browsing;
	// they expose metadata only, never server configuration.
	regexp.MustCompile(`^/genres(?:/.*)?$`),
	regexp.MustCompile(`^/musicgenres(?:/.*)?$`),
	regexp.MustCompile(`^/studios(?:/.*)?$`),
	regexp.MustCompile(`^/artists(?:/.*)?$`),
	regexp.MustCompile(`^/albumartists(?:/.*)?$`),
	regexp.MustCompile(`^/branding(?:/.*)?$`),
	regexp.MustCompile(`^/users/[^/]+/suggestions(?:/.*)?$`),
	regexp.MustCompile(`^/search(?:/.*)?$`),
	regexp.MustCompile(`^/displaypreferences(?:/.*)?$`),
	regexp.MustCompile(`^/videos/[^/]+(?:/.*)?$`),
	regexp.MustCompile(`^/audio/[^/]+(?:/.*)?$`),
	// The danmu plugin's per-item JSON endpoint is read-only. Keep it to one
	// canonical item ID so the shared-account fallback cannot expose other
	// plugin routes to ordinary users. Parental restrictions still deny it as
	// an unknown fallback route.
	regexp.MustCompile(`^/api/danmu/[a-f0-9]{32}$`),
}

// userFallbackPostRoutes are the playback event and capability reports Emby
// clients send while playing. They mutate only session state owned by the
// shared upstream account, not server configuration.
var userFallbackPostRoutes = []*regexp.Regexp{
	regexp.MustCompile(`^/sessions/playing$`),
	regexp.MustCompile(`^/sessions/playing/progress$`),
	regexp.MustCompile(`^/sessions/playing/stopped$`),
	regexp.MustCompile(`^/sessions/playing/ping$`),
	regexp.MustCompile(`^/sessions/capabilities(?:/full)?$`),
}

// normalizeFallbackPolicyPath returns a stable lower-case path for policy
// matching. It strips the /emby compatibility prefix, a trailing slash and any
// query/fragment text. A path carrying traversal segments, repeated slashes,
// backslashes or control characters is refused outright: no allow pattern is
// safe to apply when the upstream could resolve the request somewhere else.
func normalizeFallbackPolicyPath(path string) (string, bool) {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	if path == "" || path[0] != '/' {
		return "", false
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return "", false
		}
	}

	lower := strings.ToLower(path)
	if lower == "/emby" {
		lower = "/"
	} else if strings.HasPrefix(lower, "/emby/") {
		lower = strings.TrimPrefix(lower, "/emby")
	}
	if strings.Contains(lower, "//") {
		return "", false
	}
	for _, segment := range strings.Split(strings.TrimPrefix(lower, "/"), "/") {
		if segment == "." || segment == ".." {
			return "", false
		}
	}
	lower = strings.TrimRight(lower, "/")
	if lower == "" {
		lower = "/"
	}
	return lower, true
}

// writeUserFallbackRouteNotAllowed refuses a non-admin fallback request before
// it can be forwarded. The shape matches the existing parental refusal: a 403
// with a stable machine-readable message/code pair.
func writeUserFallbackRouteNotAllowed(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, map[string]any{
		"message": "FallbackRouteNotAllowed",
		"code":    "FallbackRouteNotAllowed",
	})
}
