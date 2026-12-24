package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// handleAdminPanel answers /admin/ with the panel markup instead of the directory
// listing http.FileServer would otherwise produce there.
//
// The panel is served from the directory URL rather than from /admin/admin.html so
// that the address bar names the panel and not a file inside it. It has to be the
// directory URL and not the bare "/admin": the page's own asset references are
// relative ("vendor/vue.global.prod.js", "admin.js"), so they only resolve when the
// document URL ends in a slash — which is also why "/admin" still redirects here
// rather than serving the same bytes.
func handleAdminPanel(files http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		page, pageURL := *r, *r.URL
		pageURL.Path = "/admin/admin.html"
		pageURL.RawPath = ""
		page.URL = &pageURL
		files.ServeHTTP(w, &page)
	}
}

// preferDiskFileServer answers from dir when that file is on disk and from the
// embedded copy otherwise.
//
// A public/ directory used to be all-or-nothing: the moment it held an admin.html,
// every embedded asset was ignored. The install scripts fetch admin.html and admin.js
// into public/ but have no way to create public/vendor/, so an installed panel would
// load its markup and then 404 on its own stylesheet. Deciding per file keeps the
// developer override (edit public/admin.html, reload, no rebuild) while letting the
// binary supply whatever the directory is missing.
//
// This only ever narrows what reaches http.Dir: a path that used to be served from
// disk still is, and everything else goes to the embedded FS.
func preferDiskFileServer(dir string, embedded http.Handler) http.Handler {
	disk := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasDiskFile(dir, r.URL.Path) {
			disk.ServeHTTP(w, r)
			return
		}
		embedded.ServeHTTP(w, r)
	})
}

// hasDiskFile reports whether dir holds a servable file at the request path. A
// directory counts only when it has an index.html, because that is the one case the
// two servers can agree on: http.FileServer would otherwise render a directory
// listing for the on-disk copy, which the embedded copy has no equivalent for.
func hasDiskFile(dir, urlPath string) bool {
	clean := path.Clean("/" + urlPath)
	// http.Dir refuses to open a name containing a backslash on Windows, but
	// os.Stat would happily read one as a separator, so reject them here and let the
	// embedded copy answer.
	if strings.ContainsRune(clean, '\\') {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(clean)))
	if err != nil {
		return false
	}
	if !info.IsDir() {
		return true
	}
	_, err = os.Stat(filepath.Join(dir, filepath.FromSlash(clean), "index.html"))
	return err == nil
}

func detectPublicDir() string {
	for _, candidate := range []string{"public", filepath.Join("..", "public")} {
		if _, err := os.Stat(filepath.Join(candidate, "admin.html")); err == nil {
			return candidate
		}
	}
	return ""
}

func valueOrNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func parsePathIndex(r *http.Request, name string) (int, bool) {
	value := r.PathValue(name)
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, false
	}
	return parsed, true
}

func validateUpstreamDraft(ctx context.Context, draft UpstreamConfig) error {
	if err := validateRequiredLength("upstream.name", strings.TrimSpace(draft.Name), 1, 100); err != nil {
		return err
	}
	if draft.PlaybackMode != "" {
		if err := validatePlaybackMode(draft.PlaybackMode); err != nil {
			return err
		}
	}
	if err := validateSpoofClient(draft.SpoofClient); err != nil {
		return err
	}
	if strings.TrimSpace(draft.SpoofClient) == "resident" && strings.TrimSpace(draft.UAProfileID) == "" {
		return &httpError{message: "resident 模式必须选择一个常驻 UA"}
	}
	// custom mode must carry its own User-Agent: without one the request would
	// leave with no UA at all, which is exactly the behaviour this mode must
	// not degrade into now that every built-in profile is gone.
	if strings.TrimSpace(draft.SpoofClient) == "custom" && strings.TrimSpace(draft.CustomUserAgent) == "" {
		return &httpError{message: "custom 模式必须填写 customUserAgent"}
	}
	if err := validateHTTPURL(draft.URL); err != nil {
		return err
	}
	// An upstream behind a forward proxy never has its target host resolved by the
	// transport dialer — the dialer only sees the proxy address — so the target
	// must be screened here. The upstream policy matches the dialer's: link-local
	// (cloud metadata) and unspecified addresses are refused, while loopback and
	// RFC1918 stay allowed because self-hosted Emby commonly runs on the same host
	// or LAN.
	if reason, blocked := upstreamURLBlocked(ctx, draft.URL); blocked {
		return &httpError{message: upstreamTargetBlockedMessage(draft.URL, reason)}
	}
	for _, streamingURL := range draft.StreamingURLs {
		if err := validateHTTPURL(streamingURL); err != nil {
			return &httpError{message: "推流地址 " + streamingURL + " 无效：" + err.Error()}
		}
		if reason, blocked := upstreamURLBlocked(ctx, streamingURL); blocked {
			return &httpError{message: upstreamTargetBlockedMessage(streamingURL, reason)}
		}
	}
	hasAPIKey := strings.TrimSpace(draft.APIKey) != ""
	// The upstream account identifies the login and is required; the password is
	// optional because Emby permits blank-password accounts. A blank password is
	// sent upstream as a blank password, exactly like a real client would.
	hasUserPassword := strings.TrimSpace(draft.Username) != ""
	if hasAPIKey == hasUserPassword {
		return &httpError{message: "上游认证方式必须为 apiKey 或 用户名 二选一（密码可留空）"}
	}
	return nil
}

type upstreamValidationResult struct {
	Online  bool
	Warning string
}

const passthroughDeferredWarning = "透传模式上游已保存，但当前没有可用的客户端身份信息，登录将稍后自动重试"

func (a *App) validateUpstreamConnectivity(cfg Config, draft UpstreamConfig, index int, reqCtx *RequestContext) (upstreamValidationResult, error) {
	client := newUpstreamClient(cfg, draft, index, a.Logger)
	// An explicit test bypasses the window, but still counts as a login attempt
	// for the server-wide activity cooldown. Draft credentials have their own key.
	if a.Upstream != nil {
		client.loginRetry = a.Upstream.loginRetryRegistryStore()
	}
	if draft.SpoofClient == "passthrough" {
		_, headers := client.resolveIdentityHeaders(reqCtx, a.Identity, nil)
		if !isRealClientIdentity(headers) {
			if a.Logger != nil {
				a.Logger.Infof("[%s] Passthrough admin validation deferred — no captured client identity yet", draft.Name)
			}
			return upstreamValidationResult{Online: false, Warning: passthroughDeferredWarning}, nil
		}
	}
	// 管理端的「测试连接」是用户主动触发的验证：走手动 admission，退避窗口内
	// 也立即真实试一次，但同键在途登录仍会被去重。
	client.loginManual(context.Background(), reqCtx, a.Identity)
	snapshot := client.snapshot()
	if snapshot.Online && snapshot.AccessToken != "" && snapshot.UserID != "" {
		return upstreamValidationResult{Online: true}, nil
	}
	if draft.SpoofClient == "passthrough" && isUpstreamAuthenticationRejection(snapshot.LastError) {
		return upstreamValidationResult{}, fmt.Errorf("已使用客户端身份，但上游拒绝认证或访问（%s），请检查上游凭据、账号权限及客户端限制", redactURLInError(errors.New(snapshot.LastError)))
	}
	if snapshot.LastError != "" {
		// LastError can embed the request URL (net/http builds transport errors from
		// it), and a streaming URL carries the upstream token in its query string.
		// Redact before the message reaches the admin API response.
		return upstreamValidationResult{}, errors.New(redactURLInError(errors.New(snapshot.LastError)))
	}
	return upstreamValidationResult{}, errors.New("上游服务器验证失败")
}

func isUpstreamAuthenticationRejection(lastError string) bool {
	lastError = strings.TrimSpace(lastError)
	return strings.HasPrefix(lastError, "401 ") || strings.HasPrefix(lastError, "403 ")
}

func validateHTTPURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return &httpError{message: "URL 必须以 http:// 或 https:// 开头"}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return &httpError{message: "URL 必须以 http:// 或 https:// 开头"}
	}
	return nil
}

func sanitizeUpstreamURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return raw
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

// upstreamURLBlocked reports whether the host of an upstream base URL resolves to
// an address the upstream SSRF policy refuses (link-local / unspecified). It is
// the screening that covers targets routed through a forward proxy, where the
// transport dialer only ever resolves the proxy address. The DNS lookup is
// bounded by the caller's ctx plus the internal resolve cap.
func upstreamURLBlocked(ctx context.Context, rawURL string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return "", false
	}
	return upstreamSSRFPolicy.blockedTargetReason(ctx, parsed.Hostname())
}

// upstreamTargetBlockedMessage explains why an upstream URL was refused.
func upstreamTargetBlockedMessage(rawURL, reason string) string {
	host := rawURL
	if parsed, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && parsed.Host != "" {
		host = parsed.Hostname()
	}
	switch reason {
	case "link-local":
		return "上游地址 " + host + " 属于链路本地地址（169.254.0.0/16、fe80::/10），通常是云服务器元数据服务，不能作为上游服务器或推流地址。"
	default:
		return "上游地址 " + host + " 属于不可路由的保留地址，不能作为上游服务器或推流地址。"
	}
}

func sanitizeProxyURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return raw
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

// probeTargetBlockedMessage explains why the connectivity probe refused a target
// and how the admin can verify the same path instead.
func probeTargetBlockedMessage(host, reason string) string {
	switch reason {
	case "link-local":
		return "目标地址 " + host + " 属于链路本地地址（169.254.0.0/16、fe80::/10），通常由云服务器元数据服务占用，既不能作为代理测试目标，也不能添加为上游服务器。"
	default:
		return "目标地址 " + host + " 属于内网/本机地址，代理连通性测试只接受公网目标。如果它是你的 Emby 服务器，请直接在「上游节点」中添加它：添加时会用真实登录验证经过该代理的连通性。"
	}
}

// Timeout bounds in milliseconds. The upper bounds stay far below the point where
// time.Duration(value)*time.Millisecond overflows (about 9.2e12 ms), so a value
// that can only be a mistake cannot silently disable or shorten a timeout.
const (
	maxTimeoutMillis  = 3_600_000  // 1 hour
	maxIntervalMillis = 86_400_000 // 24 hours
	maxGraceMillis    = 60_000     // 1 minute
)

// positiveTimeoutKeys must be at least 1 ms. The grace periods additionally accept
// 0, which disables the grace timer.
var (
	positiveTimeoutKeys    = []string{"api", "global", "login", "healthCheck", "healthInterval"}
	nonNegativeTimeoutKeys = []string{"retryJitterPercent", "searchGracePeriod", "metadataGracePeriod", "latestGracePeriod"}
)

// assignTimeout copies one panel-supplied timeout override into the config.
func assignTimeout(timeouts *TimeoutsConfig, key string, value int) {
	switch key {
	case "api":
		timeouts.API = value
	case "global":
		timeouts.Global = value
	case "login":
		timeouts.Login = value
	case "healthCheck":
		timeouts.HealthCheck = value
	case "retryJitterPercent":
		timeouts.RetryJitterPercent = value
	case "healthInterval":
		timeouts.HealthInterval = value
	case "searchGracePeriod":
		timeouts.SearchGracePeriod = value
	case "metadataGracePeriod":
		timeouts.MetadataGracePeriod = value
	case "latestGracePeriod":
		timeouts.LatestGracePeriod = value
	}
}

// validateTimeouts rejects timeout values that are negative, out of range, or large
// enough to overflow once converted to a time.Duration. It guards both the admin
// panel and a hand-edited config file.
func validateTimeouts(timeouts TimeoutsConfig) error {
	if timeouts.RetryJitterPercent < 0 || timeouts.RetryJitterPercent > 50 {
		return &httpError{message: "timeouts.retryJitterPercent 必须是 0 到 50 的整数百分比"}
	}
	checks := []struct {
		name     string
		value    int
		minValue int
		maxValue int
	}{
		{"api", timeouts.API, 1, maxTimeoutMillis},
		{"global", timeouts.Global, 1, maxTimeoutMillis},
		{"login", timeouts.Login, 1, maxTimeoutMillis},
		{"healthCheck", timeouts.HealthCheck, 1, maxTimeoutMillis},
		{"healthInterval", timeouts.HealthInterval, 1, maxIntervalMillis},
		{"searchGracePeriod", timeouts.SearchGracePeriod, 0, maxGraceMillis},
		{"metadataGracePeriod", timeouts.MetadataGracePeriod, 0, maxGraceMillis},
		{"latestGracePeriod", timeouts.LatestGracePeriod, 0, maxGraceMillis},
	}
	for _, check := range checks {
		if check.value < check.minValue || check.value > check.maxValue {
			return &httpError{message: fmt.Sprintf("timeouts.%s 必须介于 %d 和 %d 之间（毫秒），当前值 %d",
				check.name, check.minValue, check.maxValue, check.value)}
		}
	}
	return nil
}

// minPasswordLength is the shortest password the panel and the admin API accept. The
// stored hash is scrypt, but the credential is what a person types once and then leaves in
// a client, so length is the only part of its strength anything here can check.
const minPasswordLength = 8

// maxPasswordLength bounds the work a single login request can ask for. scrypt cost grows
// with the input length, and an unauthenticated caller chooses it.
const maxPasswordLength = 128

func validatePassword(field, password string) error {
	if len(password) < minPasswordLength || len(password) > maxPasswordLength {
		return &httpError{message: field + " 长度必须介于 " +
			intToString(minPasswordLength) + " 和 " + intToString(maxPasswordLength) + " 之间"}
	}
	return nil
}

func validateRequiredLength(field, value string, minLen, maxLen int) error {
	if len(value) < minLen || len(value) > maxLen {
		return &httpError{message: field + " length is invalid"}
	}
	return nil
}

// validateAccountUsername is the server-side contract for a locally managed
// account name: trimmed, 3-32 characters, ASCII letters/digits/_/-. The panel
// validated this only in the browser, so an API call could store an empty or
// control-character name that the panel could never render or log safely
// (review AT-5 / A-8).
func validateAccountUsername(name string) error {
	trimmed := strings.TrimSpace(name)
	if len(trimmed) < 3 || len(trimmed) > 32 {
		return &httpError{message: "用户名长度必须为 3–32 个字符"}
	}
	for _, r := range trimmed {
		allowed := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-'
		if !allowed {
			return &httpError{message: "用户名只能包含字母、数字、下划线和短横线"}
		}
	}
	return nil
}

// validateDisplayName validates an operator-facing display name (proxy/upstream):
// trimmed, non-empty, length-bounded and free of control characters so it cannot
// corrupt logs or panel rendering.
func validateDisplayName(label, value string, maxLen int) error {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) == 0 || len(trimmed) > maxLen {
		return &httpError{message: label + " 长度必须为 1–" + intToString(maxLen) + " 个字符"}
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return &httpError{message: label + " 不能包含控制字符"}
		}
	}
	return nil
}

// normaliseUpstreamURLForCompare produces the duplicate-check key: trimmed,
// lower-case, without a trailing slash. Path case inside an Emby base URL is not
// meaningful for "same server" detection.
func normaliseUpstreamURLForCompare(raw string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(raw), "/"))
}

func validatePlaybackMode(mode string) error {
	switch strings.TrimSpace(mode) {
	case "proxy", "direct", "redirect":
		return nil
	default:
		return &httpError{message: "playbackMode 必须为 proxy、direct 或 redirect"}
	}
}

func validateProxyImagesMode(mode string) error {
	switch strings.TrimSpace(mode) {
	case "inherit", "direct", "proxy":
		return nil
	default:
		return &httpError{message: "proxyImagesMode 必须为 inherit、direct 或 proxy"}
	}
}

func validateSpoofClient(mode string) error {
	switch strings.TrimSpace(mode) {
	case "passthrough", "custom", "resident":
		return nil
	default:
		return &httpError{message: "spoofClient 必须为 passthrough、custom 或 resident"}
	}
}

type httpError struct {
	message string
}

func (e *httpError) Error() string { return e.message }

// normalizeStreamingURLInput flattens panel input into the ordered list. The
// panel edits one textarea; lines and commas both separate entries, and
// surrounding whitespace or slashes on each entry are noise.
func normalizeStreamingURLInput(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		for _, piece := range strings.Split(entry, "\n") {
			for _, item := range strings.Split(piece, ",") {
				item = strings.TrimSpace(item)
				if item != "" {
					out = append(out, item)
				}
			}
		}
	}
	return out
}

// applyStreamingURLsInput writes the streaming-base list from panel input. A
// present streamingUrls field is authoritative (an empty array clears the
// list); the legacy streamingUrl field is honoured only when the list field is
// absent, so old panel builds keep working.
func applyStreamingURLsInput(dst *UpstreamConfig, body adminUpstreamInput) {
	if body.StreamingURLs != nil {
		dst.StreamingURLs = normalizeStreamingURLInput(*body.StreamingURLs)
		dst.StreamingURL = ""
		return
	}
	if body.StreamingURL != nil {
		dst.StreamingURL = strings.TrimSpace(*body.StreamingURL)
		dst.StreamingURLs = nil
	}
}

// applyProxyImagesModeInput maps the admin API's three-state mode to the
// optional YAML boolean. Inherit clears the override so the global setting is
// consulted again.
func applyProxyImagesModeInput(dst *UpstreamConfig, mode *string) {
	if mode == nil {
		return
	}
	switch strings.TrimSpace(*mode) {
	case "inherit":
		dst.ProxyImages = nil
	case "direct":
		proxyImages := false
		dst.ProxyImages = &proxyImages
	case "proxy":
		proxyImages := true
		dst.ProxyImages = &proxyImages
	}
}

func applyAdminUpstreamInput(dst *UpstreamConfig, body adminUpstreamInput, isCreate bool) {
	if isCreate {
		if body.Name != nil {
			dst.Name = strings.TrimSpace(*body.Name)
		}
		if body.URL != nil {
			dst.URL = strings.TrimSpace(*body.URL)
		}
		if body.Username != nil {
			dst.Username = *body.Username
		}
		if body.Password != nil {
			dst.Password = *body.Password
		}
		if body.APIKey != nil {
			dst.APIKey = *body.APIKey
		}
		if body.PlaybackMode != nil {
			dst.PlaybackMode = strings.TrimSpace(*body.PlaybackMode)
		}
		applyLegacyDirectRedirectInput(dst, body)
		applyProxyImagesModeInput(dst, body.ProxyImagesMode)
		if body.SpoofClient != nil {
			dst.SpoofClient = strings.TrimSpace(*body.SpoofClient)
		}
		if body.UAProfileID != nil {
			dst.UAProfileID = strings.TrimSpace(*body.UAProfileID)
		}
		if body.FollowRedirects != nil {
			dst.FollowRedirects = *body.FollowRedirects
		}
		if body.ProxyID != nil {
			dst.ProxyID = strings.TrimSpace(*body.ProxyID)
		}
		if body.PriorityMetadata != nil {
			dst.PriorityMetadata = *body.PriorityMetadata
		}
		if body.PagedScan != nil {
			dst.PagedScan = *body.PagedScan
		}
		applyStreamingURLsInput(dst, body)
		if body.CustomUserAgent != nil {
			dst.CustomUserAgent = strings.TrimSpace(*body.CustomUserAgent)
		}
		if body.CustomClient != nil {
			dst.CustomClient = strings.TrimSpace(*body.CustomClient)
		}
		if body.CustomClientVersion != nil {
			dst.CustomClientVersion = strings.TrimSpace(*body.CustomClientVersion)
		}
		if body.CustomDeviceName != nil {
			dst.CustomDeviceName = strings.TrimSpace(*body.CustomDeviceName)
		}
		if body.CustomDeviceId != nil {
			dst.CustomDeviceId = strings.TrimSpace(*body.CustomDeviceId)
		}
		if body.MaxConcurrent != nil {
			if *body.MaxConcurrent >= 0 {
				dst.MaxConcurrent = *body.MaxConcurrent
			}
		}
		applyDeclaredAuthType(dst, body)
		return
	}

	if body.Name != nil {
		dst.Name = strings.TrimSpace(*body.Name)
	}
	if body.URL != nil {
		dst.URL = strings.TrimSpace(*body.URL)
	}
	if body.Username != nil {
		dst.Username = *body.Username
	}
	if body.Password != nil && *body.Password != "" {
		dst.Password = *body.Password
	}
	if body.ClearPassword != nil && *body.ClearPassword {
		dst.Password = ""
	}
	if body.APIKey != nil && *body.APIKey != "" {
		dst.APIKey = *body.APIKey
	}
	if body.PlaybackMode != nil {
		dst.PlaybackMode = strings.TrimSpace(*body.PlaybackMode)
	}
	applyLegacyDirectRedirectInput(dst, body)
	applyProxyImagesModeInput(dst, body.ProxyImagesMode)
	if body.SpoofClient != nil {
		dst.SpoofClient = strings.TrimSpace(*body.SpoofClient)
	}
	if body.UAProfileID != nil {
		dst.UAProfileID = strings.TrimSpace(*body.UAProfileID)
	}
	if body.FollowRedirects != nil {
		dst.FollowRedirects = *body.FollowRedirects
	}
	if body.ProxyID != nil {
		dst.ProxyID = strings.TrimSpace(*body.ProxyID)
	}
	if body.PriorityMetadata != nil {
		dst.PriorityMetadata = *body.PriorityMetadata
	}
	if body.PagedScan != nil {
		dst.PagedScan = *body.PagedScan
	}
	applyStreamingURLsInput(dst, body)
	if body.CustomUserAgent != nil {
		dst.CustomUserAgent = strings.TrimSpace(*body.CustomUserAgent)
	}
	if body.CustomClient != nil {
		dst.CustomClient = strings.TrimSpace(*body.CustomClient)
	}
	if body.CustomClientVersion != nil {
		dst.CustomClientVersion = strings.TrimSpace(*body.CustomClientVersion)
	}
	if body.CustomDeviceName != nil {
		dst.CustomDeviceName = strings.TrimSpace(*body.CustomDeviceName)
	}
	if body.CustomDeviceId != nil {
		dst.CustomDeviceId = strings.TrimSpace(*body.CustomDeviceId)
	}
	if body.MaxConcurrent != nil {
		if *body.MaxConcurrent >= 0 {
			dst.MaxConcurrent = *body.MaxConcurrent
		}
	}
	applyDeclaredAuthType(dst, body)
}

// applyLegacyDirectRedirectInput migrates the old redirect switch without
// changing followRedirects. A present playbackMode, including an empty value
// used to request inheritance, always wins over the legacy field.
func applyLegacyDirectRedirectInput(dst *UpstreamConfig, body adminUpstreamInput) {
	if body.PlaybackMode != nil || body.DirectRedirect == nil {
		return
	}
	if *body.DirectRedirect {
		dst.PlaybackMode = "redirect"
	} else if dst.PlaybackMode == "redirect" {
		// Turning off the legacy switch must be able to leave redirect mode
		// (revert to inheritance) when no explicit playbackMode was supplied.
		dst.PlaybackMode = ""
	}
}

// applyDeclaredAuthType makes an explicitly declared authType authoritative for
// which credential the upstream stores. The panel shows one credential kind at a
// time, so switching between them has to drop the other one: without this a
// switch leaves both stored, and validateUpstreamDraft rejects the draft for
// carrying an API key and a username/password at once — the panel cannot express
// "forget the API key", so the switch was impossible in either direction.
//
// It runs after the per-field writes so that the declared kind wins over a
// credential the request happens to carry as well.
func applyDeclaredAuthType(dst *UpstreamConfig, body adminUpstreamInput) {
	if body.AuthType == nil {
		return
	}
	switch strings.TrimSpace(*body.AuthType) {
	case "apiKey":
		dst.Username = ""
		dst.Password = ""
	case "password":
		dst.APIKey = ""
	}
}

func timeoutBounds(key string) (min, max int64, ok bool) {
	switch key {
	case "api", "global", "login", "healthCheck":
		return 1, maxTimeoutMillis, true
	case "retryJitterPercent":
		return 0, 50, true
	case "healthInterval":
		return 1, maxIntervalMillis, true
	case "searchGracePeriod", "metadataGracePeriod", "latestGracePeriod":
		return 0, maxGraceMillis, true
	default:
		return 0, 0, false
	}
}

func validateTimeoutOverride(key string, value int64) error {
	min, max, ok := timeoutBounds(key)
	if !ok {
		return &httpError{message: "未知的超时设置字段：" + key}
	}
	if value < min || value > max {
		return &httpError{message: fmt.Sprintf("timeouts.%s 必须介于 %d 和 %d 之间（毫秒），当前值 %d", key, min, max, value)}
	}
	return nil
}

// parseTimeoutInteger preserves the JSON number's exact representation so
// decimals and values beyond int64 cannot be truncated through float64.
func parseTimeoutInteger(raw json.RawMessage) (int64, bool) {
	value := strings.TrimSpace(string(raw))
	if value == "" || value == "null" {
		return 0, false
	}
	if strings.HasPrefix(value, `"`) {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return 0, false
		}
		value = strings.TrimSpace(text)
	}
	if value == "" {
		return 0, false
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, false
	}
	return parsed, true
}

func intToString(v int) string {
	return strconv.Itoa(v)
}
