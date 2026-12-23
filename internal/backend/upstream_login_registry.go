package backend

import (
	"strings"
	"sync"
	"time"
)

// upstreamLoginAttemptMode 决定本次 admission 是否受退避窗口约束。
type upstreamLoginAttemptMode int

const (
	// upstreamLoginAttemptAutomatic：健康循环、自动恢复、启动/配置重登、捕获身份
	// 触发的重试。窗口内直接跳过，不排队。
	upstreamLoginAttemptAutomatic upstreamLoginAttemptMode = iota
	// upstreamLoginAttemptManual：用户手动重连。窗口内也立即试一次，但仍与同键
	// 在途登录去重。
	upstreamLoginAttemptManual
	upstreamLoginAttemptActivity
)

// upstreamLoginRetryState 是一个退避键的内存状态。attempts 只用于诊断（区分第几
// 次真实尝试），不参与键和窗口计算；lastAttemptAt 同样只用于诊断。
type upstreamLoginRetryState struct {
	key            string
	inFlight       bool
	attempts       uint64
	failures       int
	lastKind       upstreamLoginOutcomeKind
	lastAttemptAt  time.Time
	failureSeq     uint64 // ordered by settlement, unaffected by cancelled admissions
	nextAt         time.Time
	rateLimitUntil time.Time // a manual 403 cannot lift an earlier Retry-After for activity retries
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
	timing retryTiming
	active map[string]*upstreamLoginRetryTicket // account -> admitted identity
	recent map[string]time.Time                 // server -> last attempt across credential and identity changes
	// useSeq 单调递增，记录状态的最近使用次序；裁剪淘汰时比时间戳更稳定。
	useSeq uint64
}

func newUpstreamLoginRetryRegistry() *upstreamLoginRetryRegistry {
	return &upstreamLoginRetryRegistry{
		now:    time.Now,
		active: make(map[string]*upstreamLoginRetryTicket),
		recent: make(map[string]time.Time),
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

// No request has left the process if a health runner stops during spacing.
func (t *upstreamLoginRetryTicket) cancelAdmission() {
	if t == nil || t.registry == nil {
		return
	}
	r := t.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active[t.account] == t {
		delete(r.active, t.account)
		if t.state != nil {
			t.state.inFlight = false
			if t.state.attempts > 0 {
				t.state.attempts--
			}
		}
	}
}

// upstreamLoginRetryTicket 是一次被 admission 接受的尝试。它固定了键与状态指针，
// 提交结果时只按这个键结算：旧 client 的迟到结果不会落到重建后的新键上。
type upstreamLoginRetryTicket struct {
	registry        *upstreamLoginRetryRegistry
	key             string
	account, server string
	state           *upstreamLoginRetryState
}

// admit 做一次非阻塞准入：同键在途或在退避窗口内的自动尝试直接返回 false。
// 它绝不等待 loginMu，因此排队中的登录不会把请求方拖住。
//
// 接纳顺序必须是「先入表并标记在途（写入 lastUsedAt/useSeq），再做容量裁剪」。
// 否则表满时新键还带着空时间戳就参与裁剪，会被当作最久未用而淘汰；随后的 settle
// 找不到已接纳的状态，新键的首个拒绝不落窗口（D 审查的容量边界缺陷）。
func (r *upstreamLoginRetryRegistry) admit(key string, mode upstreamLoginAttemptMode) (*upstreamLoginRetryTicket, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	account, server := retryScopes(key)
	if r.active[account] != nil {
		return nil, false
	}
	state, shared := r.states[key], r.states[account]
	if mode != upstreamLoginAttemptManual && shared != nil && shared.backoffWindowActive(now) {
		return nil, false
	}
	if mode == upstreamLoginAttemptActivity {
		if state == nil || state.lastKind != upstreamLoginOutcomeForbidden || state.failures == 0 || now.Before(state.rateLimitUntil) ||
			(shared != nil && shared.failureSeq > state.failureSeq) || r.recent[server].After(now.Add(-time.Hour)) {
			return nil, false
		}
		for _, ticket := range r.active {
			if ticket.server == server {
				return nil, false
			}
		}
	}
	if state != nil && (state.inFlight || mode == upstreamLoginAttemptAutomatic && state.backoffWindowActive(now)) {
		return nil, false
	}
	if state == nil {
		state = &upstreamLoginRetryState{key: key}
		r.states[key] = state
	}
	ticket := &upstreamLoginRetryTicket{registry: r, key: key, state: state, account: account, server: server}
	r.active[account] = ticket
	state.inFlight = true
	state.attempts++
	r.touchLocked(state, now)
	r.pruneLocked(now, key)
	return ticket, true
}

// Keys are opaque digests separated by dots. The account prefix excludes all
// device attributes. The shorter server prefix scopes only the activity cooldown.
func retryScopes(key string) (account, server string) {
	server, rest, ok := strings.Cut(key, ".")
	if !ok {
		return "account:" + key, key
	}
	credentials, _, _ := strings.Cut(rest, ".")
	return server + "." + credentials, server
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
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.active[t.account] != t {
		return upstreamLoginRetryStatus{}
	}
	delete(registry.active, t.account)
	now := registry.now()
	current := registry.states[t.key]
	if current == nil {
		if t.state == nil {
			return upstreamLoginRetryStatus{}
		}
		// 正常情况下裁剪不会淘汰在途键；这里仍重建 ticket 的状态，保证首个拒绝
		// 一定写入窗口，而不是静默丢失。
		current = t.state
		registry.states[t.key] = current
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
		registry.recent[t.server] = now
		delete(registry.states, t.account)
		current.failures = 0
		current.nextAt = time.Time{}
		current.rateLimitUntil = time.Time{}
		current.lastKind = upstreamLoginOutcomeSuccess
	case upstreamLoginOutcomeNoIdentity, upstreamLoginOutcomeCanceled:
	// A cancellation or missing identity is not a rejection and does not burn
	// the per-server activity retry cooldown.
	default:
		registry.recent[t.server] = now
		if outcome.Kind == upstreamLoginOutcomeUnauthorized {
			current = registry.states[t.account]
			if current == nil {
				current = &upstreamLoginRetryState{key: t.account}
				registry.states[t.account] = current
			}
			registry.touchLocked(current, now)
		}
		current.failures++
		current.lastKind = outcome.Kind
		current.failureSeq = current.useSeq
		base := registry.policy.delay(outcome, current.failures, now)
		current.nextAt = now.Add(registry.timing.delay(base))
		if outcome.Kind == upstreamLoginOutcomeRateLimited && (outcome.retryAfterValid || !outcome.retryAfterAt.IsZero()) {
			current.rateLimitUntil = current.nextAt
		}
		if current.rateLimitUntil.After(current.nextAt) {
			current.nextAt = current.rateLimitUntil
		}
	}
	registry.pruneLocked(now, current.key)
	return registry.statusLocked(t.key, now)
}

func (r *upstreamLoginRetryRegistry) status(key string) upstreamLoginRetryStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked(key, r.now())
}

func (r *upstreamLoginRetryRegistry) statusLocked(key string, now time.Time) upstreamLoginRetryStatus {
	account, _ := retryScopes(key)
	local, shared := r.states[key], r.states[account]
	var result upstreamLoginRetryStatus
	if local != nil {
		result = local.status()
	}
	if shared != nil && (result.Failures == 0 || shared.failureSeq > local.failureSeq) {
		result.Failure = shared.lastKind.failureCategory()
		result.Failures = shared.failures
	}
	if shared != nil && shared.nextAt.After(result.NextAt) {
		result.NextAt = shared.nextAt
	}
	result.InFlight = r.active[account] != nil
	if result.InFlight || !result.NextAt.After(now) {
		result.NextAt = time.Time{}
	}
	return result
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
	for server, at := range r.recent {
		if now.Sub(at) >= time.Hour {
			delete(r.recent, server)
		}
	}
	for key, state := range r.states {
		if key == protectedKey {
			continue
		}
		if state == nil {
			delete(r.states, key)
			continue
		}
		if r.active[key] != nil || state.inFlight || state.backoffWindowActive(now) {
			continue
		}
		if now.Sub(state.lastUsedAt) > upstreamLoginRetryStateTTL && now.Sub(state.nextAt) > upstreamLoginRetryStateTTL {
			delete(r.states, key)
		}
	}
	for len(r.states) > upstreamLoginRetryStateLimit {
		var victimKey string
		var victimUsedAt time.Time
		var victimSeq uint64
		for key, state := range r.states {
			if key == protectedKey || r.active[key] != nil || state == nil || state.inFlight || state.backoffWindowActive(now) {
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

func (s upstreamLoginRetryStatus) nextTime() any {
	if s.NextAt.IsZero() || s.InFlight || s.Failures == 0 {
		return nil
	}
	return s.NextAt.UTC().Format(time.RFC3339Nano)
}
