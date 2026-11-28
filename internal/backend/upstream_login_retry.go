package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 上游认证退避（执行计划 D）。
//
// 背景：离线上游连续 401/403 时，健康循环、自动恢复、启动重登和手动重连会各自
// 发出一次真实登录。密码登录对每次都失败的上游没有任何收益，只会消耗上游配额，
// 甚至触发上游的登录限流。这里把一次真实登录尝试的结果收敛成一个 typed
// outcome，并用一个只存在于内存的状态机在同一个「serverID + 认证配置版本 + 实际
// 身份版本」上做有界退避：窗口内的自动重试被跳过，手动重连仍可立即试一次，
// 同键的真实登录始终由 loginMu 串行并在 admission 层去重。
//
// 退避键刻意不含 authGeneration：setOffline 每次都会 +1，拿它当版本会让任何一次
// 失败都生成新键，退避就永远无法命中。键里的配置/身份版本来自与真实登录相同的
// 选择来源（配置字段 + resident IdentityVersion 或实际身份指纹），并且只以
// SHA-256 摘要形式留在内存里，不落盘、不进日志。

// upstreamLoginOutcomeKind 是一次真实登录尝试的分类。NoIdentity 与 Canceled 不是
// 上游的拒绝：它们不累加失败次数，也不推迟下一次自动尝试。
type upstreamLoginOutcomeKind int

const (
	upstreamLoginOutcomeSuccess upstreamLoginOutcomeKind = iota
	upstreamLoginOutcomeAuthRejected
	upstreamLoginOutcomeRateLimited
	upstreamLoginOutcomeUnavailable
	upstreamLoginOutcomeNoIdentity
	upstreamLoginOutcomeInvalidResponse
	upstreamLoginOutcomeCanceled
)

// failureCategory 返回可以进日志和管理端 DTO 的短标签。它永远不包含 URL、响应体
// 或任何凭据；成功、无身份和取消没有失败类别。
func (k upstreamLoginOutcomeKind) failureCategory() string {
	switch k {
	case upstreamLoginOutcomeAuthRejected:
		return "auth"
	case upstreamLoginOutcomeRateLimited:
		return "rate-limited"
	case upstreamLoginOutcomeUnavailable:
		return "unavailable"
	case upstreamLoginOutcomeInvalidResponse:
		return "invalid-response"
	default:
		return ""
	}
}

// upstreamLoginOutcome 是一次网络尝试的唯一结果。retryAfter/retryAfterAt 来自上游
// 的 Retry-After：秒数形式解析成相对时长，HTTP-date 形式保留绝对时间，最终在
// 提交时统一按当前时钟夹取。
type upstreamLoginOutcome struct {
	Kind            upstreamLoginOutcomeKind
	StatusCode      int
	retryAfter      time.Duration
	retryAfterAt    time.Time
	retryAfterValid bool
}

// upstreamLoginRetryPolicy 集中全部退避参数，便于测试注入合成时钟并单独验证。
type upstreamLoginRetryPolicy struct {
	AuthBase        time.Duration
	AuthMax         time.Duration
	RateLimitBase   time.Duration
	RateLimitMax    time.Duration
	UnavailableBase time.Duration
	UnavailableMax  time.Duration
	RetryAfterMin   time.Duration
	RetryAfterMax   time.Duration
}

var defaultUpstreamLoginRetryPolicy = upstreamLoginRetryPolicy{
	// 401/403 从 1 分钟开始每次翻倍，封顶 30 分钟。
	AuthBase: 1 * time.Minute,
	AuthMax:  30 * time.Minute,
	// 429 没有可用 Retry-After 时按默认限流退避；有提示时尊重提示并夹取范围。
	RateLimitBase: 1 * time.Minute,
	RateLimitMax:  30 * time.Minute,
	// 5xx 与网络错误用更短的有界间隔，避免一次网络抖动让上游离线半小时。
	UnavailableBase: 15 * time.Second,
	UnavailableMax:  5 * time.Minute,
	RetryAfterMin:   1 * time.Second,
	RetryAfterMax:   30 * time.Minute,
}

// delay 返回这次失败后到下次自动尝试的间隔。failures 是同一键上连续失败的次数
// （已包含本次）。
func (p upstreamLoginRetryPolicy) delay(outcome upstreamLoginOutcome, failures int, now time.Time) time.Duration {
	switch outcome.Kind {
	case upstreamLoginOutcomeAuthRejected:
		return boundedExponential(p.AuthBase, p.AuthMax, failures)
	case upstreamLoginOutcomeRateLimited:
		if !outcome.retryAfterAt.IsZero() {
			return clampRetryDuration(outcome.retryAfterAt.Sub(now), p.RetryAfterMin, p.RetryAfterMax)
		}
		if outcome.retryAfterValid {
			return clampRetryDuration(outcome.retryAfter, p.RetryAfterMin, p.RetryAfterMax)
		}
		return boundedExponential(p.RateLimitBase, p.RateLimitMax, failures)
	default:
		return boundedExponential(p.UnavailableBase, p.UnavailableMax, failures)
	}
}

func boundedExponential(base, max time.Duration, failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	delay := base
	for i := 1; i < failures; i++ {
		if delay >= max || delay > max/2 {
			return max
		}
		delay *= 2
	}
	if delay > max {
		return max
	}
	return delay
}

func clampRetryDuration(value, min, max time.Duration) time.Duration {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

// parseUpstreamRetryAfter 解析 Retry-After 的两种合法形式。秒数按有界时长返回，
// HTTP-date 保留绝对时间（提交时再减当前时钟）。非法或缺失返回 ok=false，由调用
// 方走默认限流退避。
func parseUpstreamRetryAfter(raw string) (delay time.Duration, at time.Time, ok bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, time.Time{}, false
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds < 0 {
			return 0, time.Time{}, false
		}
		// 先用一个远大于任何策略上限的界防溢出，真正的范围在提交时夹取。
		const maxSeconds = int64((24 * time.Hour) / time.Second)
		if seconds > maxSeconds {
			seconds = maxSeconds
		}
		return time.Duration(seconds) * time.Second, time.Time{}, true
	}
	if parsed, err := http.ParseTime(value); err == nil {
		return 0, parsed, true
	}
	return 0, time.Time{}, false
}

// classifyUpstreamLoginStatus 把登录/校验接口的非 2xx 状态映射成 typed outcome。
// 其余 4xx（400/404/405 等）看起来更像协议或端点错误，按无效响应处理并走较短的
// 有界重试，而不是把上游离线半小时。
func classifyUpstreamLoginStatus(status int, header http.Header) upstreamLoginOutcome {
	outcome := upstreamLoginOutcome{StatusCode: status}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		outcome.Kind = upstreamLoginOutcomeAuthRejected
	case status == http.StatusTooManyRequests:
		outcome.Kind = upstreamLoginOutcomeRateLimited
		outcome.retryAfter, outcome.retryAfterAt, outcome.retryAfterValid = parseUpstreamRetryAfter(header.Get("Retry-After"))
	case status >= 500:
		outcome.Kind = upstreamLoginOutcomeUnavailable
	default:
		outcome.Kind = upstreamLoginOutcomeInvalidResponse
	}
	return outcome
}

// classifyUpstreamLoginTransportError 区分「父请求/进程退出取消」和真正的传输失败。
// 取消不累加拒绝；调用方自己的登录超时（父 ctx 未取消）仍算网络失败。
func classifyUpstreamLoginTransportError(parent context.Context) upstreamLoginOutcome {
	if parent != nil && errors.Is(parent.Err(), context.Canceled) {
		return upstreamLoginOutcome{Kind: upstreamLoginOutcomeCanceled}
	}
	return upstreamLoginOutcome{Kind: upstreamLoginOutcomeUnavailable}
}

// upstreamLoginAttemptMode 决定本次 admission 是否受退避窗口约束。
type upstreamLoginAttemptMode int

const (
	// upstreamLoginAttemptAutomatic：健康循环、自动恢复、启动/配置重登、捕获身份
	// 触发的重试。窗口内直接跳过，不排队。
	upstreamLoginAttemptAutomatic upstreamLoginAttemptMode = iota
	// upstreamLoginAttemptManual：用户手动重连。窗口内也立即试一次，但仍与同键
	// 在途登录去重。
	upstreamLoginAttemptManual
)

// upstreamLoginRetryState 是一个退避键的内存状态。attempts 只用于诊断（区分第几
// 次真实尝试），不参与键和窗口计算；lastAttemptAt/lastFailureAt 同样只用于诊断。
type upstreamLoginRetryState struct {
	key           string
	inFlight      bool
	attempts      uint64
	failures      int
	lastKind      upstreamLoginOutcomeKind
	lastAttemptAt time.Time
	lastFailureAt time.Time
	nextAt        time.Time
	// lastUsedAt/useSeq 是容量裁剪的「最近使用」依据：接纳和结算都会刷新。useSeq
	// 是单调使用序号，合成时钟下多个键时间戳完全相同时也给 LRU 一个确定的次序。
	lastUsedAt time.Time
	useSeq     uint64
}

type upstreamLoginRetryStatus struct {
	InFlight bool
	Failures int
	Failure  string
	NextAt   time.Time
	Attempts uint64
}

func (s *upstreamLoginRetryState) status() upstreamLoginRetryStatus {
	status := upstreamLoginRetryStatus{
		InFlight: s.inFlight,
		Failures: s.failures,
		NextAt:   s.nextAt,
		Attempts: s.attempts,
	}
	if s.failures > 0 {
		status.Failure = s.lastKind.failureCategory()
	}
	return status
}

const (
	upstreamLoginRetryStateLimit = 256
	upstreamLoginRetryStateTTL   = 2 * time.Hour
)

// upstreamLoginRetryRegistry 是进程内唯一的退避状态集合。它挂在 UpstreamPool 上，
// 因此配置池重建（Reload/UA 换入）后同配置、同身份的新 client 继续用同一个窗口；
// 只有配置、凭据或实际身份变化才换键。状态全在内存，进程重启即清空。
type upstreamLoginRetryRegistry struct {
	mu     sync.Mutex
	now    func() time.Time
	policy upstreamLoginRetryPolicy
	states map[string]*upstreamLoginRetryState
	// useSeq 单调递增，记录状态的最近使用次序；裁剪淘汰时比时间戳更稳定。
	useSeq uint64
}

func newUpstreamLoginRetryRegistry() *upstreamLoginRetryRegistry {
	return &upstreamLoginRetryRegistry{
		now:    time.Now,
		policy: defaultUpstreamLoginRetryPolicy,
		states: make(map[string]*upstreamLoginRetryState),
	}
}

// sharedUpstreamLoginRetryRegistry 给不属于任何配置池的临时 client（例如管理端
// 「测试连接」构造的 draft client）兜底，保证它们同样经过 admission。
var sharedUpstreamLoginRetryRegistry = newUpstreamLoginRetryRegistry()

// setNow 注入时钟。生产使用 time.Now；测试用合成时钟验证窗口、翻倍和 429 的
// HTTP-date 解析，不需要真实等待。
func (r *upstreamLoginRetryRegistry) setNow(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	r.mu.Lock()
	r.now = now
	r.mu.Unlock()
}

func (r *upstreamLoginRetryRegistry) currentTime() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now == nil {
		return time.Now()
	}
	return r.now()
}

// upstreamLoginRetryTicket 是一次被 admission 接受的尝试。它固定了键与状态指针，
// 提交结果时只按这个键结算：旧 client 的迟到结果不会落到重建后的新键上。
type upstreamLoginRetryTicket struct {
	registry *upstreamLoginRetryRegistry
	key      string
	state    *upstreamLoginRetryState
}

// admit 做一次非阻塞准入：同键在途或在退避窗口内的自动尝试直接返回 false。
// 它绝不等待 loginMu，因此排队中的登录不会把请求方拖住。
//
// 接纳顺序必须是「先入表并标记在途（写入 lastUsedAt/useSeq），再做容量裁剪」。
// 否则表满时新键还带着空时间戳就参与裁剪，会被当作最久未用而淘汰；随后的 settle
// 找不到已接纳的状态，新键的首个拒绝不落窗口（D 审查的容量边界缺陷）。
func (r *upstreamLoginRetryRegistry) admit(key string, mode upstreamLoginAttemptMode) (*upstreamLoginRetryTicket, bool) {
	now := r.currentTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	inserted := false
	if state == nil {
		state = &upstreamLoginRetryState{key: key}
		r.states[key] = state
		inserted = true
	}
	if state.inFlight {
		return nil, false
	}
	if mode == upstreamLoginAttemptAutomatic && state.backoffWindowActive(now) {
		return nil, false
	}
	state.inFlight = true
	state.attempts++
	r.touchLocked(state, now)
	if inserted {
		// 先接纳再裁剪；pruneLocked 会跳过本次接纳键、所有在途键和未到期窗口键。
		r.pruneLocked(now, key)
	}
	return &upstreamLoginRetryTicket{registry: r, key: key, state: state}, true
}

// touchLocked 记录一次使用：刷新 LRU 时间和单调序号。裁剪以序号为主序，时间戳
// 只用于 TTL 判断，因此同一合成时刻的多次接纳也能得到确定的淘汰顺序。
func (r *upstreamLoginRetryRegistry) touchLocked(state *upstreamLoginRetryState, now time.Time) {
	r.useSeq++
	state.useSeq = r.useSeq
	state.lastUsedAt = now
}

// backoffWindowActive 报告该状态是否还有未到期的退避窗口。窗口内的键是正在生效
// 的退避契约，容量裁剪淘汰它会让自动登录立刻重试。
func (s *upstreamLoginRetryState) backoffWindowActive(now time.Time) bool {
	return !s.nextAt.IsZero() && now.Before(s.nextAt)
}

// settle 提交一次真实尝试的结果。成功清零；无身份/取消保持既有窗口；其他失败
// 累加次数并按策略设置 nextAt。状态若已被替换（旧 client 的迟到结果），这里不写；
// 若本次 ticket 的状态已从表里消失，则按 ticket 安全重建后照常结算：本次拒绝的
// 结果不能因为容量裁剪而丢失。
func (t *upstreamLoginRetryTicket) settle(outcome upstreamLoginOutcome) upstreamLoginRetryStatus {
	if t == nil || t.registry == nil {
		return upstreamLoginRetryStatus{}
	}
	registry := t.registry
	now := registry.currentTime()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	current := registry.states[t.key]
	rebuilt := false
	if current == nil {
		if t.state == nil {
			return upstreamLoginRetryStatus{}
		}
		// 正常情况下裁剪不会淘汰在途键；这里仍重建 ticket 的状态，保证首个拒绝
		// 一定写入窗口，而不是静默丢失。
		current = t.state
		registry.states[t.key] = current
		rebuilt = true
	} else if current != t.state {
		// 同键状态已被替换：旧 ticket 的迟到结果只能结算它自己的旧状态，不能让
		// 新键继承窗口，也不能凭旧 ticket 重建已不属于它的键。
		return upstreamLoginRetryStatus{}
	}
	current.inFlight = false
	current.lastAttemptAt = now
	registry.touchLocked(current, now)
	switch outcome.Kind {
	case upstreamLoginOutcomeSuccess:
		current.failures = 0
		current.nextAt = time.Time{}
		current.lastKind = upstreamLoginOutcomeSuccess
	case upstreamLoginOutcomeNoIdentity, upstreamLoginOutcomeCanceled:
		// 不是上游的拒绝：不累加、不推迟，保留之前真正的失败窗口。
	default:
		current.failures++
		current.lastKind = outcome.Kind
		current.lastFailureAt = now
		current.nextAt = now.Add(registry.policy.delay(outcome, current.failures, now))
	}
	if rebuilt {
		// 重建可能让表暂时超限；结算后立刻恢复容量约束，本次结算键受保护。
		registry.pruneLocked(now, t.key)
	}
	return current.status()
}

func (r *upstreamLoginRetryRegistry) status(key string) upstreamLoginRetryStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if state := r.states[key]; state != nil {
		return state.status()
	}
	return upstreamLoginRetryStatus{}
}

// pruneLocked 限制状态数量：配置和身份版本的变化会不断产生新键，旧键在长时间
// 没有尝试后可以安全丢弃。裁剪分两步：
//
//  1. TTL：既不在途、也没有未到期窗口、且超过 TTL 未使用的状态可以丢弃。
//  2. 容量：超出上限时淘汰最久未用（lastUsedAt 最早、useSeq 最小）且非在途、
//     窗口已过的键。
//
// protectedKey 是本次接纳键，永不淘汰，避免出现「先插入再裁剪把新键自己删掉」
// 的旧缺陷。在途键和未到期窗口键同样受保护：它们分别还有待结算的真实结果和正在
// 生效的退避契约，淘汰会让结果落空或自动登录立刻重试。若表满且全部键都受保护，
// 允许暂时超出上限；等这些键结算/窗口到期后，下一次接纳会重新裁剪回上限。
func (r *upstreamLoginRetryRegistry) pruneLocked(now time.Time, protectedKey string) {
	for key, state := range r.states {
		if key == protectedKey {
			continue
		}
		if state == nil {
			delete(r.states, key)
			continue
		}
		if state.inFlight || state.backoffWindowActive(now) {
			continue
		}
		if now.Sub(state.lastUsedAt) > upstreamLoginRetryStateTTL {
			delete(r.states, key)
		}
	}
	for len(r.states) > upstreamLoginRetryStateLimit {
		var victimKey string
		var victimUsedAt time.Time
		var victimSeq uint64
		for key, state := range r.states {
			if key == protectedKey || state == nil || state.inFlight || state.backoffWindowActive(now) {
				continue
			}
			if victimKey == "" || state.lastUsedAt.Before(victimUsedAt) ||
				(state.lastUsedAt.Equal(victimUsedAt) && state.useSeq < victimSeq) {
				victimKey, victimUsedAt, victimSeq = key, state.lastUsedAt, state.useSeq
			}
		}
		if victimKey == "" {
			// 表里全是受保护键：宁可暂时超限，也不能丢掉在途结算或退避窗口。
			return
		}
		delete(r.states, victimKey)
	}
}

// upstreamLoginRetryKey 生成退避键：serverID + 认证配置版本 + 实际身份版本。
// serverID 用上游配置的稳定 ID；缺失时退回 serverKey，避免空 ID 的上游互相串窗。
func (c *UpstreamClient) upstreamLoginRetryKey(snapshot identitySnapshot) string {
	c.mu.RLock()
	serverID := strings.TrimSpace(c.ID)
	serverKey := c.serverKey
	cfg := c.Config
	resident := c.residentIdentity
	c.mu.RUnlock()
	if serverID == "" {
		serverID = serverKey
	}
	digest := sha256.New()
	writeUpstreamScopeField(digest, "eio-login-retry-key-v1")
	writeUpstreamScopeField(digest, serverID)
	writeUpstreamScopeField(digest, upstreamLoginAuthConfigRevision(cfg))
	writeUpstreamScopeField(digest, upstreamLoginIdentityVersion(cfg, resident, snapshot))
	return hex.EncodeToString(digest.Sum(nil))
}

// upstreamLoginAuthConfigRevision 是认证相关配置的不可逆摘要。名字、排序、代理等
// 不影响登录的字段刻意不进来：改显示名不应清空退避窗口。URL、账号、密码、API key
// 和身份模式任何一项变化都会换键，于是「新配置可重新验证」自然成立。
func upstreamLoginAuthConfigRevision(cfg UpstreamConfig) string {
	digest := sha256.New()
	writeUpstreamScopeField(digest, "eio-login-auth-config-v1")
	writeUpstreamScopeField(digest, normalizeUpstreamActivityOrigin(cfg.URL))
	writeUpstreamScopeField(digest, strings.TrimSpace(cfg.Username))
	passwordSum := sha256.Sum256([]byte(cfg.Password))
	writeUpstreamScopeField(digest, hex.EncodeToString(passwordSum[:]))
	apiKeySum := sha256.Sum256([]byte(strings.TrimSpace(cfg.APIKey)))
	writeUpstreamScopeField(digest, hex.EncodeToString(apiKeySum[:]))
	writeUpstreamScopeField(digest, strings.TrimSpace(cfg.SpoofClient))
	writeUpstreamScopeField(digest, strings.TrimSpace(cfg.UAProfileID))
	for _, value := range []string{
		cfg.CustomUserAgent,
		cfg.CustomClient,
		cfg.CustomClientVersion,
		cfg.CustomDeviceName,
		cfg.CustomDeviceId,
	} {
		writeUpstreamScopeField(digest, value)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// upstreamLoginIdentityVersion 取与真实登录相同的稳定身份来源。resident 用身份库
// 的 IdentityVersion（与真机选择同源）；passthrough/custom 用实际发送身份的不可逆
// 指纹，因此捕获到新客户端身份会换键并立即获得一次验证机会。
func upstreamLoginIdentityVersion(cfg UpstreamConfig, resident *residentIdentitySnapshot, snapshot identitySnapshot) string {
	if cfg.SpoofClient == "resident" {
		if resident == nil {
			return "resident:missing"
		}
		return fmt.Sprintf("resident:%s:%d", resident.ProfileID, resident.IdentityVersion)
	}
	return playbackIdentityFingerprint(identitySnapshot{Headers: snapshot.Headers})
}

// loginIdentityState 一次性取登录用的身份模式与 resident 快照。
func (c *UpstreamClient) loginIdentityState() (UpstreamConfig, *residentIdentitySnapshot) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Config, c.residentIdentity
}

// loginIdentityUsable 报告当前模式是否真的有可发送的客户端身份。passthrough 在
// 没有真实捕获身份时不发登录请求（与既有 canAttemptIdentityLogin 一致），这属于
// 「无可用身份」而不是上游拒绝，不进入退避统计。
func loginIdentityUsable(cfg UpstreamConfig, resident *residentIdentitySnapshot, snapshot identitySnapshot) bool {
	switch cfg.SpoofClient {
	case "resident":
		return resident != nil
	case "passthrough":
		return isRealClientIdentity(snapshot.Headers)
	default:
		return true
	}
}

func (c *UpstreamClient) loginIdentityUsable(snapshot identitySnapshot) bool {
	cfg, resident := c.loginIdentityState()
	return loginIdentityUsable(cfg, resident, snapshot)
}

// loginRetryStore 返回该 client 的退避状态集合。池内 client 使用池自己的 registry
// （配置重建后窗口可续用）；脱离池的临时 client 使用共享兜底 registry。
func (c *UpstreamClient) loginRetryStore() *upstreamLoginRetryRegistry {
	if c == nil {
		return sharedUpstreamLoginRetryRegistry
	}
	c.mu.RLock()
	store := c.loginRetry
	c.mu.RUnlock()
	if store != nil {
		return store
	}
	return sharedUpstreamLoginRetryRegistry
}

// loginRetryRegistryStore 懒初始化池级 registry，兼容测试里直接构造的
// &UpstreamPool{} 字面量。
func (p *UpstreamPool) loginRetryRegistryStore() *upstreamLoginRetryRegistry {
	p.mu.RLock()
	store := p.loginRetry
	p.mu.RUnlock()
	if store != nil {
		return store
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loginRetry == nil {
		p.loginRetry = newUpstreamLoginRetryRegistry()
	}
	return p.loginRetry
}

// loginRetryStatuses 返回每个 serverIndex 当前的退避状态，供管理端 DTO 使用。
// 状态按「下一次自动登录会使用的键」查询：身份变化后旧窗口不会错误地显示在新
// 身份上。这里只复制 client 指针，注销池锁后再解析身份，避免锁序问题。
func (p *UpstreamPool) loginRetryStatuses() map[int]upstreamLoginRetryStatus {
	p.mu.RLock()
	clients := append([]*UpstreamClient(nil), p.clients...)
	p.mu.RUnlock()
	identity := p.identityService()
	out := make(map[int]upstreamLoginRetryStatus, len(clients))
	for _, client := range clients {
		if client == nil {
			continue
		}
		out[client.ServerIndex] = client.loginRetryStatus(identity)
	}
	return out
}

// loginRetryStatus 是单个 client 的当前状态查询。查询本身不建立状态、不推进窗口。
func (c *UpstreamClient) loginRetryStatus(identity *ClientIdentityService) upstreamLoginRetryStatus {
	snapshot := c.resolveIdentitySnapshot(nil, identity, nil)
	if !c.loginIdentityUsable(snapshot) {
		return upstreamLoginRetryStatus{}
	}
	return c.loginRetryStore().status(c.upstreamLoginRetryKey(snapshot))
}

// loginAttempt 是所有登录入口的唯一执行路径：先解析本次要发送的身份并做非阻塞
// admission，再在既有 loginMu 下执行真正的一次网络尝试，最后只提交一个 outcome。
// 返回 true 表示真的发出了登录请求（或至少进入了网络尝试）。
func (c *UpstreamClient) loginAttempt(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, override http.Header, mode upstreamLoginAttemptMode) bool {
	if c == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, resident := c.loginIdentityState()
	// resident 引用缺失是配置/身份库问题，不是上游拒绝：保持既有 setOffline 行为，
	// 但不进入网络尝试和退避统计。
	if cfg.SpoofClient == "resident" && resident == nil {
		c.setOffline("常驻 UA 引用缺失或身份库不可用")
		return false
	}
	source, headers := c.resolveIdentityHeaders(reqCtx, identity, override)
	snapshot := identitySnapshot{Source: source, Headers: headers}
	if !loginIdentityUsable(cfg, resident, snapshot) {
		if c.logger != nil {
			c.logger.Debugf("[%s] Login skipped: no usable client identity (%s)", c.Name, diagnosticIdentitySource(source))
		}
		return false
	}
	store := c.loginRetryStore()
	key := c.upstreamLoginRetryKey(snapshot)
	ticket, admitted := store.admit(key, mode)
	if !admitted {
		if c.logger != nil {
			status := store.status(key)
			if status.InFlight {
				c.logger.Debugf("[%s] Login skipped: another login attempt is already in flight", c.Name)
			} else {
				c.logger.Debugf("[%s] Login skipped: %s backoff until %s", c.Name, status.Failure, status.NextAt.Format(time.RFC3339))
			}
		}
		return false
	}

	// 真实登录继续由既有 loginMu 串行；admission 已经在等待锁之前完成去重。
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	loginCtx, cancelLogin := context.WithTimeout(ctx, c.loginTimeout())
	defer cancelLogin()
	outcome := c.performLogin(loginCtx, ctx, reqCtx, identity, snapshot)
	status := ticket.settle(outcome)
	if c.logger != nil && outcome.Kind.failureCategory() != "" {
		c.logger.Debugf("[%s] Login retry scheduled: category=%s failures=%d next attempt after %s",
			c.Name, status.Failure, status.Failures, status.NextAt.Format(time.RFC3339))
	}
	return true
}

// loginAutomatic 是自动入口（健康循环、自动恢复、捕获身份重试、启动重登）的
// 包装；退避窗口内会被跳过。
func (c *UpstreamClient) loginAutomatic(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService) bool {
	return c.loginAttempt(ctx, reqCtx, identity, nil, upstreamLoginAttemptAutomatic)
}

// loginManual 是用户手动入口（Reconnect/管理端测试连接）的包装；窗口内仍立即
// 试一次，但与同键在途登录去重。
func (c *UpstreamClient) loginManual(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService) bool {
	return c.loginAttempt(ctx, reqCtx, identity, nil, upstreamLoginAttemptManual)
}

// loginAutomaticWithOverride 与 loginAutomatic 相同，但把触发本次重试的捕获身份
// 固定在 override 里。退避键因此取实际捕获到的新身份：身份变化会立即获得验证。
func (c *UpstreamClient) loginAutomaticWithOverride(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, override http.Header) bool {
	return c.loginAttempt(ctx, reqCtx, identity, override, upstreamLoginAttemptAutomatic)
}

// performLogin 执行一次真实的登录网络尝试（密码或 API key），返回唯一的 outcome。
// 这里只做网络与结果分类，退避状态提交由 loginAttempt 完成。
func (c *UpstreamClient) performLogin(ctx context.Context, parent context.Context, reqCtx *RequestContext, identity *ClientIdentityService, snapshot identitySnapshot) upstreamLoginOutcome {
	if strings.TrimSpace(c.Config.APIKey) != "" {
		if c.logger != nil {
			c.logger.Infof("[%s] Authenticating with API key", c.Name)
		}
		c.mu.Lock()
		c.authGeneration++
		c.authCompatibility = playbackIdentityAuth{}
		c.AccessToken = strings.TrimSpace(c.Config.APIKey)
		c.mu.Unlock()
		return c.performAPIKeyValidation(ctx, parent, reqCtx, identity, snapshot)
	}
	return c.performPasswordLogin(ctx, parent, reqCtx, identity, snapshot)
}

// performPasswordLogin 是密码路径的实际 HTTP 返回处：状态、Retry-After 与传输
// 错误都在这里变成 outcome，同时保持既有 auth 状态写入（setOffline / setOnline）。
func (c *UpstreamClient) performPasswordLogin(ctx context.Context, parent context.Context, reqCtx *RequestContext, identity *ClientIdentityService, snapshot identitySnapshot) upstreamLoginOutcome {
	body := map[string]any{
		"Username": c.Config.Username,
		"Pw":       c.Config.Password,
	}
	headers := cloneHeader(snapshot.Headers)
	if c.logger != nil {
		c.logger.Infof("[%s] Authenticating: mode=%s source=%s", c.Name, c.Config.SpoofClient, diagnosticIdentitySource(snapshot.Source))
	}
	headers.Set("Content-Type", "application/json")
	// 用户名/密码登录用 body 认证，不携带 user ID，也不能复用客户端 token 或旧的
	// 上游 token。
	resp, err := c.doRequestForMode(ctx, reqCtx, http.MethodPost, "/Users/AuthenticateByName", nil, body, headers, false, authModePasswordLogin)
	if err != nil {
		if c.logger != nil {
			c.logger.Errorf("[%s] Login failed: %s", c.Name, err.Error())
		}
		c.setOffline(err.Error())
		return classifyUpstreamLoginTransportError(parent)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if c.logger != nil {
			c.logger.Errorf("[%s] Login failed: %s", c.Name, resp.Status)
			if c.Config.SpoofClient == "passthrough" && (resp.StatusCode == 401 || resp.StatusCode == 403) {
				c.logger.Warnf("[%s] Passthrough authentication rejected: status=%d source=%s", c.Name, resp.StatusCode, diagnosticIdentitySource(snapshot.Source))
			}
		}
		c.setOffline(resp.Status)
		return classifyUpstreamLoginStatus(resp.StatusCode, resp.Header)
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		if c.logger != nil {
			c.logger.Errorf("[%s] Login response decode failed: %s", c.Name, err.Error())
		}
		c.setOffline(err.Error())
		return upstreamLoginOutcome{Kind: upstreamLoginOutcomeInvalidResponse, StatusCode: resp.StatusCode}
	}
	accessToken, _ := payload["AccessToken"].(string)
	userBlock, _ := payload["User"].(map[string]any)
	userID, _ := userBlock["Id"].(string)
	if accessToken == "" || userID == "" {
		if c.logger != nil {
			c.logger.Errorf("[%s] Login failed: response missing token or user id", c.Name)
		}
		c.setOffline("AuthenticateByName response missing token or user id")
		return upstreamLoginOutcome{Kind: upstreamLoginOutcomeInvalidResponse, StatusCode: resp.StatusCode}
	}
	if c.logger != nil {
		c.logger.Infof("[%s] Login success", c.Name)
	}
	c.setOnlineWithIdentity(accessToken, userID, identitySnapshot{Source: snapshot.Source, Headers: headers})
	c.recordSuccessfulIdentity(identity, snapshot.Source, headers)
	return upstreamLoginOutcome{Kind: upstreamLoginOutcomeSuccess, StatusCode: resp.StatusCode}
}

// performAPIKeyValidation 是 API key 路径的实际 HTTP 返回处，分类规则与密码路径
// 相同。只有 HTTP 状态进入 LastError，响应体不反射到管理端。
func (c *UpstreamClient) performAPIKeyValidation(ctx context.Context, parent context.Context, reqCtx *RequestContext, identity *ClientIdentityService, snapshot identitySnapshot) upstreamLoginOutcome {
	if c.logger != nil {
		c.logger.Infof("[%s] API key validation: source=%s", c.Name, diagnosticIdentitySource(snapshot.Source))
	}
	resp, err := c.doRequestForMode(ctx, reqCtx, http.MethodGet, "/Users/Me", nil, nil, cloneHeader(snapshot.Headers), false, authModeAPIKeyValidation)
	if err != nil {
		if c.logger != nil {
			c.logger.Errorf("[%s] API key validation failed: %s", c.Name, err.Error())
		}
		c.setOffline(err.Error())
		return classifyUpstreamLoginTransportError(parent)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if c.logger != nil {
			c.logger.Errorf("[%s] API key validation failed: %s", c.Name, resp.Status)
		}
		c.setOffline(resp.Status)
		return classifyUpstreamLoginStatus(resp.StatusCode, resp.Header)
	}
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		if c.logger != nil {
			c.logger.Errorf("[%s] API key validation failed: decode Users/Me: %s", c.Name, err.Error())
		}
		c.setOffline("Users/Me response decode failed")
		return upstreamLoginOutcome{Kind: upstreamLoginOutcomeInvalidResponse, StatusCode: resp.StatusCode}
	}
	userID, _ := data["Id"].(string)
	if userID == "" {
		if c.logger != nil {
			c.logger.Errorf("[%s] API key validation failed: Users/Me response missing Id", c.Name)
		}
		c.setOffline("Users/Me response missing Id")
		return upstreamLoginOutcome{Kind: upstreamLoginOutcomeInvalidResponse, StatusCode: resp.StatusCode}
	}
	if c.logger != nil {
		c.logger.Infof("[%s] API key auth success", c.Name)
	}
	c.setOnlineWithIdentity(strings.TrimSpace(c.Config.APIKey), userID, snapshot)
	// API key 校验成功同样是一次 passthrough 登录成功：持久化实际解析出的身份，
	// 让后续请求走 last-success/captured-latest，而不是变成无身份的裸请求。
	c.recordSuccessfulIdentity(identity, snapshot.Source, snapshot.Headers)
	return upstreamLoginOutcome{Kind: upstreamLoginOutcomeSuccess, StatusCode: resp.StatusCode}
}
