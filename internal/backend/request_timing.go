package backend

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	slowRequestThreshold = 3 * time.Second
	slowPhaseThreshold   = 200 * time.Millisecond
	slowRequestMaxPhases = 24
)

// requestTiming collects the slow steps of one client request, so a single log
// line can tell waiting in our own queue apart from waiting for an upstream.
// Names carry no ids, query values, addresses or credentials.
type requestTiming struct {
	mu     sync.Mutex
	phases []string
}

// notePhase records one step of the client request that owns ctx. Steps too
// short to matter, and work done outside a client request, are ignored.
func notePhase(ctx context.Context, name string, started time.Time) {
	elapsed := time.Since(started)
	if ctx == nil || elapsed < slowPhaseThreshold {
		return
	}
	trace, _ := ctx.Value(outboundTraceKey{}).(*outboundTrace)
	if trace == nil {
		return
	}
	trace.timing.mu.Lock()
	defer trace.timing.mu.Unlock()
	if len(trace.timing.phases) < slowRequestMaxPhases {
		trace.timing.phases = append(trace.timing.phases, fmt.Sprintf("%s=%dms", name, elapsed.Milliseconds()))
	}
}

// logSlowRequest reports a metadata request that took long. Media, images and
// sockets last as long as the client reads them and are not reported.
func (a *App) logSlowRequest(w http.ResponseWriter, r *http.Request, trace *outboundTrace, status int, elapsed time.Duration) {
	if elapsed < slowRequestThreshold {
		return
	}
	abandoned := r.Context().Err() != nil
	contentType := w.Header().Get("Content-Type")
	if !strings.HasPrefix(contentType, "application/json") &&
		!(abandoned && contentType == "" && r.Header.Get("Upgrade") == "") {
		return
	}
	trace.timing.mu.Lock()
	phases := strings.Join(trace.timing.phases, " ")
	trace.timing.mu.Unlock()
	query := r.URL.Query()
	a.Logger.Infof("slow request: %s %s status=%d total=%dms abandoned=%t preview=%t [%s] [trace:%s]",
		r.Method, loggedPath(r), status, elapsed.Milliseconds(), abandoned, queryValue(query, "EioPreview") == "1", phases, trace.id)
}
