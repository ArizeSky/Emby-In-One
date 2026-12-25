package backend

import (
	"context"
	"sync"
	"time"
)

const (
	loginMaxFailures   = 5
	loginMaxWaiters    = 32
	loginWaitTimeout   = 5 * time.Second
	loginLockoutWindow = 15 * time.Minute
	loginMaxTrackedIPs = 10000
)

// loginRateLimiter tracks per-IP login attempts.
type loginRateLimiter struct {
	mu       sync.Mutex
	attempts map[string]*loginAttempt
}

type loginAttempt struct {
	failures int
	inFlight int
	waiters  int
	changed  chan struct{}
	lastFail time.Time
}

func (a *loginAttempt) expired(now time.Time) bool {
	return now.Sub(a.lastFail) > loginLockoutWindow
}

func (a *loginAttempt) lockedOut() bool {
	return a.failures+a.inFlight >= loginMaxFailures
}

func (a *loginAttempt) available(now time.Time) bool {
	if a == nil {
		return true
	}
	if a.expired(now) {
		return a.inFlight < loginMaxFailures
	}
	return !a.lockedOut()
}

// Reserve after parsing and before hashing. An expired failure window must
// not free a slot still being used by another credential check.
func (l *loginRateLimiter) reserve(ctx context.Context, ip string) *loginAttempt {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	if l.attempts == nil {
		l.attempts = make(map[string]*loginAttempt)
	}
	a := l.attempts[ip]
	if a == nil {
		if len(l.attempts) >= loginMaxTrackedIPs {
			l.evictOne()
			if len(l.attempts) >= loginMaxTrackedIPs {
				return nil
			}
		}
		a = &loginAttempt{}
		l.attempts[ip] = a
	}
	// All waiters for this IP share a wakeup. A single deadline covers
	// repeated wakeups when another request takes the newly freed slot.
	var cancel context.CancelFunc
	for ctx.Err() == nil {
		if a.expired(time.Now()) {
			a.failures = 0
		}
		if !a.lockedOut() {
			a.inFlight++
			return a
		}
		if a.failures >= loginMaxFailures || a.waiters >= loginMaxWaiters {
			return nil
		}
		if cancel == nil {
			ctx, cancel = context.WithTimeout(ctx, loginWaitTimeout)
			defer cancel()
		}
		if a.changed == nil {
			a.changed = make(chan struct{})
		}
		changed := a.changed
		a.waiters++
		l.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		l.mu.Lock()
		a.waiters--
	}
	l.dropIdle(ip, a)
	return nil
}

func (l *loginRateLimiter) dropIdle(ip string, a *loginAttempt) {
	if a.inFlight == 0 && a.waiters == 0 && a.failures == 0 {
		delete(l.attempts, ip)
	}
}

func (l *loginRateLimiter) finish(ip string, a *loginAttempt, failed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a.inFlight--
	if failed {
		now := time.Now()
		if a.expired(now) {
			a.failures = 0
		}
		a.failures++
		a.lastFail = now
	}
	if a.changed != nil {
		close(a.changed)
		a.changed = nil
	}
	l.dropIdle(ip, a)
}

// evictOne frees a single slot for a new IP. An expired entry goes first, then the
// oldest entry that is not currently locked out, so a flood of spoofed IPs cannot
// clear a live lockout. When every entry is locked out, the oldest is dropped
// anyway to keep the table bounded.
func (l *loginRateLimiter) evictOne() {
	now := time.Now()
	oldestIP, oldest := "", time.Time{}
	evictableIP, evictable := "", time.Time{}
	for ip, attempt := range l.attempts {
		if attempt.inFlight != 0 || attempt.waiters != 0 {
			continue
		}
		if attempt.expired(now) {
			delete(l.attempts, ip)
			return
		}
		if oldestIP == "" || attempt.lastFail.Before(oldest) {
			oldestIP, oldest = ip, attempt.lastFail
		}
		if !attempt.lockedOut() && (evictableIP == "" || attempt.lastFail.Before(evictable)) {
			evictableIP, evictable = ip, attempt.lastFail
		}
	}
	if evictableIP == "" {
		evictableIP = oldestIP
	}
	if evictableIP != "" {
		delete(l.attempts, evictableIP)
	}
}

func (l *loginRateLimiter) cleanup() {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for ip, attempt := range l.attempts {
		if attempt.inFlight != 0 || attempt.waiters != 0 {
			continue
		}
		if attempt.expired(now) {
			delete(l.attempts, ip)
		}
	}
}
