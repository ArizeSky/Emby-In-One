package backend

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// upstreamHeaderTimeout bounds how long an upstream may take to start answering. Without
// it a streaming request to an upstream that accepted the connection and then went quiet
// held its goroutine until the client disconnected. It is deliberately generous: this
// transport is shared with the API requests and the fallback proxy, whose own client
// timeouts are normally much shorter.
const upstreamHeaderTimeout = 5 * time.Minute

var sharedTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          256,
	MaxIdleConnsPerHost:   64,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
	ResponseHeaderTimeout: upstreamHeaderTimeout,
	// Refuse link-local destinations (cloud instance metadata) while keeping
	// loopback and RFC1918 upstreams reachable.
	DialContext: upstreamTransportDialer(),
	// Disable automatic decompression to ensure we don't return decompressed bytes
	// with mismatching Content-Length headers back to the client.
	DisableCompression: true,
}

var lowSharedTransport = lowIdleTransport(sharedTransport)

func lowIdleTransport(base *http.Transport) *http.Transport {
	transport := base.Clone()
	transport.MaxIdleConns = 32
	transport.MaxIdleConnsPerHost = 8
	return transport
}

const recoveryDebounce = 30 * time.Second

func isUpstreamLoginPath(path string) bool {
	return path == "/Users/AuthenticateByName" || path == "/Users/Me"
}

type rawRequestBody struct {
	data        []byte
	contentType string
}

type UpstreamClient struct {
	mu               sync.RWMutex
	ID               string
	ServerIndex      int
	Name             string
	BaseURL          string
	StreamBaseURL    string   // effective stream base: first live entry of StreamBaseURLs
	StreamBaseURLs   []string // ordered stream bases: [0] primary, [1:] fallbacks
	Online           bool
	UserID           string
	AccessToken      string
	LastError        string
	Config           UpstreamConfig
	residentIdentity *residentIdentitySnapshot
	// Published atomically with token/UserID. Unknown legacy/test credentials
	// have zero compatibility metadata and cannot authenticate a strict attempt.
	authCompatibility  playbackIdentityAuth
	authGeneration     uint64
	serverKey          string
	httpClient         *http.Client
	transport          http.RoundTripper // per-client transport (shared or proxy-specific)
	logger             *Logger
	timeouts           TimeoutsConfig
	recoveryMu         sync.Mutex
	loginMu            sync.Mutex
	lastRecovery       time.Time
	forbiddenProbe     chan struct{}
	lastForbiddenProbe time.Time
	probeGeneration    uint64
	recoveryPool       *UpstreamPool
	wirePool           *UpstreamPool // ID source of a copy that must not recover logins
	onAuthError        func(c *UpstreamClient)
	// loginRetry is the in-memory failed-login backoff store this client commits
	// to (upstream_login_retry.go). Pool clients share the pool's registry so a
	// rebuild with the same config/identity keeps the running window; clients
	// built outside a pool fall back to the shared registry.
	loginRetry *upstreamLoginRetryRegistry
	// streamFailures tracks per-stream-base connect-level failure times for
	// liveness marking; guarded by mu. A base marked dead is skipped by
	// streamBaseCandidates until streamFailureCooldown passes.
	streamFailures map[string]time.Time
	// stalls counts consecutive list timeouts per endpoint (upstream_stall.go);
	// guarded by mu. A rebuilt client starts clean.
	stalls map[string]upstreamStall
}

type UpstreamPool struct {
	ids           *IDStore
	localServerID string
	// Register inventory writes while the client is still in the pool. Only
	// removal waits for them, after swapping clients and releasing mu.
	inventoryWrites map[string]*sync.WaitGroup
	startupProfile  string
	mu              sync.RWMutex
	clients         []*UpstreamClient
	logger          *Logger
	identity        *ClientIdentityService
	health          *healthCheckRunner
	// loginRetry holds failed-login backoff state across pool rebuilds. It is
	// memory-only and survives Reload/UA swaps so the same config and identity
	// continue their existing window instead of restarting the retry storm.
	loginRetry *upstreamLoginRetryRegistry
}

func NewUpstreamPool(cfg Config, logger *Logger) *UpstreamPool {
	identity := activeIdentityService()
	pool := &UpstreamPool{localServerID: cfg.Server.ID, startupProfile: cfg.Server.ResourceProfile, logger: logger, identity: identity, loginRetry: newUpstreamLoginRetryRegistry()}
	if identity != nil {
		identity.RegisterCaptureListener(pool.handleCapturedIdentity)
	}
	pool.Reload(cfg)
	return pool
}

func (p *UpstreamPool) LoginAll() {
	p.mu.RLock()
	clients := append([]*UpstreamClient(nil), p.clients...)
	p.mu.RUnlock()
	identity := p.identityService()
	for _, client := range clients {
		if client.IsOnline() {
			continue
		}
		if client.Config.SpoofClient == "passthrough" {
			if identity == nil || !identity.HasCapturedHeaders(client.serverKey) {
				if p.logger != nil {
					p.logger.Infof("[%s] Passthrough upstream skipped initial login — waiting for real client", client.Name)
				}
				continue
			}
		}
		client.Login(context.Background(), nil, identity)
	}
	if p.logger != nil {
		online := 0
		for _, client := range clients {
			if client.IsOnline() {
				online++
			}
		}
		p.logger.Infof("Go upstream login complete: %d/%d configured server(s) online", online, len(clients))
	}
}

func (p *UpstreamPool) Reload(cfg Config) {
	cfg.Server.ResourceProfile = p.startupProfile
	p.mu.RLock()
	oldClients := append([]*UpstreamClient(nil), p.clients...)
	p.mu.RUnlock()

	oldByID := make(map[string]*UpstreamClient, len(oldClients))
	for _, c := range oldClients {
		if c != nil {
			oldByID[c.ID] = c
		}
	}

	clients := make([]*UpstreamClient, 0, len(cfg.Upstream))
	retryStore := p.loginRetryRegistryStore()
	retryStore.timing.percent.Store(int32(cfg.Timeouts.RetryJitterPercent))
	for i, upstream := range cfg.Upstream {
		newClient := newUpstreamClient(cfg, upstream, i, p.logger)
		newClient.onAuthError = p.handleUpstreamAuthError
		newClient.recoveryPool = p
		// Each rebuilt client commits to the same pool registry, so a reload with
		// unchanged config/identity continues the existing backoff window while a
		// changed key starts a fresh one (upstream_login_retry.go).
		newClient.loginRetry = retryStore
		clients = append(clients, newClient)
	}
	p.mu.Lock()
	// Publish the exact generation observed under the same lock as recovery.
	for _, client := range clients {
		client.inheritLogin(oldByID[client.ID])
	}
	if p.identity == nil {
		p.identity = activeIdentityService()
	}
	p.clients = clients
	var removed []*sync.WaitGroup
	for id, writes := range p.inventoryWrites {
		if !slices.ContainsFunc(clients, func(c *UpstreamClient) bool { return c.ID == id }) {
			removed = append(removed, writes)
			delete(p.inventoryWrites, id)
		}
	}
	p.mu.Unlock()
	for _, writes := range removed {
		writes.Wait()
	}

	// Every reload builds fresh per-proxy transports, and once its client is replaced
	// nothing else holds a reference to the old one: its pooled connections stayed open
	// until IdleConnTimeout expired, so each config save left a set of idle sockets behind
	// for 90 seconds. The shared transport is excluded — it is shared with the fallback
	// proxy and outlives any single client.
	stillInUse := make(map[http.RoundTripper]bool, len(clients))
	for _, client := range clients {
		stillInUse[client.transport] = true
	}
	for _, old := range oldClients {
		if old == nil || old.transport == nil || old.transport == sharedTransport || old.transport == lowSharedTransport || stillInUse[old.transport] {
			continue
		}
		if closer, ok := old.transport.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}

	p.restartHealthChecks(cfg.Timeouts)
}

// requestAuthRecovery schedules the debounced recovery re-login. The cheap
// debounce check under the lock runs inline, so a burst of 401 answers does
// not spawn a goroutine per response; only the first answer in each debounce
// window pays for the spawn. The goroutine re-checks the debounce itself, so a
// racing spawn from another request still collapses there.
func (c *UpstreamClient) requestAuthRecovery(auth upstreamAuthSnapshot) {
	if c.onAuthError == nil {
		return
	}
	c.recoveryMu.Lock()
	within := time.Since(c.lastRecovery) < recoveryDebounce
	c.recoveryMu.Unlock()
	if within {
		return
	}
	if c.recoveryPool != nil {
		go c.recoveryPool.recoverUpstreamAuth(c, auth)
		return
	}
	go c.onAuthError(c)
}

func (p *UpstreamPool) handleUpstreamAuthError(c *UpstreamClient) {
	p.recoverUpstreamAuth(c, c.authSnapshot())
}

func (p *UpstreamPool) recoverUpstreamAuth(source *UpstreamClient, auth upstreamAuthSnapshot) {
	c := p.beginAuthRecovery(source, auth)
	if c == nil {
		return
	}
	if !p.canAttemptIdentityLogin(c) {
		if p.logger != nil {
			p.logger.Warnf("[%s] Upstream auth error but passthrough recovery skipped — waiting for real client", c.Name)
		}
		return
	}
	if p.logger != nil {
		p.logger.Warnf("[%s] Upstream auth error on normal request, triggering recovery re-login", c.Name)
	}
	c.Login(context.Background(), nil, p.identityService())
	if c.IsOnline() && p.logger != nil {
		p.logger.Infof("[%s] Recovery re-login succeeded", c.Name)
	}
}

// findProxy looks up a proxy by ID in the proxy list. Returns nil if not found or id is empty.
func findProxy(proxies []ProxyConfig, id string) *ProxyConfig {
	if id == "" {
		return nil
	}
	for i := range proxies {
		if proxies[i].ID == id {
			return &proxies[i]
		}
	}
	return nil
}

// redactProxyURLForLog keeps a proxy URL's scheme, host, path and query but
// never its userinfo, so a credential-bearing URL cannot reach the log intact
// even when it is too malformed to parse (the userinfo is stripped by hand in
// that case).
func redactProxyURLForLog(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if parsed, err := url.Parse(trimmed); err == nil && parsed.Host != "" {
		parsed.User = nil
		return parsed.String()
	}
	if at := strings.LastIndex(trimmed, "@"); at >= 0 {
		return "<redacted-userinfo>@" + trimmed[at+1:]
	}
	return "<unparsable-url>"
}

// buildProxyTransport creates an http.Transport that routes requests through the given proxy URL.
// Returns (transport, true) on success, or (blockedProxyTransport, false) on failure.
func buildProxyTransport(proxyURL string, logger *Logger, serverName string) (http.RoundTripper, bool) {
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		if logger != nil {
			// Both the URL and the parse error can carry the credentials (the
			// error embeds the raw URL); only redacted forms are logged.
			logger.Errorf("[%s] Invalid proxy URL %q: %s; refusing to connect without the proxy", serverName, redactProxyURLForLog(proxyURL), redactURLInError(err))
		}
		return blockedProxyTransport{}, false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		if logger != nil {
			logger.Errorf("[%s] Proxy URL must be http or https, got %q; refusing to connect without the proxy", serverName, parsed.Scheme)
		}
		return blockedProxyTransport{}, false
	}
	if parsed.Host == "" {
		if logger != nil {
			logger.Errorf("[%s] Proxy URL has no host; refusing to connect without the proxy", serverName)
		}
		return blockedProxyTransport{}, false
	}
	return &http.Transport{
		Proxy:                 http.ProxyURL(parsed),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: upstreamHeaderTimeout,
		DialContext:           upstreamTransportDialer(),
		DisableCompression:    true,
	}, true
}

func newUpstreamClient(cfg Config, upstream UpstreamConfig, index int, logger *Logger) *UpstreamClient {
	timeouts := cfg.Timeouts
	if timeouts.API == 0 {
		timeouts.API = 30000
	}
	if timeouts.Login == 0 {
		timeouts.Login = 30000
	}
	if timeouts.HealthCheck == 0 {
		timeouts.HealthCheck = 30000
	}
	baseURL := strings.TrimRight(upstream.URL, "/")
	streamBases := append([]string(nil), upstream.StreamingURLs...)
	if len(streamBases) == 0 {
		streamBases = []string{baseURL}
	}

	transport := upstreamTransport(cfg.Proxies, upstream, logger)
	if cfg.Server.ResourceProfile == lowProfile {
		if transport == sharedTransport {
			transport = lowSharedTransport
		} else if proxy, ok := transport.(*http.Transport); ok {
			transport = lowIdleTransport(proxy)
		}
	}
	client := &UpstreamClient{
		ID:             upstream.ID,
		ServerIndex:    index,
		Name:           upstream.Name,
		BaseURL:        baseURL,
		StreamBaseURL:  streamBases[0],
		StreamBaseURLs: streamBases,
		Config:         upstream,
		serverKey:      StableUpstreamKey(upstream),
		httpClient: &http.Client{
			Transport:     transport,
			Timeout:       time.Duration(timeouts.API) * time.Millisecond,
			CheckRedirect: nil,
		},
		transport:      transport,
		logger:         logger,
		timeouts:       timeouts,
		streamFailures: make(map[string]time.Time),
		// Standalone clients (admin validation drafts, test fixtures) still pass
		// through admission; a pool overwrites this pointer when it builds clients.
		loginRetry: sharedUpstreamLoginRetryRegistry,
	}
	// The template client never follows a redirect without projection. Every
	// request rebuilds its own policy from the purpose it is sent for, so this
	// default only covers a caller that reaches the template directly.
	client.httpClient.CheckRedirect = client.redirectPolicyFor(upstream.FollowRedirects, authModeNormal)
	if upstream.SpoofClient == "resident" {
		client.residentIdentity = residentSnapshotFromLibrary(upstream.UAProfileID)
	}
	return client
}

// streamFailureCooldown is how long a stream base stays marked dead after a
// connect-level failure or a failed liveness probe. Short enough that a flapped
// line recovers on the next request; long enough that a dead line is not
// retried on every segment.
const streamFailureCooldown = 60 * time.Second

// markStreamBaseFailed records a connect-level failure for one stream base.
func (c *UpstreamClient) markStreamBaseFailed(base string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.streamFailures == nil {
		c.streamFailures = make(map[string]time.Time)
	}
	c.streamFailures[base] = time.Now()
}

// markStreamBaseAlive clears the failure mark for one stream base. A successful
// request or liveness probe through the line proves it works again.
func (c *UpstreamClient) markStreamBaseAlive(base string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.streamFailures, base)
}

// streamBaseCandidates returns the stream bases in configured order, skipping
// those marked dead within the cooldown. When every base is marked dead the
// full ordered list is returned anyway: a wrong liveness verdict must never
// leave the upstream with no stream base at all.
func (c *UpstreamClient) streamBaseCandidates() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	bases := c.StreamBaseURLs
	if len(bases) == 0 {
		return []string{c.StreamBaseURL}
	}
	live := make([]string, 0, len(bases))
	for _, base := range bases {
		if failed, ok := c.streamFailures[base]; ok && time.Since(failed) < streamFailureCooldown {
			continue
		}
		live = append(live, base)
	}
	if len(live) == 0 {
		return append([]string(nil), bases...)
	}
	return live
}

func (p *UpstreamPool) GetClient(index int) *UpstreamClient {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if index < 0 || index >= len(p.clients) {
		return nil
	}
	return p.clients[index]
}

func (p *UpstreamPool) ClientByID(id string) *UpstreamClient {
	if id == "" {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, client := range p.clients {
		if client != nil && client.ID == id {
			return client
		}
	}
	return nil
}

func (p *UpstreamPool) ReconnectByID(id string) *UpstreamClient {
	client := p.ClientByID(id)
	if client == nil {
		return nil
	}
	identity := p.identityService()
	if !p.canAttemptIdentityLogin(client) {
		if p.logger != nil {
			p.logger.Infof("[%s] Manual reconnect skipped passthrough login — waiting for real client", client.Name)
		}
		return client
	}
	// Manual reconnect is admitted immediately even inside a backoff window; a
	// same-key attempt already in flight still deduplicates it.
	client.loginManual(context.Background(), nil, identity)
	return client
}

func (p *UpstreamPool) Reconnect(index int) *UpstreamClient {
	client := p.GetClient(index)
	if client == nil {
		return nil
	}
	identity := p.identityService()
	if !p.canAttemptIdentityLogin(client) {
		if p.logger != nil {
			p.logger.Infof("[%s] Manual reconnect skipped passthrough login — waiting for real client", client.Name)
		}
		return client
	}
	client.loginManual(context.Background(), nil, identity)
	return client
}

func (p *UpstreamPool) Clients() []*UpstreamClient {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*UpstreamClient, len(p.clients))
	for i, client := range p.clients {
		copyClient := client.snapshot()
		out[i] = &copyClient
	}
	return out
}

func (p *UpstreamPool) canAttemptIdentityLogin(client *UpstreamClient) bool {
	if client == nil {
		return false
	}
	switch client.Config.SpoofClient {
	case "passthrough":
		identity := p.identityService()
		return identity != nil && identity.HasCapturedHeaders(client.serverKey)
	case "resident":
		return client.residentIdentity != nil
	default:
		return true
	}
}

func (p *UpstreamPool) OnlineClients() []*UpstreamClient {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := []*UpstreamClient{}
	for _, client := range p.clients {
		if client.IsOnline() {
			out = append(out, client)
		}
	}
	return out
}

func (p *UpstreamPool) identityService() *ClientIdentityService {
	p.mu.RLock()
	identity := p.identity
	p.mu.RUnlock()
	if identity != nil {
		return identity
	}
	identity = activeIdentityService()
	if identity != nil {
		p.mu.Lock()
		if p.identity == nil {
			p.identity = identity
		}
		p.mu.Unlock()
	}
	return identity
}

func (p *UpstreamPool) handleCapturedIdentity(token string, headers http.Header) {
	go p.retryOfflinePassthrough(token, headers)
}

func (p *UpstreamPool) retryOfflinePassthrough(token string, headers http.Header) {
	_ = token
	identity := p.identityService()
	if identity == nil {
		return
	}
	p.mu.RLock()
	clients := append([]*UpstreamClient(nil), p.clients...)
	p.mu.RUnlock()
	for _, client := range clients {
		if client == nil || client.Config.SpoofClient != "passthrough" || client.IsOnline() {
			continue
		}
		client.loginWithHeaders(context.Background(), nil, identity, cloneHeader(headers))
	}
}

// ConfigSnapshot returns a copy of the client's locked upstream configuration.
// Callers that must bind an in-flight request to the account it was sent under
// use this instead of reading the mutable Config field directly.
func (c *UpstreamClient) ConfigSnapshot() UpstreamConfig {
	if c == nil {
		return UpstreamConfig{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Config
}

func (c *UpstreamClient) snapshot() UpstreamClient {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return UpstreamClient{
		ID:                c.ID,
		ServerIndex:       c.ServerIndex,
		Name:              c.Name,
		BaseURL:           c.BaseURL,
		StreamBaseURL:     c.StreamBaseURL,
		StreamBaseURLs:    append([]string(nil), c.StreamBaseURLs...),
		Online:            c.Online,
		UserID:            c.UserID,
		AccessToken:       c.AccessToken,
		authCompatibility: c.authCompatibility,
		authGeneration:    c.authGeneration,
		LastError:         c.LastError,
		Config:            c.Config,
		serverKey:         c.serverKey,
		httpClient:        c.httpClient,
		transport:         c.transport,
		logger:            c.logger,
		timeouts:          c.timeouts,
		residentIdentity:  c.residentIdentity,
		wirePool:          cmp.Or(c.recoveryPool, c.wirePool),
	}
}

func (c *UpstreamClient) IsOnline() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Online && c.AccessToken != "" && c.UserID != ""
}

func (c *UpstreamClient) Login(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService) {
	c.loginWithHeaders(ctx, reqCtx, identity, nil)
}

// loginWithHeaders is the compatibility entry for a login whose client identity
// is pinned by the caller (a captured identity that triggered a deferred retry).
// The one real network attempt and the retry admission live in
// upstream_login_retry.go; this wrapper only keeps the historical signature.
func (c *UpstreamClient) loginWithHeaders(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, override http.Header) {
	c.loginAutomaticWithOverride(ctx, reqCtx, identity, override)
}

func (c *UpstreamClient) RequestJSON(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, method, path string, params url.Values, body any) (any, error) {
	return c.requestJSON(ctx, reqCtx, identity, method, path, params, body, false)
}

func (c *UpstreamClient) getListJSON(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, path string, params url.Values) (any, error) {
	return c.requestJSON(ctx, reqCtx, identity, http.MethodGet, path, params, nil, true)
}

func (c *UpstreamClient) requestJSON(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, method, path string, params url.Values, body any, list bool) (any, error) {
	// Opt in at the JSON consumer so raw responses can share the connection pool.
	headers := c.requestHeaders(reqCtx, identity)
	if method != http.MethodHead && headers.Get("Range") == "" {
		headers.Set("Accept-Encoding", "gzip")
	}
	resp, err := c.doRequest(ctx, reqCtx, method, path, params, body, headers, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	reader := io.Reader(resp.Body)
	var compressed *gzip.Reader
	if resp.StatusCode != http.StatusPartialContent && strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		compressed, err = gzip.NewReader(resp.Body)
		if err == nil {
			defer compressed.Close()
			reader = compressed
		} else if success {
			return nil, err
		} else {
			reader = http.NoBody
		}
	}
	if !success {
		// The body is only echoed into the error message, so a bounded read is enough.
		// The structured error carries the status code so a scanner can branch on a
		// window-too-large 400 without string matching (plan §6.2).
		payload, _ := io.ReadAll(io.LimitReader(reader, 64*1024))
		return nil, &upstreamResponseError{StatusCode: resp.StatusCode, Method: method, Path: path, Detail: trimErrorDetail(payload)}
	}
	decoded, err := decodeUpstreamJSON(reader)
	if err != nil {
		return nil, err
	}
	if compressed != nil {
		// Consume the footer to check the checksum and release the connection.
		if _, err := io.Copy(io.Discard, compressed); err != nil {
			return nil, err
		}
	}
	// A bare array can signal partial results only through its header.
	if list && strings.EqualFold(resp.Header.Get("X-EIO-Results-Incomplete"), "true") {
		switch block := decoded.(type) {
		case map[string]any:
			block["EioIncompleteResults"] = true
		case []any:
			decoded = map[string]any{"Items": block, "EioIncompleteResults": true}
		}
	}
	return decoded, nil
}

func (c *UpstreamClient) Stream(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, path string, params url.Values, extraHeaders ...http.Header) (*http.Response, error) {
	snapshot := c.resolveIdentitySnapshot(reqCtx, identity, nil)
	return c.StreamWithIdentity(ctx, reqCtx, path, params, snapshot, extraHeaders...)
}

// StreamWithIdentity sends a media read with an identity resolved once for this
// playback request. The same snapshot must be passed to every manual follow of
// the response, so the upstream sees one client identity for the whole fetch
// instead of a captured value that may have moved in between.
func (c *UpstreamClient) StreamWithIdentity(ctx context.Context, reqCtx *RequestContext, path string, params url.Values, snapshot identitySnapshot, extraHeaders ...http.Header) (*http.Response, error) {
	return c.StreamMethodWithIdentity(ctx, reqCtx, http.MethodGet, path, params, snapshot, extraHeaders...)
}

// StreamMethodWithIdentity is StreamWithIdentity with the upstream method made
// explicit, for the one inbound method that must not be rewritten: a client HEAD
// probe. Go's ServeMux serves "GET /Videos/{itemId}/..." for HEAD too, and
// proxying that probe as a GET made the upstream stream the whole item for a
// response body net/http then discards. Only GET and HEAD reach this helper —
// the stream routes are GET patterns — and every other method keeps the
// historical GET behaviour.
func (c *UpstreamClient) StreamMethodWithIdentity(ctx context.Context, reqCtx *RequestContext, method, path string, params url.Values, snapshot identitySnapshot, extraHeaders ...http.Header) (*http.Response, error) {
	headers := cloneHeader(snapshot.Headers)
	// Transport headers are merged through the public allow-list: a Range or
	// Accept header may never replace the identity fields of the snapshot.
	for _, extra := range extraHeaders {
		mergePublicOutboundHeaders(headers, extra)
	}
	if method != http.MethodHead {
		method = http.MethodGet
	}
	return c.doRequest(ctx, reqCtx, method, path, params, nil, headers, true)
}

// resolveStreamRedirectTarget classifies a 3xx the upstream answered on a stream
// request. It returns the absolute target and whether this proxy must fetch it
// itself: a target on the proxy's own address would loop, and one on the
// upstream's own hosts would leak the upstream's address and identity to the
// client. Only a target on an unrelated host — the signed CDN link of a STRM
// source, typically — is safe to hand over. The target is reported in both cases.
func (c *UpstreamClient) resolveStreamRedirectTarget(resp *http.Response, proxyHost string) (string, bool) {
	location := strings.TrimSpace(resp.Header.Get("Location"))
	if location == "" {
		return "", true
	}
	var base *url.URL
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL
	}
	abs, err := resolveRedirectTarget(base, location)
	if err != nil || abs == nil || c.classifyOutboundTarget(abs) == outboundTargetRejected {
		return "", true
	}
	if proxyHost != "" && strings.EqualFold(abs.Host, proxyHost) {
		return abs.String(), true
	}
	for _, host := range c.selfHosts() {
		if strings.EqualFold(abs.Host, host) {
			return abs.String(), true
		}
	}
	return abs.String(), false
}

// fetchRedirectTarget retrieves one upstream redirect target through this
// proxy's own line. The target is taken as issued — the upstream built it for
// exactly this request — so the path and query stay as they are apart from a
// credential parameter that has to be refreshed from this hop's auth snapshot.
// Single hop on purpose: each response is returned as-is (ErrUseLastResponse),
// so the stream handler can re-evaluate every hop — an internal hop that
// bounces to an external CDN must still reach the player instead of being
// silently relayed from here.
//
// snapshot is the identity resolved once for the whole fetch. Reusing it is what
// keeps a same-origin follow from degrading to the Go default User-Agent after
// the first hop.
func (c *UpstreamClient) fetchRedirectTarget(ctx context.Context, reqCtx *RequestContext, rawURL string, snapshot identitySnapshot, transport http.Header) (*http.Response, error) {
	return c.fetchRedirectTargetMethod(ctx, reqCtx, http.MethodGet, rawURL, snapshot, transport)
}

// fetchRedirectTargetMethod is fetchRedirectTarget for a HEAD probe: every
// follow keeps the client's method, so a HEAD never turns into a GET mid-chain.
// Any method other than HEAD is sent as GET.
func (c *UpstreamClient) fetchRedirectTargetMethod(ctx context.Context, reqCtx *RequestContext, method, rawURL string, snapshot identitySnapshot, transport http.Header) (*http.Response, error) {
	if method != http.MethodHead {
		method = http.MethodGet
	}
	return c.sendOutboundHop(ctx, reqCtx, rawURL, outboundHop{
		Method:     method,
		Headers:    snapshot.Headers,
		Transport:  transport,
		Provenance: requestContextResourceQueryProvenance(reqCtx).deriveRedirect(rawURL, resourceQueryPrivateTokens(reqCtx, c.authSnapshot().AccessToken)...),
	})
}

// isSelfURL reports whether rawURL points at one of this upstream's own
// configured origins — scheme, host and effective port all matching — so its
// credentials may be attached. External/CDN targets return false, and so does a
// URL that only shares the host with a configured origin but arrives over a
// different scheme or port (plan §7.3: the trust set is the configured origins,
// not "same host").
func (c *UpstreamClient) isSelfURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	origin := canonicalURLOrigin(u)
	if origin == "" {
		return false
	}
	for _, base := range c.selfOrigins() {
		if origin == base {
			return true
		}
	}
	return false
}

// selfOrigins lists the canonical origins this upstream answers on, across its
// API base and its live stream bases. The proxy's own address is per-request and
// is passed to the redirect classifier separately.
func (c *UpstreamClient) selfOrigins() []string {
	c.mu.RLock()
	bases := append([]string{c.BaseURL, c.StreamBaseURL}, c.StreamBaseURLs...)
	c.mu.RUnlock()
	origins := make([]string, 0, len(bases))
	seen := map[string]bool{}
	for _, base := range bases {
		u, err := url.Parse(base)
		if err != nil || u.Host == "" {
			continue
		}
		origin := canonicalURLOrigin(u)
		if origin == "" || seen[origin] {
			continue
		}
		seen[origin] = true
		origins = append(origins, origin)
	}
	return origins
}

// canonicalURLOrigin renders a URL's origin with the scheme's default port made
// explicit, so http://h and http://h:80 are one origin and https://h and
// https://h:443 are another. A plaintext URL never canonicalises onto an HTTPS
// origin: the scheme is part of the identity.
func canonicalURLOrigin(u *url.URL) string {
	if u == nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		default:
			return ""
		}
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

// selfHosts lists the hosts this upstream answers on, across its API and stream
// bases. The proxy's own address is per-request and passed in separately.
func (c *UpstreamClient) selfHosts() []string {
	bases := append([]string{c.BaseURL}, c.streamBaseCandidates()...)
	hosts := make([]string, 0, len(bases))
	seen := map[string]bool{}
	for _, base := range bases {
		u, err := url.Parse(base)
		if err != nil || u.Host == "" || seen[u.Host] {
			continue
		}
		seen[u.Host] = true
		hosts = append(hosts, u.Host)
	}
	return hosts
}

// resolveRedirectTarget turns a possibly relative Location into an absolute URL,
// resolved against the request that produced it.
func resolveRedirectTarget(base *url.URL, location string) (*url.URL, error) {
	loc, err := url.Parse(location)
	if err != nil {
		return nil, err
	}
	if loc.IsAbs() {
		return loc, nil
	}
	if base == nil {
		return nil, errors.New("relative redirect target without a request URL")
	}
	return base.ResolveReference(loc), nil
}

func isRedirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// BuildURL prepares an upstream URL outside doRequest. It is used by the stream
// redirect path, whose client talks to the upstream directly, so it must apply
// exactly the same URL rules as a proxied request: identity normalization and one
// credential written from this snapshot.
func (c *UpstreamClient) BuildURL(path string, params url.Values, stream bool, reqCtx *RequestContext) (string, error) {
	return c.BuildURLForMode(path, params, stream, reqCtx, authModeNormal)
}

// BuildURLForMode is BuildURL with an explicit authentication mode.
func (c *UpstreamClient) BuildURLForMode(path string, params url.Values, stream bool, reqCtx *RequestContext, mode outboundAuthMode) (string, error) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if c.Config.SpoofClient == "resident" && c.residentIdentity == nil {
		return "", newResidentIdentityMissingError()
	}
	base := c.BaseURL
	if stream {
		// The redirect hands one URL to the client for the whole playback, so it
		// must be a line that currently answers: take the first live candidate.
		if candidates := c.streamBaseCandidates(); len(candidates) > 0 {
			base = candidates[0]
		} else {
			base = c.StreamBaseURL
		}
	}
	fullURL, err := parseUpstreamURL(base, path)
	if err != nil {
		return "", err
	}
	query := fullURL.Query()
	for key, values := range params {
		for _, value := range values {
			query.Add(key, value)
		}
	}
	auth := c.authSnapshot()
	if err := c.validatePlaybackAuth(reqCtx, auth); err != nil {
		return "", err
	}
	if mode == authModeNormal {
		headers := c.identityHeaders(reqCtx, activeIdentityService())
		if err := c.requireOutboundIdentity(reqCtx, headers); err != nil {
			return "", err
		}
		if c.projectClientIdentity(reqCtx) {
			projection := outboundClientProjection{headers: prepareOutboundHeaders(headers, reqCtx, auth, mode), request: reqCtx, auth: auth}
			projection.projectIdentityQuery(query)
		}
	}
	fullURL.RawQuery = query.Encode()

	businessPath := strings.TrimPrefix(fullURL.Path, urlPathPrefix(base))
	if businessPath == "" {
		businessPath = "/"
	}
	policy := resolveOutboundPolicy(businessPath, http.MethodGet, stream, mode, base)
	result, err := prepareOutboundURLWithReport(fullURL, reqCtx, auth, policy)
	if err != nil {
		return "", err
	}
	if _, err := c.wireGuard(reqCtx, auth).prepare(result.url, nil, nil); err != nil {
		return "", err
	}
	return result.url.String(), nil
}

func (c *UpstreamClient) doRequest(ctx context.Context, reqCtx *RequestContext, method, path string, params url.Values, body any, headers http.Header, stream bool) (*http.Response, error) {
	return c.doRequestForMode(ctx, reqCtx, method, path, params, body, headers, stream, authModeNormal)
}

// doRequestForMode is the single exit for every HTTP request this proxy makes to
// an upstream. It freezes one authentication snapshot per request and uses that
// same snapshot for the URL, the body and the authentication headers, so a user
// ID can never be paired with another login's token.
//
// For stream requests with fallback stream bases configured, a connect-level
// failure (DNS, TCP, TLS — anything that never produced a response) is retried
// against the next base. Any HTTP response, including a 4xx or 5xx, stops the
// attempts: the upstream answered, so the failure is not the line's.
func (c *UpstreamClient) doRequestForMode(ctx context.Context, reqCtx *RequestContext, method, path string, params url.Values, body any, headers http.Header, stream bool, mode outboundAuthMode) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if mode == "" {
		mode = authModeNormal
	}
	if c.Config.SpoofClient == "resident" && c.residentIdentity == nil {
		return nil, newResidentIdentityMissingError()
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if !stream {
		return c.doRequestOnce(ctx, reqCtx, method, path, params, body, headers, stream, mode, c.BaseURL)
	}

	bases := c.streamBaseCandidates()
	var lastErr error
	for _, base := range bases {
		resp, err := c.doRequestOnce(ctx, reqCtx, method, path, params, body, headers, stream, mode, base)
		if err == nil {
			c.markStreamBaseAlive(base)
			return resp, nil
		}
		lastErr = err
		// A cancelled request is the client going away, not a dead line; and a
		// preparation error never touched the network. Neither justifies a retry.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if _, isPrep := asPreparationError(err); isPrep {
			return nil, err
		}
		c.markStreamBaseFailed(base)
		if c.logger != nil {
			c.logger.Warnf("[%s] Stream base %s failed (%s); trying next fallback", c.Name, base, redactURLInError(err))
		}
	}
	return nil, lastErr
}

// doRequestOnce performs one outbound request against one base URL. It is the
// body of the pre-fallback doRequestForMode; every identity rule it applies is
// unchanged.
func (c *UpstreamClient) doRequestOnce(ctx context.Context, reqCtx *RequestContext, method, path string, params url.Values, body any, headers http.Header, stream bool, mode outboundAuthMode, base string) (*http.Response, error) {
	ctx = withOutboundTrace(ctx)
	if c.Config.SpoofClient == "resident" && c.residentIdentity == nil {
		return nil, newResidentIdentityMissingError()
	}
	auth := c.authSnapshot()
	if err := c.validatePlaybackAuth(reqCtx, auth); err != nil {
		return nil, err
	}
	if reqCtx != nil && reqCtx.Playback != nil {
		pinned := cloneHeader(reqCtx.Playback.Identity.Headers)
		mergePublicOutboundHeaders(pinned, headers)
		headers = pinned
	}
	if headers == nil {
		headers = c.identityHeaders(reqCtx, activeIdentityService())
	}
	c.applyResidentIdentity(headers)
	if err := c.requireOutboundIdentity(reqCtx, headers); err != nil {
		return nil, err
	}
	requestHeaders := prepareOutboundHeaders(headers, reqCtx, auth, mode)
	if stream {
		c.applyMediaAccept(requestHeaders)
	}
	policy := resolveOutboundPolicy(path, method, stream, mode, base)

	fullURL, err := parseUpstreamURL(base, path)
	if err != nil {
		return nil, err
	}
	query := fullURL.Query()
	for key, values := range params {
		for _, value := range values {
			query.Add(key, value)
		}
	}
	if mode == authModeNormal && c.projectClientIdentity(reqCtx) {
		projection := outboundClientProjection{headers: requestHeaders, request: reqCtx, auth: auth}
		projection.projectIdentityQuery(query)
		body = projection.projectIdentityBody(body)
	}
	fullURL.RawQuery = query.Encode()

	preparedURL, err := prepareOutboundURLWithReport(fullURL, reqCtx, auth, policy)
	if err != nil {
		c.scheduleRecoveryForPreparationError(err)
		return nil, err
	}

	preparedBody, bodyOutcome, err := prepareOutboundBodyWithReport(body, reqCtx, auth, policy)
	if err == nil {
		preparedBody, err = c.wireGuard(reqCtx, auth).prepare(preparedURL.url, requestHeaders, preparedBody)
	}
	if err != nil {
		c.scheduleRecoveryForPreparationError(err)
		return nil, err
	}

	var reader io.Reader
	bodyContentType := ""
	switch typed := preparedBody.(type) {
	case nil:
	case rawRequestBody:
		reader = bytes.NewReader(typed.data)
		bodyContentType = typed.contentType
	case *rawRequestBody:
		if typed != nil {
			reader = bytes.NewReader(typed.data)
			bodyContentType = typed.contentType
		}
	default:
		// The map decoder loses typed numbers, so an already-object body is
		// re-serialized directly rather than through the generic path.
		encoded, encodeErr := json.Marshal(preparedBody)
		if encodeErr != nil {
			return nil, encodeErr
		}
		reader = bytes.NewReader(encoded)
		bodyContentType = "application/json"
	}
	if reqCtx != nil {
		ctx = context.WithValue(ctx, requestContextKey{}, reqCtx)
	}
	request, err := http.NewRequestWithContext(ctx, method, preparedURL.url.String(), reader)
	if err != nil {
		return nil, err
	}
	if bodyContentType != "" && requestHeaders.Get("Content-Type") == "" {
		requestHeaders.Set("Content-Type", bodyContentType)
	}
	for key, values := range requestHeaders {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	suppressDefaultUserAgent(request.Header)
	config := c.ConfigSnapshot()
	// Every request carries the purpose it is sent for, because the redirect
	// policy has to refuse a password-login body that would cross origins. The
	// policy also decides per hop whether the target may see this upstream's
	// identity and credential at all, so it is rebuilt from the current
	// configuration instead of a client built before an admin change.
	redirectPolicy := c.redirectPolicyForMedia(config.FollowRedirects, mode, stream && isMediaFetchPath(path))
	if reqCtx != nil && reqCtx.Playback != nil && mode == authModeNormal {
		redirectPolicy = c.strictPlaybackRedirectPolicy(redirectPolicy, reqCtx, stream)
	}
	timeout := c.httpClient.Timeout
	if ctx.Value(fallbackDeadlineKey{}) == true {
		timeout = 0
	}
	if stream {
		// Timeout stays 0 on purpose: a stream is supposed to stay open for the length of a
		// film, and the overall deadline would cut long playback short. What is bounded is
		// the wait for response headers (transport-level, see upstreamHeaderTimeout)
		// and the request's own lifetime — the request carries the client's context, so a
		// client that goes away takes the upstream call with it.
		timeout = 0
		if config.DirectRedirect {
			// The stream handler decides per response what a redirect means: an
			// external target goes to the client, an internal one is fetched here.
			// The probe must therefore see the 3xx itself instead of net/http
			// following it transparently.
			redirectPolicy = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		}
	}
	client := &http.Client{Transport: c.diagnosticTransport(ctx, string(mode)), Timeout: timeout, CheckRedirect: redirectPolicy}
	if c.logger != nil {
		changed := preparedURL.changed
		if bodyOutcome.changed {
			changed = append(changed, carrierBody)
		}
		c.logger.Debugf("[%s] -> %s %s (stream=%v, changed=%s, body=%s)",
			c.Name, method, formatOutboundURLForLog(preparedURL.url.String()), stream,
			outboundChangeSummary(changed), bodyOutcome.support)
	}
	// This is a reverse proxy forwarding client requests to admin-configured upstream Emby
	// servers. The base URL (c.BaseURL/c.StreamBaseURL) is set by the administrator.
	// User-controlled path segments are inherent to proxy functionality.
	resp, doErr := client.Do(request) // CodeQL: intentional proxy forwarding to admin-configured upstream
	if doErr != nil {
		// net/http's redirect error includes the Location URL. Replace it before
		// any diagnostic output, not merely before returning it to the caller.
		if errors.Is(doErr, errUpstreamLoginRedirectUntrusted) {
			doErr = errUpstreamLoginRedirectUntrusted
		}
		if c.logger != nil {
			c.logger.Errorf("[%s] Request failed: %s %s: %s", c.Name, method,
				formatOutboundURLForLog(preparedURL.url.String()), redactURLInError(doErr))
		}
		// A refused password-login hop must not carry the target URL: net/http
		// wraps it in a *url.Error built from the external Location, and this
		// error reaches LastError, the admin API and the log.
		if errors.Is(doErr, errUpstreamLoginRedirectUntrusted) {
			return nil, errUpstreamLoginRedirectUntrusted
		}
		// net/http builds this error from the request URL, which for a stream
		// request carries the upstream token. Handlers surface upstream errors to
		// the client, so the wrapped message is redacted here rather than at each
		// of them; Unwrap keeps errors.Is/As working for cancellation checks.
		return nil, &redactedError{err: doErr}
	}
	if c.logger != nil {
		c.logger.Debugf("[%s] <- %s %s %d", c.Name, method, formatOutboundURLForLog(preparedURL.url.String()), resp.StatusCode)
	}
	if !isUpstreamLoginPath(path) {
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			c.requestAuthRecovery(auth)
		case http.StatusForbidden:
			c.probeForbidden(auth, requestHeaders)
		}
	}
	return resp, nil
}

// scheduleRecoveryForPreparationError handles a preparation error that never
// reached the upstream. A missing authentication state has no upstream response
// to trigger the existing authentication recovery, so the debounced recovery callback is
// scheduled here instead. Client-input errors and unclassified values never
// trigger a reconnect.
func (c *UpstreamClient) scheduleRecoveryForPreparationError(err error) {
	prep, ok := asPreparationError(err)
	if !ok || prep.Kind != "missing-upstream-auth-state" {
		return
	}
	c.requestAuthRecovery(c.authSnapshot())
}
