package backend

import (
	"context"
	"errors"
	"net"
	"time"
)

const (
	// upstreamStallTimeouts is how many timeouts in a row make a list request
	// stop waiting for an upstream.
	upstreamStallTimeouts = 2
	// upstreamStallMinWait keeps a request that had little time left (queued
	// work, a late join) from counting as the upstream's timeout.
	upstreamStallMinWait = 5 * time.Second
	// upstreamStallGrace is what a stalled upstream still gets after every
	// other upstream has answered.
	upstreamStallGrace = time.Second
)

type upstreamStall struct {
	timeouts int
	last     time.Time
}

// noteListOutcome records whether one list page request timed out. kind is the
// path template: one slow endpoint must not hide behind faster ones. Only the upstream's own silence counts: a cancelled request or an HTTP
// error does not, and requests that ran at the same time count once.
func (c *UpstreamClient) noteListOutcome(kind string, started time.Time, err error) {
	if c == nil || kind == "" {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		delete(c.stalls, kind)
		return
	}
	var netErr net.Error
	timedOut := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
	stall := c.stalls[kind]
	if !timedOut || now.Sub(started) < upstreamStallMinWait || started.Before(stall.last) {
		return
	}
	stall.timeouts++
	stall.last = now
	if c.stalls == nil {
		c.stalls = map[string]upstreamStall{}
	}
	c.stalls[kind] = stall
	if stall.timeouts == upstreamStallTimeouts && c.logger != nil {
		c.logger.Warnf("[%s] %s timed out %d times in a row; lists no longer wait for it until it answers", c.Name, kind, stall.timeouts)
	}
}

// listStalled reports whether lists should stop waiting for this upstream. The
// request is still sent every time, so its first answer clears the state.
func (c *UpstreamClient) listStalled(kind string) bool {
	if c == nil || kind == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.stalls[kind].timeouts >= upstreamStallTimeouts
}

// stalledTasks marks the tasks a list does not wait for. Without any healthy
// upstream there is nothing to answer with, so none is marked.
func stalledTasks(tasks []upstreamTask) (stalled []bool, healthy int) {
	stalled = make([]bool, len(tasks))
	for i, task := range tasks {
		stalled[i] = task.client.listStalled(task.kind)
		if !stalled[i] {
			healthy++
		}
	}
	if healthy == 0 {
		return make([]bool, len(tasks)), len(tasks)
	}
	return stalled, healthy
}
