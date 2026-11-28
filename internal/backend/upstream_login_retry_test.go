package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// D. 上游认证退避的定向测试。所有夹具都是 loopback httptest 假上游，时钟走
// 合成实现，因此窗口、翻倍、429 的两种 Retry-After 格式和手动绕过都能确定性
// 验证，不需要真实等待。

// loginRetryClock 是可推进的合成时钟，供 registry.setNow 注入。
type loginRetryClock struct {
	mu  sync.Mutex
	now time.Time
}

func newLoginRetryClock(now time.Time) *loginRetryClock {
	return &loginRetryClock{now: now}
}

func (c *loginRetryClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *loginRetryClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// loginRetryTestUpstream 只答复登录/校验端点，并统计真实收到的尝试次数。
type loginRetryTestUpstream struct {
	server *httptest.Server
	hits   atomic.Int32
	status atomic.Int32
	// header 在计数并写状态码之前调用，用于按尝试注入 Retry-After 等响应头。
	header func(hits int32, w http.ResponseWriter)
	// block 非 nil 时，登录处理会等待它被关闭/写入一次，用于在途去重和迟到结果。
	block chan struct{}
	// started 在每次登录请求进入时收到一个信号（缓冲见 newLoginRetryTestUpstream）。
	started chan struct{}
}

func newLoginRetryTestUpstream(t *testing.T, status int) *loginRetryTestUpstream {
	t.Helper()
	u := &loginRetryTestUpstream{block: nil, started: make(chan struct{}, 16)}
	u.status.Store(int32(status))
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName", "/Users/Me":
		default:
			http.NotFound(w, r)
			return
		}
		u.hits.Add(1)
		select {
		case u.started <- struct{}{}:
		default:
		}
		if u.block != nil {
			<-u.block
		}
		if u.header != nil {
			u.header(u.hits.Load(), w)
		}
		if code := int(u.status.Load()); code != http.StatusOK {
			http.Error(w, "upstream rejected authentication", code)
			return
		}
		payload := map[string]any{"Id": "upstream-user"}
		if r.URL.Path == "/Users/AuthenticateByName" {
			payload = map[string]any{"AccessToken": "upstream-token", "User": payload}
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *loginRetryTestUpstream) URL() string { return u.server.URL }

// loginRetryCustomUpstream 构造一个 custom 身份模式的登录夹具：脱离任何配置池，
// 但仍走完整的 admission/重试状态机。
func loginRetryCustomUpstream(t *testing.T, upstream *loginRetryTestUpstream, clock *loginRetryClock) *UpstreamClient {
	t.Helper()
	client := newUpstreamClient(Config{}, UpstreamConfig{
		ID:              "login-retry-server",
		Name:            "Login Retry",
		URL:             upstream.URL(),
		Username:        "retry-user",
		Password:        "retry-password",
		SpoofClient:     "custom",
		CustomUserAgent: "TestClient/1.0",
	}, 0, nil)
	registry := newUpstreamLoginRetryRegistry()
	registry.setNow(clock.Now)
	client.loginRetry = registry
	return client
}

// loginRetryConfig 给 app 装一个上游列表，但不触发登录。
func loginRetryConfig(app *App, upstreams ...UpstreamConfig) Config {
	cfg := app.ConfigStore.Snapshot()
	cfg.Upstream = append([]UpstreamConfig(nil), upstreams...)
	return cfg
}

func loginRetryPasswordUpstream(name, id, url string) UpstreamConfig {
	return UpstreamConfig{
		ID:              id,
		Name:            name,
		URL:             url,
		Username:        "retry-user",
		Password:        "retry-password",
		SpoofClient:     "custom",
		CustomUserAgent: "TestClient/1.0",
	}
}

func loginRetryAPIKeyUpstream(name, id, url string) UpstreamConfig {
	return UpstreamConfig{
		ID:              id,
		Name:            name,
		URL:             url,
		APIKey:          "retry-api-key",
		SpoofClient:     "custom",
		CustomUserAgent: "TestClient/1.0",
	}
}

// TestUpstreamLoginRetryThreeCyclesMergeToOneLogin 是执行计划 D 的复现证据：
// 假上游密码登录固定 403 时，三次 runHealthCheckCycle 只允许一次真实登录。
func TestUpstreamLoginRetryThreeCyclesMergeToOneLogin(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	withTempApp(t, func(app *App, _ http.Handler) {
		clock := newLoginRetryClock(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC))
		app.Upstream.loginRetryRegistryStore().setNow(clock.Now)

		app.Upstream.Reload(loginRetryConfig(app, loginRetryPasswordUpstream("Retry", "up-1", upstream.URL())))
		app.Upstream.LoginAll()
		client := app.Upstream.GetClient(0)
		if client == nil {
			t.Fatal("upstream client missing")
		}
		if got := upstream.hits.Load(); got != 1 {
			t.Fatalf("startup login hits = %d, want 1", got)
		}

		for i := 0; i < 3; i++ {
			app.Upstream.runHealthCheckCycle(context.Background())
		}
		if got := upstream.hits.Load(); got != 1 {
			t.Fatalf("three health cycles produced %d login hits, want 1 (backoff not applied)", got)
		}
		status := client.loginRetryStatus(app.Identity)
		if status.Failures != 1 || status.Failure != "auth" {
			t.Fatalf("retry status = %#v, want one auth failure", status)
		}
		wantNext := clock.Now().Add(defaultUpstreamLoginRetryPolicy.AuthBase)
		if !status.NextAt.Equal(wantNext) {
			t.Fatalf("nextAt = %s, want %s (1min auth backoff)", status.NextAt, wantNext)
		}
		if client.IsOnline() {
			t.Fatal("client reported online after a rejected login")
		}
	})
}

// TestUpstreamLoginRetryWindowExpiresAndDoubles 验证窗口到期后才重试，并且连续
// 401/403 的间隔按 1min→2min→4min 翻倍。
func TestUpstreamLoginRetryWindowExpiresAndDoubles(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusUnauthorized)
	withTempApp(t, func(app *App, _ http.Handler) {
		clock := newLoginRetryClock(time.Date(2030, 2, 3, 4, 5, 6, 0, time.UTC))
		app.Upstream.loginRetryRegistryStore().setNow(clock.Now)
		app.Upstream.Reload(loginRetryConfig(app, loginRetryPasswordUpstream("Retry", "up-1", upstream.URL())))
		app.Upstream.LoginAll()
		client := app.Upstream.GetClient(0)
		if upstream.hits.Load() != 1 {
			t.Fatalf("startup hits = %d, want 1", upstream.hits.Load())
		}
		firstNext := clock.Now().Add(defaultUpstreamLoginRetryPolicy.AuthBase)

		// 窗口内：跳过。
		clock.Advance(defaultUpstreamLoginRetryPolicy.AuthBase - time.Second)
		app.Upstream.runHealthCheckCycle(context.Background())
		if upstream.hits.Load() != 1 {
			t.Fatalf("retry inside the window caused a real login (hits=%d)", upstream.hits.Load())
		}
		if status := client.loginRetryStatus(app.Identity); !status.NextAt.Equal(firstNext) {
			t.Fatalf("nextAt changed inside the window: %#v", status)
		}

		// 到期：真实试一次，间隔翻倍到 2 分钟。
		clock.Advance(2 * time.Second)
		app.Upstream.runHealthCheckCycle(context.Background())
		if upstream.hits.Load() != 2 {
			t.Fatalf("expired window hits = %d, want 2", upstream.hits.Load())
		}
		status := client.loginRetryStatus(app.Identity)
		if status.Failures != 2 {
			t.Fatalf("failures = %d, want 2", status.Failures)
		}
		if want := clock.Now().Add(2 * defaultUpstreamLoginRetryPolicy.AuthBase); !status.NextAt.Equal(want) {
			t.Fatalf("second nextAt = %s, want %s", status.NextAt, want)
		}

		// 再到期：翻倍到 4 分钟。
		clock.Advance(2*defaultUpstreamLoginRetryPolicy.AuthBase + time.Second)
		app.Upstream.runHealthCheckCycle(context.Background())
		if upstream.hits.Load() != 3 {
			t.Fatalf("third attempt hits = %d, want 3", upstream.hits.Load())
		}
		status = client.loginRetryStatus(app.Identity)
		if want := clock.Now().Add(4 * defaultUpstreamLoginRetryPolicy.AuthBase); !status.NextAt.Equal(want) {
			t.Fatalf("third nextAt = %s, want %s", status.NextAt, want)
		}
	})
}

// TestUpstreamLoginRetryRateLimitRetryAfter 覆盖 429 的秒数、HTTP-date、非法值和
// 上界夹取。非法 Retry-After 必须退回默认限流退避。
func TestUpstreamLoginRetryRateLimitRetryAfter(t *testing.T) {
	base := time.Date(2030, 3, 4, 5, 6, 7, 0, time.UTC)
	cases := []struct {
		name        string
		header      func(w http.ResponseWriter)
		wantDelay   time.Duration
		description string
	}{
		{
			name:      "seconds",
			header:    func(w http.ResponseWriter) { w.Header().Set("Retry-After", "7") },
			wantDelay: 7 * time.Second,
		},
		{
			name: "http-date",
			header: func(w http.ResponseWriter) {
				w.Header().Set("Retry-After", base.Add(10*time.Second).UTC().Format(http.TimeFormat))
			},
			wantDelay: 10 * time.Second,
		},
		{
			name:      "invalid falls back to default rate-limit backoff",
			header:    func(w http.ResponseWriter) { w.Header().Set("Retry-After", "soon") },
			wantDelay: defaultUpstreamLoginRetryPolicy.RateLimitBase,
		},
		{
			name:      "seconds clamp to the 30 minute maximum",
			header:    func(w http.ResponseWriter) { w.Header().Set("Retry-After", "999999999") },
			wantDelay: defaultUpstreamLoginRetryPolicy.RetryAfterMax,
		},
		{
			name:      "zero clamps to the one second minimum",
			header:    func(w http.ResponseWriter) { w.Header().Set("Retry-After", "0") },
			wantDelay: defaultUpstreamLoginRetryPolicy.RetryAfterMin,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newLoginRetryTestUpstream(t, http.StatusTooManyRequests)
			upstream.header = func(_ int32, w http.ResponseWriter) { tc.header(w) }
			clock := newLoginRetryClock(base)
			client := loginRetryCustomUpstream(t, upstream, clock)

			if !client.loginAutomatic(context.Background(), nil, nil) {
				t.Fatal("first attempt was not admitted")
			}
			if upstream.hits.Load() != 1 {
				t.Fatalf("hits = %d, want 1", upstream.hits.Load())
			}
			status := client.loginRetryStatus(nil)
			if status.Failure != "rate-limited" || status.Failures != 1 {
				t.Fatalf("status = %#v, want a rate-limited failure", status)
			}
			if want := base.Add(tc.wantDelay); !status.NextAt.Equal(want) {
				t.Fatalf("nextAt = %s, want %s (%s)", status.NextAt, want, tc.description)
			}
			// 窗口内自动重试被跳过。
			if client.loginAutomatic(context.Background(), nil, nil) {
				t.Fatal("automatic retry inside the 429 window was admitted")
			}
			if upstream.hits.Load() != 1 {
				t.Fatalf("hits after windowed retry = %d, want 1", upstream.hits.Load())
			}
		})
	}
}

// TestUpstreamLoginRetryManualAttemptBypassesWindow 验证手动入口在窗口内立即真实
// 试一次，同时与同键在途登录去重。
func TestUpstreamLoginRetryManualAttemptBypassesWindow(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	clock := newLoginRetryClock(time.Date(2030, 4, 5, 6, 7, 8, 0, time.UTC))
	client := loginRetryCustomUpstream(t, upstream, clock)

	if !client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("automatic attempt not admitted")
	}
	if client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("automatic retry inside the window was admitted")
	}
	if !client.loginManual(context.Background(), nil, nil) {
		t.Fatal("manual attempt inside the window was not admitted")
	}
	if got := upstream.hits.Load(); got != 2 {
		t.Fatalf("hits = %d, want 2 (one automatic + one manual)", got)
	}

	// 在途去重：慢登录没返回前，第二次手动尝试被跳过而不是排队。
	blocked := newLoginRetryTestUpstream(t, http.StatusForbidden)
	blocked.block = make(chan struct{})
	blockedClock := newLoginRetryClock(time.Date(2030, 4, 5, 6, 7, 8, 0, time.UTC))
	blockedClient := loginRetryCustomUpstream(t, blocked, blockedClock)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if !blockedClient.loginManual(context.Background(), nil, nil) {
			t.Error("first manual attempt was not admitted")
		}
	}()
	select {
	case <-blocked.started:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked login never reached the upstream")
	}
	if blockedClient.loginManual(context.Background(), nil, nil) {
		t.Fatal("second manual attempt was admitted while the same key was in flight")
	}
	close(blocked.block)
	wg.Wait()
	if got := blocked.hits.Load(); got != 1 {
		t.Fatalf("blocked upstream hits = %d, want 1", got)
	}
}

// TestUpstreamLoginRetryCapturedIdentityResetsWindow 验证捕获到新客户端身份后换键，
// 立即获得一次验证机会；同一身份仍受原窗口约束。
func TestUpstreamLoginRetryCapturedIdentityResetsWindow(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusUnauthorized)
	clock := newLoginRetryClock(time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC))
	client := newUpstreamClient(Config{}, UpstreamConfig{
		ID: "captured-server", Name: "Captured", URL: upstream.URL(),
		Username: "retry-user", Password: "retry-password", SpoofClient: "passthrough",
	}, 0, nil)
	registry := newUpstreamLoginRetryRegistry()
	registry.setNow(clock.Now)
	client.loginRetry = registry

	identityA := http.Header{}
	identityA.Set("User-Agent", "Emby/3.4.0 Android")
	identityA.Set("X-Emby-Client", "Emby for Android")
	identityA.Set("X-Emby-Device-Id", "device-A")
	identityB := http.Header{}
	identityB.Set("User-Agent", "Emby/3.4.0 Android")
	identityB.Set("X-Emby-Client", "Emby for Android")
	identityB.Set("X-Emby-Device-Id", "device-B")

	if !client.loginAutomaticWithOverride(context.Background(), nil, nil, identityA) {
		t.Fatal("first captured identity attempt not admitted")
	}
	if client.loginAutomaticWithOverride(context.Background(), nil, nil, identityA) {
		t.Fatal("same captured identity retried inside the window")
	}
	// 新身份：换键，窗口不继承。
	if !client.loginAutomaticWithOverride(context.Background(), nil, nil, identityB) {
		t.Fatal("captured identity change did not reset the retry window")
	}
	if got := upstream.hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2 (one per identity)", got)
	}

	keyA := client.upstreamLoginRetryKey(identitySnapshot{Headers: mergePassthroughHeaders(identityA)})
	keyB := client.upstreamLoginRetryKey(identitySnapshot{Headers: mergePassthroughHeaders(identityB)})
	if statusA := registry.status(keyA); statusA.Failures != 1 {
		t.Fatalf("identity A status = %#v, want one failure", statusA)
	}
	if statusB := registry.status(keyB); statusB.Failures != 1 {
		t.Fatalf("identity B status = %#v, want one failure", statusB)
	}
}

// TestUpstreamLoginRetryServersAreIsolated 验证两个上游各自退避，互不占用窗口。
func TestUpstreamLoginRetryServersAreIsolated(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	withTempApp(t, func(app *App, _ http.Handler) {
		clock := newLoginRetryClock(time.Date(2030, 6, 7, 8, 9, 10, 0, time.UTC))
		app.Upstream.loginRetryRegistryStore().setNow(clock.Now)
		app.Upstream.Reload(loginRetryConfig(app,
			loginRetryPasswordUpstream("Retry A", "up-a", upstream.URL()),
			loginRetryPasswordUpstream("Retry B", "up-b", upstream.URL()),
		))
		app.Upstream.LoginAll()
		if got := upstream.hits.Load(); got != 2 {
			t.Fatalf("startup hits = %d, want 2 (one per server)", got)
		}
		for i := 0; i < 3; i++ {
			app.Upstream.runHealthCheckCycle(context.Background())
		}
		if got := upstream.hits.Load(); got != 2 {
			t.Fatalf("health cycles produced %d hits, want 2 — per-server isolation broken", got)
		}
		for index := 0; index < 2; index++ {
			status := app.Upstream.GetClient(index).loginRetryStatus(app.Identity)
			if status.Failures != 1 || status.Failure != "auth" {
				t.Fatalf("server %d status = %#v, want one auth failure", index, status)
			}
		}
	})
}

// TestUpstreamLoginRetryAPIKeyPath 覆盖 API key 校验路径的同一退避行为。
func TestUpstreamLoginRetryAPIKeyPath(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusUnauthorized)
	withTempApp(t, func(app *App, _ http.Handler) {
		clock := newLoginRetryClock(time.Date(2030, 7, 8, 9, 10, 11, 0, time.UTC))
		app.Upstream.loginRetryRegistryStore().setNow(clock.Now)
		app.Upstream.Reload(loginRetryConfig(app, loginRetryAPIKeyUpstream("Retry Key", "up-key", upstream.URL())))
		app.Upstream.LoginAll()
		if got := upstream.hits.Load(); got != 1 {
			t.Fatalf("API key validation hits = %d, want 1", got)
		}
		for i := 0; i < 3; i++ {
			app.Upstream.runHealthCheckCycle(context.Background())
		}
		if got := upstream.hits.Load(); got != 1 {
			t.Fatalf("health cycles produced %d API key hits, want 1", got)
		}
		if status := app.Upstream.GetClient(0).loginRetryStatus(app.Identity); status.Failures != 1 {
			t.Fatalf("API key retry status = %#v, want one failure", status)
		}
	})
}

// TestUpstreamLoginRetryRunnerRestartKeepsWindow 验证健康 runner 重启不会清空
// 内存窗口：重启后第一轮 cycle 仍被跳过。
func TestUpstreamLoginRetryRunnerRestartKeepsWindow(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	withTempApp(t, func(app *App, _ http.Handler) {
		clock := newLoginRetryClock(time.Date(2030, 8, 9, 10, 11, 12, 0, time.UTC))
		app.Upstream.loginRetryRegistryStore().setNow(clock.Now)
		app.Upstream.Reload(loginRetryConfig(app, loginRetryPasswordUpstream("Retry", "up-1", upstream.URL())))
		app.Upstream.LoginAll()
		if upstream.hits.Load() != 1 {
			t.Fatalf("startup hits = %d, want 1", upstream.hits.Load())
		}

		app.Upstream.stopHealthChecks()
		app.Upstream.restartHealthChecks(TimeoutsConfig{HealthInterval: 20})
		// 让新 runner 至少跑到一轮 cycle；窗口内不得产生真实登录。
		waitForCondition(t, 2*time.Second, func() bool {
			return app.Upstream.GetClient(0) != nil && liveHealthCheckRunnerCount() > 0
		}, "restarted health runner to be live")
		time.Sleep(100 * time.Millisecond)
		app.Upstream.stopHealthChecks()
		if got := upstream.hits.Load(); got != 1 {
			t.Fatalf("runner restart produced %d login hits, want 1", got)
		}
		if !waitForHealthRunners(t, 0) {
			t.Fatalf("%d health runner(s) leaked", healthRunnerCount())
		}

		// 显式调用新 runner 的 cycle 也被同一窗口拦截。
		app.Upstream.runHealthCheckCycle(context.Background())
		if got := upstream.hits.Load(); got != 1 {
			t.Fatalf("cycle after runner restart produced %d login hits, want 1", got)
		}
	})
}

// TestUpstreamLoginRetryPoolReloadKeepsWindow 验证配置池重建：同配置/同身份续用
// 窗口，凭据变化才换键并允许重新验证。
func TestUpstreamLoginRetryPoolReloadKeepsWindow(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	withTempApp(t, func(app *App, _ http.Handler) {
		clock := newLoginRetryClock(time.Date(2030, 9, 10, 11, 12, 13, 0, time.UTC))
		app.Upstream.loginRetryRegistryStore().setNow(clock.Now)

		first := loginRetryConfig(app, loginRetryPasswordUpstream("Retry", "up-1", upstream.URL()))
		app.Upstream.Reload(first)
		app.Upstream.LoginAll()
		if upstream.hits.Load() != 1 {
			t.Fatalf("startup hits = %d, want 1", upstream.hits.Load())
		}

		// 仅显示名变化：不是认证配置变化，窗口续用。
		renamedCfg := first
		renamedCfg.Upstream = append([]UpstreamConfig(nil), first.Upstream...)
		renamedCfg.Upstream[0].Name = "Retry Renamed"
		app.Upstream.Reload(renamedCfg)
		app.Upstream.runHealthCheckCycle(context.Background())
		if got := upstream.hits.Load(); got != 1 {
			t.Fatalf("reload with a display-name change produced %d hits, want 1 (window should continue)", got)
		}
		if got := app.Upstream.GetClient(0).loginRetryStatus(app.Identity).Failures; got != 1 {
			t.Fatalf("reloaded client failures = %d, want the existing window (1)", got)
		}

		// 凭据变化：换键，允许立即重新验证。
		changedCfg := first
		changedCfg.Upstream = append([]UpstreamConfig(nil), first.Upstream...)
		changedCfg.Upstream[0].Password = "rotated-password"
		app.Upstream.Reload(changedCfg)
		app.Upstream.runHealthCheckCycle(context.Background())
		if got := upstream.hits.Load(); got != 2 {
			t.Fatalf("credential change produced %d hits, want 2 (new key must allow validation)", got)
		}
		if status := app.Upstream.GetClient(0).loginRetryStatus(app.Identity); status.Failures != 1 {
			t.Fatalf("new-key status = %#v, want a fresh single failure", status)
		}
	})
}

// TestUpstreamLoginRetryLateResultDoesNotTouchNewKey 验证旧 client 的迟到登录结果
// 只结算它自己的键，不会把新配置/新身份的窗口推后。
func TestUpstreamLoginRetryLateResultDoesNotTouchNewKey(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	upstream.block = make(chan struct{})
	withTempApp(t, func(app *App, _ http.Handler) {
		clock := newLoginRetryClock(time.Date(2030, 10, 11, 12, 13, 14, 0, time.UTC))
		app.Upstream.loginRetryRegistryStore().setNow(clock.Now)

		oldCfg := loginRetryConfig(app, loginRetryPasswordUpstream("Retry", "up-1", upstream.URL()))
		app.Upstream.Reload(oldCfg)
		oldClient := app.Upstream.GetClient(0)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			app.Upstream.LoginAll()
		}()
		select {
		case <-upstream.started:
		case <-time.After(5 * time.Second):
			t.Fatal("old login never reached the upstream")
		}

		// 旧登录在途时替换配置与凭据：新 client 使用新键。
		newCfg := oldCfg
		newCfg.Upstream = append([]UpstreamConfig(nil), oldCfg.Upstream...)
		newCfg.Upstream[0].Password = "rotated-password"
		app.Upstream.Reload(newCfg)
		newClient := app.Upstream.GetClient(0)
		if newClient == oldClient {
			t.Fatal("reload did not build a new client")
		}

		close(upstream.block)
		wg.Wait()

		if got := oldClient.loginRetryStatus(app.Identity).Failures; got != 1 {
			t.Fatalf("old client failures = %d, want 1", got)
		}
		if got := newClient.loginRetryStatus(app.Identity).Failures; got != 0 {
			t.Fatalf("new key inherited the old client's late failure: %#v", newClient.loginRetryStatus(app.Identity))
		}
		// 新键窗口为空，自动路径必须立即允许一次真实尝试。
		app.Upstream.runHealthCheckCycle(context.Background())
		if got := upstream.hits.Load(); got != 2 {
			t.Fatalf("hits = %d, want 2 (late old result must not block the new key)", got)
		}
	})
}

// TestUpstreamLoginRetryCancellationDoesNotAccumulate 验证父请求/runner 取消不累加
// 拒绝次数，后续正常尝试仍被允许。
func TestUpstreamLoginRetryCancellationDoesNotAccumulate(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	clock := newLoginRetryClock(time.Date(2030, 11, 12, 13, 14, 15, 0, time.UTC))
	client := loginRetryCustomUpstream(t, upstream, clock)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if !client.loginAutomatic(canceledCtx, nil, nil) {
		t.Fatal("canceled attempt should still be admitted (then classified as canceled)")
	}
	status := client.loginRetryStatus(nil)
	if status.Failures != 0 || !status.NextAt.IsZero() {
		t.Fatalf("canceled attempt accumulated a rejection: %#v", status)
	}
	if got := upstream.hits.Load(); got != 0 {
		t.Fatalf("canceled attempt reached the upstream %d time(s)", got)
	}

	// 取消不产生窗口：下一次正常自动尝试必须被准入。
	if !client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("normal attempt after cancellation was blocked")
	}
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("hits after canceled attempt = %d, want 1", got)
	}
	if status := client.loginRetryStatus(nil); status.Failures != 1 {
		t.Fatalf("auth failure after cancellation = %#v, want one failure", status)
	}
}

// TestUpstreamLoginRetryNoIdentityDoesNotAccumulate 验证 passthrough 无可用身份时
// 不发请求、不进入退避；捕获身份后立刻能真正登录。
func TestUpstreamLoginRetryNoIdentityDoesNotAccumulate(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusOK)
	clock := newLoginRetryClock(time.Date(2030, 12, 13, 14, 15, 16, 0, time.UTC))
	client := newUpstreamClient(Config{}, UpstreamConfig{
		ID: "passthrough-server", Name: "Passthrough", URL: upstream.URL(),
		Username: "retry-user", Password: "retry-password", SpoofClient: "passthrough",
	}, 0, nil)
	client.loginRetry = newUpstreamLoginRetryRegistry()
	client.loginRetry.setNow(clock.Now)

	if client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("login without a captured identity should be skipped, not attempted")
	}
	if got := upstream.hits.Load(); got != 0 {
		t.Fatalf("no-identity login hit the upstream %d time(s)", got)
	}
	identity := http.Header{}
	identity.Set("User-Agent", "Emby/3.4.0 Android")
	identity.Set("X-Emby-Client", "Emby for Android")
	identity.Set("X-Emby-Device-Id", "device-captured")
	if !client.loginAutomaticWithOverride(context.Background(), nil, nil, identity) {
		t.Fatal("captured identity attempt was not admitted")
	}
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("captured identity hits = %d, want 1", got)
	}
	if !client.IsOnline() {
		t.Fatalf("captured identity login did not come online: %s", client.snapshot().LastError)
	}
}

// TestAdminUpstreamListExposesSafeLoginRetryFields 验证管理端 DTO 只暴露安全字段：
// 失败类别和下次可能尝试时间，不含凭据。
func TestAdminUpstreamListExposesSafeLoginRetryFields(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	// 管理端列表读的是 ConfigStore 快照，所以上游必须写进启动配置，而不是只在
	// 运行时 Reload 进池子：否则列表为空，DTO 字段根本取不到。
	config := fmt.Sprintf(`server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "proxy"
timeouts:
  api: 30000
  global: 15000
  login: 10000
  healthCheck: 10000
  healthInterval: 60000
proxies: []
upstream:
  - name: "Retry"
    id: "up-1"
    url: %q
    username: "retry-user"
    password: "retry-password"
`, upstream.URL())
	withTempAppConfig(t, testConfigWithDefaultSpoofCustom(config), func(app *App, handler http.Handler) {
		clock := newLoginRetryClock(time.Date(2031, 1, 2, 3, 4, 5, 0, time.UTC))
		registry := app.Upstream.loginRetryRegistryStore()
		registry.setNow(clock.Now)
		// NewApp 的启动登录发生在注入合成时钟之前。清空状态后按合成时钟重跑一次，
		// 让 DTO 的时间断言只依赖注入时钟，不依赖启动耗时。
		registry.mu.Lock()
		registry.states = make(map[string]*upstreamLoginRetryState)
		registry.mu.Unlock()
		app.Upstream.LoginAll()

		token := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodGet, "/admin/api/upstream", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("admin upstream list status = %d body=%s", rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "retry-password") {
			t.Fatal("admin upstream list leaked the upstream password")
		}
		var list []map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
			t.Fatalf("unmarshal upstream list: %v", err)
		}
		if len(list) != 1 {
			t.Fatalf("upstream list length = %d, want 1", len(list))
		}
		if got := list[0]["loginRetryFailure"]; got != "auth" {
			t.Fatalf("loginRetryFailure = %#v, want auth", got)
		}
		rawNext, ok := list[0]["loginRetryNextAt"].(string)
		if !ok || rawNext == "" {
			t.Fatalf("loginRetryNextAt = %#v, want an RFC3339 timestamp", list[0]["loginRetryNextAt"])
		}
		nextAt, err := time.Parse(time.RFC3339, rawNext)
		if err != nil {
			t.Fatalf("loginRetryNextAt %q is not RFC3339: %v", rawNext, err)
		}
		if want := clock.Now().Add(defaultUpstreamLoginRetryPolicy.AuthBase); !nextAt.Equal(want) {
			t.Fatalf("loginRetryNextAt = %s, want %s", nextAt, want)
		}
	})
}

// TestUpstreamLoginRetryBackoffPolicyBounds 直接锁定期望的退避策略边界，防止常量
// 被无意改短或改长。
func TestUpstreamLoginRetryBackoffPolicyBounds(t *testing.T) {
	policy := defaultUpstreamLoginRetryPolicy
	if got := boundedExponential(policy.AuthBase, policy.AuthMax, 1); got != time.Minute {
		t.Fatalf("auth first delay = %s, want 1min", got)
	}
	if got := boundedExponential(policy.AuthBase, policy.AuthMax, 3); got != 4*time.Minute {
		t.Fatalf("auth third delay = %s, want 4min", got)
	}
	if got := boundedExponential(policy.AuthBase, policy.AuthMax, 64); got != 30*time.Minute {
		t.Fatalf("auth cap = %s, want 30min", got)
	}
	if got := boundedExponential(policy.UnavailableBase, policy.UnavailableMax, 1); got != 15*time.Second {
		t.Fatalf("network first delay = %s, want 15s", got)
	}
	if got := boundedExponential(policy.UnavailableBase, policy.UnavailableMax, 64); got != 5*time.Minute {
		t.Fatalf("network cap = %s, want 5min", got)
	}
	if got := clampRetryDuration(time.Hour, policy.RetryAfterMin, policy.RetryAfterMax); got != 30*time.Minute {
		t.Fatalf("retry-after cap = %s, want 30min", got)
	}
	if got := clampRetryDuration(0, policy.RetryAfterMin, policy.RetryAfterMax); got != time.Second {
		t.Fatalf("retry-after floor = %s, want 1s", got)
	}
}

// D. 退避状态容量边界的确定性测试。合成时钟 + 本进程假上游，不依赖真实等待。
// 修复前：表满时新键先参与裁剪（空时间戳被当作最久未用淘汰），随后的 settle 找
// 不到已接纳状态，新键首个 403 不落窗口。

// loginRetryCapacityFillerKey 生成容量填充键，下标越小越久未用。
func loginRetryCapacityFillerKey(index int) string {
	return fmt.Sprintf("capacity-filler-%03d", index)
}

// seedLoginRetryCapacityFill 直接填满 registry，模拟长期运行后状态表已达上限。
// 所有条目都不在途，lastUsedAt 都在 TTL 内，因此只有容量规则能腾出位置；
// lastUsedAt 与 useSeq 都随下标递增，最久未用的是 capacity-filler-000。
func seedLoginRetryCapacityFill(registry *upstreamLoginRetryRegistry, now time.Time, count int) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for i := 0; i < count; i++ {
		key := loginRetryCapacityFillerKey(i)
		registry.useSeq++
		// Filler 0 is the oldest entry (and the expected prune victim): every
		// higher index is one step more recently used.
		registry.states[key] = &upstreamLoginRetryState{
			key:        key,
			lastUsedAt: now.Add(-time.Duration(count-i) * 10 * time.Second),
			useSeq:     registry.useSeq,
		}
	}
}

func loginRetryRegistryLen(registry *upstreamLoginRetryRegistry) int {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return len(registry.states)
}

func loginRetryRegistryHasKey(registry *upstreamLoginRetryRegistry, key string) bool {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return registry.states[key] != nil
}

// TestUpstreamLoginRetryRegistryAtCapacity 复现并锁定 D 审查的容量边界：状态表
// 已有 256 个未过期且不在途的键时，新键的首个 403 仍必须写入 failures=1 和
// nextAt=now+AuthBase 的窗口。
func TestUpstreamLoginRetryRegistryAtCapacity(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	clock := newLoginRetryClock(time.Date(2031, 2, 3, 4, 5, 6, 0, time.UTC))
	client := loginRetryCustomUpstream(t, upstream, clock)
	registry := client.loginRetryStore()
	seedLoginRetryCapacityFill(registry, clock.Now(), upstreamLoginRetryStateLimit)
	if got := loginRetryRegistryLen(registry); got != upstreamLoginRetryStateLimit {
		t.Fatalf("seeded registry length = %d, want %d", got, upstreamLoginRetryStateLimit)
	}

	if !client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("first attempt for a new key was not admitted at capacity")
	}
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
	status := client.loginRetryStatus(nil)
	if status.Failures != 1 || status.Failure != "auth" {
		t.Fatalf("status = %#v, want the first 403 recorded as one auth failure", status)
	}
	if want := clock.Now().Add(defaultUpstreamLoginRetryPolicy.AuthBase); !status.NextAt.Equal(want) {
		t.Fatalf("nextAt = %s, want %s (first 403 must open the window)", status.NextAt, want)
	}

	// 表满时只淘汰最久未用的旧键；新键保留，表仍然有界。
	if got := loginRetryRegistryLen(registry); got != upstreamLoginRetryStateLimit {
		t.Fatalf("registry length after capacity admission = %d, want %d", got, upstreamLoginRetryStateLimit)
	}
	if loginRetryRegistryHasKey(registry, loginRetryCapacityFillerKey(0)) {
		t.Fatal("least recently used filler key survived capacity pruning")
	}
	newKey := client.upstreamLoginRetryKey(client.resolveIdentitySnapshot(nil, nil, nil))
	if !loginRetryRegistryHasKey(registry, newKey) {
		t.Fatalf("new key %q was evicted by capacity pruning", newKey)
	}
	// 窗口内自动尝试被拦截，证明首个拒绝确实写进了窗口。
	if client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("automatic retry inside the recorded window was admitted")
	}
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("windowed retry produced %d upstream hits, want 1", got)
	}
}

// TestUpstreamLoginRetryRegistryAtCapacityProtectsInFlightAndWindow 验证容量裁剪
// 不淘汰在途键和未到期窗口键：在途键的迟到结果仍能结算，窗口键的 nextAt 不变。
func TestUpstreamLoginRetryRegistryAtCapacityProtectsInFlightAndWindow(t *testing.T) {
	clock := newLoginRetryClock(time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC))
	registry := newUpstreamLoginRetryRegistry()
	registry.setNow(clock.Now)
	now := clock.Now()

	// 未到期窗口键：接纳后结算一次 403。
	windowedKey := "capacity-windowed"
	windowedTicket, admitted := registry.admit(windowedKey, upstreamLoginAttemptAutomatic)
	if !admitted {
		t.Fatal("windowed key was not admitted")
	}
	windowedTicket.settle(classifyUpstreamLoginStatus(http.StatusForbidden, nil))
	wantWindowedNext := now.Add(defaultUpstreamLoginRetryPolicy.AuthBase)
	if status := registry.status(windowedKey); status.Failures != 1 || !status.NextAt.Equal(wantWindowedNext) {
		t.Fatalf("windowed key status = %#v, want one auth failure at %s", status, wantWindowedNext)
	}

	// 补满其余普通条目，再留一个在途旧键，让表恰好达到上限。
	seedLoginRetryCapacityFill(registry, now, upstreamLoginRetryStateLimit-2)
	inflightKey := "capacity-inflight"
	inflightTicket, admitted := registry.admit(inflightKey, upstreamLoginAttemptManual)
	if !admitted {
		t.Fatal("in-flight key was not admitted")
	}
	if got := loginRetryRegistryLen(registry); got != upstreamLoginRetryStateLimit {
		t.Fatalf("registry length before newcomer = %d, want %d", got, upstreamLoginRetryStateLimit)
	}

	// 表满时接纳新键：只能淘汰最久未用的普通键。
	newcomerKey := "capacity-newcomer"
	newcomerTicket, admitted := registry.admit(newcomerKey, upstreamLoginAttemptAutomatic)
	if !admitted {
		t.Fatal("newcomer key was not admitted at capacity")
	}
	if got := loginRetryRegistryLen(registry); got != upstreamLoginRetryStateLimit {
		t.Fatalf("registry length after newcomer = %d, want %d", got, upstreamLoginRetryStateLimit)
	}
	for _, key := range []string{windowedKey, inflightKey, newcomerKey} {
		if !loginRetryRegistryHasKey(registry, key) {
			t.Fatalf("capacity pruning evicted protected key %q", key)
		}
	}
	if loginRetryRegistryHasKey(registry, loginRetryCapacityFillerKey(0)) {
		t.Fatal("least recently used filler survived capacity pruning")
	}
	if status := registry.status(windowedKey); status.Failures != 1 || !status.NextAt.Equal(wantWindowedNext) {
		t.Fatalf("windowed key changed under capacity pruning: %#v", status)
	}

	// 在途旧键的结果仍能结算并写入窗口，不因裁剪丢失。
	settled := inflightTicket.settle(classifyUpstreamLoginStatus(http.StatusForbidden, nil))
	if settled.Failures != 1 || settled.Failure != "auth" {
		t.Fatalf("in-flight ticket settlement = %#v, want one auth failure", settled)
	}
	if !loginRetryRegistryHasKey(registry, inflightKey) {
		t.Fatal("in-flight key missing from the registry after settlement")
	}
	if status := newcomerTicket.settle(classifyUpstreamLoginStatus(http.StatusForbidden, nil)); status.Failures != 1 {
		t.Fatalf("newcomer settlement = %#v, want one auth failure", status)
	}
}

// TestUpstreamLoginRetryRegistryAtCapacityManualRetryAndExpiry 覆盖表满接纳后的
// 边界行为：手动重连在窗口内仍立即尝试；窗口到期后自动路径重试一次并重新进入
// 退避；成功登录把窗口清零。
func TestUpstreamLoginRetryRegistryAtCapacityManualRetryAndExpiry(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	clock := newLoginRetryClock(time.Date(2031, 4, 5, 6, 7, 8, 0, time.UTC))
	client := loginRetryCustomUpstream(t, upstream, clock)
	registry := client.loginRetryStore()
	seedLoginRetryCapacityFill(registry, clock.Now(), upstreamLoginRetryStateLimit)

	if !client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("first attempt at capacity was not admitted")
	}
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("first attempt hits = %d, want 1", got)
	}
	// 窗口内自动尝试被跳过。
	if client.loginAutomatic(context.Background(), nil, nil) || upstream.hits.Load() != 1 {
		t.Fatalf("automatic retry inside the window was not skipped (hits=%d)", upstream.hits.Load())
	}

	// 手动重连在窗口内仍立即真实尝试一次，失败次数累加、窗口按 2 分钟重设。
	if !client.loginManual(context.Background(), nil, nil) {
		t.Fatal("manual reconnect inside the window was not admitted")
	}
	if got := upstream.hits.Load(); got != 2 {
		t.Fatalf("manual retry hits = %d, want 2", got)
	}
	status := client.loginRetryStatus(nil)
	if status.Failures != 2 {
		t.Fatalf("failures after manual retry = %d, want 2", status.Failures)
	}
	if want := clock.Now().Add(2 * defaultUpstreamLoginRetryPolicy.AuthBase); !status.NextAt.Equal(want) {
		t.Fatalf("nextAt after manual retry = %s, want %s", status.NextAt, want)
	}

	// 窗口到期后自动路径恰好重试一次，并重新进入退避。
	clock.Advance(2 * defaultUpstreamLoginRetryPolicy.AuthBase)
	if !client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("automatic retry after the window expired was not admitted")
	}
	if got := upstream.hits.Load(); got != 3 {
		t.Fatalf("post-window retry hits = %d, want 3", got)
	}
	status = client.loginRetryStatus(nil)
	if status.Failures != 3 {
		t.Fatalf("failures after expired-window retry = %d, want 3", status.Failures)
	}
	if want := clock.Now().Add(4 * defaultUpstreamLoginRetryPolicy.AuthBase); !status.NextAt.Equal(want) {
		t.Fatalf("nextAt after expired-window retry = %s, want %s", status.NextAt, want)
	}
	if client.loginAutomatic(context.Background(), nil, nil) || upstream.hits.Load() != 3 {
		t.Fatalf("retry immediately after the new window was not skipped (hits=%d)", upstream.hits.Load())
	}

	// 上游恢复：下一次到期后的真实尝试成功，状态清零且不再有窗口。
	upstream.status.Store(http.StatusOK)
	clock.Advance(4 * defaultUpstreamLoginRetryPolicy.AuthBase)
	if !client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("automatic retry after the second window expired was not admitted")
	}
	if got := upstream.hits.Load(); got != 4 {
		t.Fatalf("successful retry hits = %d, want 4", got)
	}
	status = client.loginRetryStatus(nil)
	if status.Failures != 0 || !status.NextAt.IsZero() {
		t.Fatalf("success did not reset the retry window: %#v", status)
	}
	if !client.loginAutomatic(context.Background(), nil, nil) {
		t.Fatal("automatic attempt was still blocked after a successful reset")
	}
	if got := upstream.hits.Load(); got != 5 {
		t.Fatalf("post-reset hits = %d, want 5", got)
	}
}

// TestUpstreamLoginRetryConcurrentSameKeyOnlyOneAttempt 验证同键 3 次并发只产生
// 一次真实上游登录：admission 在等待 loginMu 之前就在途去重，其余调用立即返回。
func TestUpstreamLoginRetryConcurrentSameKeyOnlyOneAttempt(t *testing.T) {
	upstream := newLoginRetryTestUpstream(t, http.StatusForbidden)
	upstream.block = make(chan struct{})
	clock := newLoginRetryClock(time.Date(2031, 5, 6, 7, 8, 9, 0, time.UTC))
	client := loginRetryCustomUpstream(t, upstream, clock)
	registry := client.loginRetryStore()
	// 容量已满时并发接纳：在途新键不能被裁剪淘汰。
	seedLoginRetryCapacityFill(registry, clock.Now(), upstreamLoginRetryStateLimit)

	results := make(chan bool, 3)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- client.loginAutomatic(context.Background(), nil, nil)
		}()
	}
	// 先收到两个 false，说明同键已有一次真实尝试在途（否则窗口为空不会拒绝）。
	for i := 0; i < 2; i++ {
		select {
		case admitted := <-results:
			if admitted {
				t.Fatal("concurrent same-key attempt was admitted while another was in flight")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent attempts did not finish admission")
		}
	}
	close(upstream.block)
	wg.Wait()
	if admitted := <-results; !admitted {
		t.Fatal("no concurrent same-key attempt was admitted")
	}
	if got := upstream.hits.Load(); got != 1 {
		t.Fatalf("same-key concurrent attempts produced %d real logins, want 1", got)
	}
	// 在途期间表满进行裁剪，结算仍落在同一个键上。
	status := client.loginRetryStatus(nil)
	if status.Failures != 1 || status.Failure != "auth" {
		t.Fatalf("status after concurrent attempts = %#v, want one auth failure", status)
	}
	if want := clock.Now().Add(defaultUpstreamLoginRetryPolicy.AuthBase); !status.NextAt.Equal(want) {
		t.Fatalf("nextAt = %s, want %s", status.NextAt, want)
	}
}

// TestUpstreamLoginRetrySettleRebuildsEvictedState 验证 ticket 的状态即使从表里
// 消失（异常裁剪/重建），settle 也会安全重建并把本次拒绝写入窗口，而不是静默
// 返回空状态。
func TestUpstreamLoginRetrySettleRebuildsEvictedState(t *testing.T) {
	clock := newLoginRetryClock(time.Date(2031, 6, 7, 8, 9, 10, 0, time.UTC))
	registry := newUpstreamLoginRetryRegistry()
	registry.setNow(clock.Now)

	const key = "lost-in-flight-key"
	ticket, admitted := registry.admit(key, upstreamLoginAttemptAutomatic)
	if !admitted {
		t.Fatal("attempt was not admitted")
	}
	registry.mu.Lock()
	delete(registry.states, key)
	registry.mu.Unlock()

	status := ticket.settle(classifyUpstreamLoginStatus(http.StatusForbidden, nil))
	if status.Failures != 1 || status.Failure != "auth" {
		t.Fatalf("rebuilt settlement = %#v, want the first rejection recorded", status)
	}
	if want := clock.Now().Add(defaultUpstreamLoginRetryPolicy.AuthBase); !status.NextAt.Equal(want) {
		t.Fatalf("rebuilt nextAt = %s, want %s", status.NextAt, want)
	}
	if !loginRetryRegistryHasKey(registry, key) {
		t.Fatal("settle did not rebuild the evicted state")
	}
	if status := registry.status(key); status.Failures != 1 {
		t.Fatalf("rebuilt registry status = %#v, want one failure", status)
	}
}
