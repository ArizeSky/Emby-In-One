package backend

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

const defaultRetryJitterPercent = 30

// One live setting per pool. A settings save never reschedules an existing deadline.
type retryTiming struct {
	percent atomic.Int32
	mu      sync.Mutex
	draw    func(int64) int64
}

func (t *retryTiming) extra(maximum time.Duration) time.Duration {
	if maximum <= 0 {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	draw := t.draw
	if draw == nil {
		draw = rand.Int64N
	}
	return time.Duration(draw(int64(maximum) + 1))
}

func (t *retryTiming) delay(base time.Duration) time.Duration {
	if t == nil || base <= 0 {
		return base
	}
	return base + t.extra(min(time.Hour, base*time.Duration(t.percent.Load())/100))
}

func (t *retryTiming) stagger(ctx context.Context) bool {
	if t == nil || t.percent.Load() == 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(t.extra(3 * time.Second))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
