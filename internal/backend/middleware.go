package backend

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	allowMethods = "GET, POST, PUT, DELETE, OPTIONS"
	// X-MediaBrowser-Token is the MediaBrowser-generation credential carrier
	// older clients send; it is accepted by withContext for ordinary sessions,
	// so a browser-side caller must be allowed to preflight it as well.
	allowHeaders = "Content-Type, Authorization, X-Emby-Token, X-Emby-Authorization, X-MediaBrowser-Token, X-Emby-Client, X-Emby-Client-Version, X-Emby-Device-Name, X-Emby-Device-Id"
	// traceIDHeader is the response header loggingMiddleware stamps on every
	// response and the only one a cross-origin fetch may read.
	traceIDHeader = "X-Eio-Trace-Id"
)

type statusCapture struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (sc *statusCapture) Unwrap() http.ResponseWriter { return sc.ResponseWriter }

func (sc *statusCapture) WriteHeader(code int) {
	if !sc.wrote {
		sc.status = code
		sc.wrote = true
	}
	sc.ResponseWriter.WriteHeader(code)
}

func (sc *statusCapture) Write(b []byte) (int, error) {
	if !sc.wrote {
		sc.status = http.StatusOK
		sc.wrote = true
	}
	return sc.ResponseWriter.Write(b)
}

func (sc *statusCapture) Flush() {
	if f, ok := sc.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

const maxRequestBodySize = 2 << 20 // 2 MB

func (a *App) bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Probe only the separators: net/url applies its configured parameter
		// limit before parsing values. Keep tolerating malformed individual pairs.
		if raw := r.URL.RawQuery; raw != "" {
			if _, err := url.ParseQuery(strings.Repeat("&", strings.Count(raw, "&"))); err != nil {
				http.Error(w, "Too many query parameters", http.StatusBadRequest)
				return
			}
		}
		if r.Body != nil && r.ContentLength != 0 {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
		}
		next.ServeHTTP(w, r)
	})
}

// clientIP extracts the real client IP. Proxy headers are only trusted when trustProxy is true.
func clientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
			return ip
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if ip, _, _ := strings.Cut(xff, ","); strings.TrimSpace(ip) != "" {
				return strings.TrimSpace(ip)
			}
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func (a *App) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trace := newOutboundTrace()
		w.Header().Set(traceIDHeader, trace.id)
		r = r.WithContext(context.WithValue(r.Context(), outboundTraceKey{}, trace))
		if a.Logger == nil || r.URL.Path == "/favicon.ico" {
			next.ServeHTTP(w, r)
			return
		}
		// The /emby compatibility prefix is stripped by prefixCompatMiddleware,
		// which runs after this logger; normalize it here so /emby/admin/api/* gets
		// the same audit line as /admin/api/* instead of bypassing it (review AT-3).
		auditPath := r.URL.Path
		if auditPath == "/emby" {
			auditPath = "/"
		} else if strings.HasPrefix(auditPath, "/emby/") {
			auditPath = strings.TrimPrefix(auditPath, "/emby")
		}
		if isAdminAPIPath(auditPath) {
			a.serveAdminAPIWithAudit(next, w, r)
			return
		}
		if isAdminPath(auditPath) {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		tokenSource := identifyTokenSource(r)
		sc := &statusCapture{ResponseWriter: w, status: http.StatusOK}
		a.Logger.Debugf("→ %s %s [auth:%s] [trace:%s]", r.Method, loggedPath(r), tokenSource, trace.id)
		next.ServeHTTP(sc, r)
		elapsed := time.Since(start)
		a.logSlowRequest(w, r, trace, sc.status, elapsed)
		ms := elapsed.Milliseconds()
		msg := fmt.Sprintf("%s %s → %d (%dms) [auth:%s] [trace:%s]", r.Method, loggedPath(r), sc.status, ms, tokenSource, trace.id)
		switch {
		case sc.status >= 500:
			a.Logger.Errorf("%s", msg)
		case sc.status >= 400:
			a.Logger.Warnf("%s", msg)
		default:
			a.Logger.Debugf("%s", msg)
		}
	})
}

// serveAdminAPIWithAudit records admin API activity. Successful reads are skipped
// (the panel polls status and logs), but every state-changing call and every failed
// one is logged with the acting account. Request bodies and query strings are never
// logged: they carry passwords and API keys.
func (a *App) serveAdminAPIWithAudit(next http.Handler, w http.ResponseWriter, r *http.Request) {
	sc := &statusCapture{ResponseWriter: w, status: http.StatusOK}
	start := time.Now()
	// Resolve the acting account before the handler: logout, password change and
	// user deletion revoke the presented token while the request runs, and reading
	// it afterwards used to record an anonymous "unknown token" for exactly the
	// security-relevant operations (review AT-6).
	actor := "unknown token"
	if info := a.Auth.ValidateToken(extractToken(r)); info != nil {
		actor = info.Username
		if info.Role != "admin" {
			actor += " (role:" + info.Role + ")"
		}
	}
	next.ServeHTTP(sc, r)
	// A large backup arrives in hundreds of pieces; only failed ones are worth a line.
	uploadPiece := r.Method == http.MethodPut && strings.Contains(r.URL.Path, adminBackupPath+"/upload/")
	if (r.Method == http.MethodGet || uploadPiece) && sc.status < http.StatusBadRequest {
		return
	}
	trace := "none"
	if requestTrace, _ := r.Context().Value(outboundTraceKey{}).(*outboundTrace); requestTrace != nil {
		trace = requestTrace.id
	}
	a.Logger.Infof("admin %q: %s %s → %d (%dms) [trace:%s]",
		actor, r.Method, loggedPath(r), sc.status, time.Since(start).Milliseconds(), trace)
}

// loggedPath hides the ticket in a backup download address: until it is used, it
// is enough to fetch the archive.
func loggedPath(r *http.Request) string {
	const download = adminBackupPath + "/download/"
	if at := strings.Index(r.URL.Path, download); at >= 0 {
		return r.URL.Path[:at] + download + "***"
	}
	return r.URL.Path
}

func identifyTokenSource(r *http.Request) string {
	if r.Header.Get("X-Emby-Token") != "" {
		return "X-Emby-Token"
	}
	query := r.URL.Query()
	if _, key := queryTokenLookup(query); key != "" {
		return "query:" + key
	}
	// The legacy MediaBrowser carrier is reported by its own name: it is a
	// credential source, never a value that may appear in a log line. It is
	// checked after the current carriers so the label matches the value
	// withContext actually validates.
	if r.Header.Get(mediaBrowserTokenHeader) != "" {
		return mediaBrowserTokenHeader
	}
	if _, key := queryMediaBrowserTokenLookup(query); key != "" {
		return "query:" + key
	}
	if r.Header.Get("X-Emby-Authorization") != "" {
		return "X-Emby-Authorization"
	}
	if r.Header.Get("Authorization") != "" {
		return "Authorization"
	}
	return "none"
}

func (a *App) prefixCompatMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/emby" && !strings.HasPrefix(r.URL.Path, "/emby/") {
			next.ServeHTTP(w, r)
			return
		}
		request, target := *r, *r.URL
		// Keep the escaped suffix intact even when the prefix itself is
		// encoded. EscapedPath discards RawPath if it no longer matches Path.
		if target.RawPath != "" {
			prefix, rest, _ := strings.Cut(strings.TrimPrefix(target.RawPath, "/"), "/")
			if decoded, err := url.PathUnescape(prefix); err != nil || decoded != "emby" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			target.RawPath = "/" + rest
		}
		target.Path = strings.TrimPrefix(target.Path, "/emby")
		if target.Path == "" {
			target.Path = "/"
		}
		request.URL = &target
		next.ServeHTTP(w, &request)
	})
}

func (a *App) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAdminPath(r.URL.Path) {
			applyAdminSecurityHeaders(w)
		}
		if isWebPath(r.URL.Path) {
			applyWebSecurityHeaders(w)
		}
		if isAdminAPIPath(r.URL.Path) {
			// Admin API bodies carry account, upstream and log data; no proxy or
			// browser cache may retain them. Handlers keep their own headers.
			w.Header().Set("Cache-Control", "private, no-store")
			if origin := r.Header.Get("Origin"); origin != "" && sameOrigin(origin, a.requestOrigin(r)) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
			}
		} else if !isCredentialPath(r.URL.Path) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		// The credential endpoints get no CORS grant at all, so a cross-origin page
		// cannot read a login response. The limiter only counts real failures, so
		// probes that never reach the credential check cannot lock a visitor out.
		// The residual exposure: a form post needs no preflight, and the body parser
		// accepts a JSON payload regardless of Content-Type, so a hostile page can
		// still burn a visitor's failure budget with genuinely failing credentials.
		// Enforcing an application/json Content-Type on these routes would close
		// that if it ever becomes a problem. Emby's own clients talk to the server
		// directly and are unaffected.
		w.Header().Set("Access-Control-Allow-Methods", allowMethods)
		w.Header().Set("Access-Control-Allow-Headers", allowHeaders)
		// The Web client reads exactly one response header when a fetch fails:
		// the local, non-authorizing fault number. Exposing it does not widen the
		// origin grant above; every other response header stays opaque to scripts.
		w.Header().Set("Access-Control-Expose-Headers", traceIDHeader)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isCredentialPath reports whether path accepts a password. These endpoints must not be
// reachable cross-origin.
func isCredentialPath(path string) bool {
	return strings.EqualFold(strings.TrimSuffix(path, "/"), "/Users/AuthenticateByName")
}

func isAdminPath(path string) bool {
	return path == "/admin" || strings.HasPrefix(path, "/admin/")
}

func isAdminAPIPath(path string) bool {
	return strings.HasPrefix(path, "/admin/api/")
}

// adminPanelCSP names the panel's own resources and nothing else. Vue, lucide,
// Tailwind and Inter are all served from public/vendor/ (see
// public/vendor/README.md), so no third-party origin appears here any more: an
// injected script has nowhere external to load from and nowhere to send data.
//
// 'unsafe-eval' is still required — the panel mounts an in-DOM template and
// vue.global.prod.js compiles it with new Function() at runtime. Dropping it means
// precompiling the template, which is a separate change.
//
// 'unsafe-inline' is gone from both script-src and style-src: the panel has no
// inline <script>, no on*= handler, no style= attribute and no inline <style>
// block (those rules moved into assets/panel.css and are part of the generated
// stylesheet). The admin panel asset tests assert that, so a future inline
// attribute cannot silently outrun the policy.
const adminPanelCSP = "default-src 'self'; " +
	"script-src 'self' 'unsafe-eval'; " +
	"style-src 'self'; " +
	"font-src 'self'; " +
	"img-src 'self' data:; " +
	"connect-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'none'; " +
	"form-action 'self'; " +
	"frame-ancestors 'self'"

func applyAdminSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	// The panel never needs to hand a referrer to another origin; a deep link can
	// still describe internal state.
	w.Header().Set("Referrer-Policy", "no-referrer")
	// X-XSS-Protection is deliberately not set: browsers have removed the filter,
	// and the legacy Safari auditor it enabled introduced bypasses of its own.
	w.Header().Set("Content-Security-Policy", adminPanelCSP)
}

// webPlayerCSP names the web player's resources and nothing else. Everything
// the client loads is same-origin (Vue/lucide under /web/vendor, the wasm
// decoders under /web/vendor/web/libmedia/wasm and the media itself via the
// proxy's /Videos, /Audio and image routes), so no third-party origin is
// permitted and an injected script has neither an external source nor an
// external sink.
//
// The blob: grants are each pinned to a concrete use in the vendored player,
// not blanket trust — blob: URLs are same-origin by construction, so they
// cannot name a third-party source:
//   - worker-src blob:  libmedia builds its worker and thread-pool scripts
//     as Blob URLs (new Worker(URL.createObjectURL(...))); JASSUB's worker
//     comes from a same-origin /web/vendor/web/jassub-worker.js URL ('self').
//   - script-src blob:  libmedia registers its AudioWorklet module from a
//     Blob URL (audioWorklet.addModule); worklet module loads are governed
//     by script-src, not worker-src.
//   - media-src blob:   MSE playback assigns video.src =
//     URL.createObjectURL(MediaSource); the native path uses same-origin
//     proxy URLs ('self').
//
// 'unsafe-eval' stays for two reasons: the client mounts an in-DOM template
// and vue.global.prod.js compiles it with new Function() at runtime, and the
// wasm decoders compile via WebAssembly.compile/compileStreaming.
//
// 'unsafe-inline' is required for style-src only: the client markup uses
// style="..." attributes for its layout. script-src keeps no
// 'unsafe-inline' — the client has no inline script and no on*= handler.
const webPlayerCSP = "default-src 'self'; " +
	"script-src 'self' 'unsafe-eval' blob:; " +
	"style-src 'self' 'unsafe-inline'; " +
	"font-src 'self'; " +
	"img-src 'self' data:; " +
	"media-src 'self' blob:; " +
	"connect-src 'self'; " +
	"worker-src 'self' blob:; " +
	"object-src 'none'; " +
	"base-uri 'none'; " +
	"form-action 'self'; " +
	"frame-ancestors 'self'"

// applyWebSecurityHeaders carries the player document/assets' own hardening
// (S10): nosniff, a same-origin frame policy and the player CSP listed above.
// Unlike the admin panel this does not declare the cross-origin isolation
// headers — /web handles those itself in webCrossOriginIsolation.
func applyWebSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	// Media and theme URLs may carry short-lived capabilities in their query
	// string; never forward them as a referrer to a cross-origin target.
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	w.Header().Set("Content-Security-Policy", webPlayerCSP)
}

func isWebPath(path string) bool {
	return path == "/web" || strings.HasPrefix(path, "/web/")
}

// requestOrigin reports the scheme and host the request arrived on. Forwarded
// headers are only trusted when trustProxy is set: the value is returned to any
// visitor of /System/Info/Public as the server's advertised address, so taking
// them unconditionally would let anyone spoof that address.
func (a *App) requestOrigin(r *http.Request) string {
	scheme := "http"
	host := r.Host
	if a.ConfigStore.Snapshot().Server.TrustProxy {
		if forwarded := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); forwarded != "" {
			scheme = forwarded
		} else if r.TLS != nil {
			scheme = "https"
		}
		if forwardedHost := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); forwardedHost != "" {
			host = forwardedHost
		}
	} else if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + host
}

func sameOrigin(aOrigin, bOrigin string) bool {
	parsedA, errA := url.Parse(aOrigin)
	parsedB, errB := url.Parse(bOrigin)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(parsedA.Scheme, parsedB.Scheme) && strings.EqualFold(parsedA.Host, parsedB.Host)
}
