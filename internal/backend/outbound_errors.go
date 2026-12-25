package backend

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// outboundPreparationError is returned while preparing a request that never left
// the process. It carries a category and the offending field name only: the
// message must never repeat credentials, a body, or a full URL.
type outboundPreparationError struct {
	Status  int
	Kind    string
	Field   string
	Message string
}

func (e *outboundPreparationError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("outbound request not prepared: %s (%s)", e.Kind, e.Field)
	}
	return fmt.Sprintf("outbound request not prepared: %s", e.Kind)
}

func newClientInputPreparationError(kind, field string) *outboundPreparationError {
	return &outboundPreparationError{
		Status:  http.StatusBadRequest,
		Kind:    kind,
		Field:   field,
		Message: "request could not be prepared for the upstream",
	}
}

// newMissingAuthStateError reports that a normal request needs the current user's
// upstream identity and this upstream has none yet. It is not the client's fault,
// so it maps to 503 and never sends a mixed or stale identity.
func newMissingAuthStateError(field string) *outboundPreparationError {
	return &outboundPreparationError{
		Status:  http.StatusServiceUnavailable,
		Kind:    "missing-upstream-auth-state",
		Field:   field,
		Message: "upstream authentication is not ready",
	}
}

// asPreparationError extracts a preparation error from an error chain.
func asPreparationError(err error) (*outboundPreparationError, bool) {
	var prep *outboundPreparationError
	if errors.As(err, &prep) {
		return prep, true
	}
	return nil, false
}

// preparationErrorStatus maps a preparation error to the HTTP status to report.
// Errors that are not preparation errors are not mapped here: callers keep their
// existing network/upstream handling for those.
func preparationErrorStatus(err error) (int, bool) {
	prep, ok := asPreparationError(err)
	if !ok {
		return 0, false
	}
	return prep.Status, true
}

// writePreparationError reports a preparation error with its own status, and
// returns false for any other error so the caller keeps its existing handling.
// The response body names the category and field, never the value.
func writePreparationError(w http.ResponseWriter, err error) bool {
	prep, ok := asPreparationError(err)
	if !ok {
		return false
	}
	writeJSON(w, prep.Status, preparationErrorBody(err))
	return true
}

// preparationErrorBody is the client-visible body for a preparation error: the
// category and the field name, never the value, the body or the URL.
func preparationErrorBody(err error) map[string]any {
	prep, ok := asPreparationError(err)
	if !ok {
		return map[string]any{"message": "request could not be prepared"}
	}
	return map[string]any{
		"message": prep.Message,
		"kind":    prep.Kind,
		"field":   prep.Field,
	}
}

// errUpstreamRedirectNotFollowed is returned in place of following an upstream
// redirect when the administrator turned redirect following off for that
// upstream. It carries no URL of its own: the request URL this proxy builds can
// contain the upstream token, and net/http wraps this error in a *url.Error that
// already includes the original request URL.
var errUpstreamRedirectNotFollowed = errors.New("upstream redirect not followed (followRedirects is off)")

// errUpstreamLoginRedirectUntrusted is returned instead of following a redirect
// that would resend a password-login body outside the origin the login started
// from. It deliberately carries no URL and no body: it reaches LastError, the
// admin API and the log, and neither the request body nor the external target
// belongs there.
var errUpstreamLoginRedirectUntrusted = errors.New("password login redirect left the configured API origin (login-redirect-untrusted)")

// redactedError replaces an error's message with a version whose embedded URLs
// have their credentials removed, while keeping the original error reachable
// through Unwrap so errors.Is and errors.As still work.
//
// It exists because a transport error from net/http is built from the request
// URL, and a stream request authenticates through its query string, so that URL
// holds the upstream token; handlers surface upstream errors to the client. (A
// refused redirect is not this case: net/http builds that one from the redirect
// target, which is the upstream's own Location value.)
type redactedError struct {
	err error
}

func (e *redactedError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return redactURLInError(e.err)
}

func (e *redactedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// upstreamResponseError is returned when an upstream answered a request with a
// non-2xx status. It carries the HTTP status code so a scanner can tell a
// window-too-large 400 apart from an outage without matching error strings
// (plan §6.2). Its message never repeats the request URL or any credential; the
// Detail snippet is bounded and only ever holds the upstream's own error body.
type upstreamResponseError struct {
	StatusCode int
	Method     string
	Path       string
	Detail     string
}

func (e *upstreamResponseError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("upstream %s %s failed: %d %s", e.Method, e.Path, e.StatusCode, e.Detail)
	}
	return fmt.Sprintf("upstream %s %s failed: %d", e.Method, e.Path, e.StatusCode)
}

// asUpstreamResponseError extracts an upstream response error from a chain.
func asUpstreamResponseError(err error) (*upstreamResponseError, bool) {
	var resp *upstreamResponseError
	if errors.As(err, &resp) {
		return resp, true
	}
	return nil, false
}

// withoutUpstreamToken hides this upstream's token in its own error body: an
// error page may repeat the request URL, which carries the token.
func withoutUpstreamToken(payload []byte, token string) []byte {
	if token == "" {
		return payload
	}
	escaped := url.QueryEscape(token)
	for _, form := range []string{token, escaped, strings.ReplaceAll(escaped, "+", "%20")} {
		payload = bytes.ReplaceAll(payload, []byte(form), []byte("***"))
	}
	return payload
}

// trimErrorDetail bounds an upstream error body for inclusion in a message. It
// keeps the first 512 bytes only; a scanner never parses this text.
func trimErrorDetail(payload []byte, token string) string {
	const max = 512
	trimmed := withoutUpstreamToken(payload, token)
	if len(trimmed) > max {
		trimmed = trimmed[:max]
	}
	return strings.TrimSpace(string(trimmed))
}
