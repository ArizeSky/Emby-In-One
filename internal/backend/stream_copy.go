package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// This file is the single media-copy entry: every response body relayed
// byte-for-byte to a client (native stream relay, opaque HLS/segment resource,
// playback handoff read) goes through copyStreamBody, so all three exits share
// one bounded buffer, one attribution of a failed copy and one accounting line.
// Nothing here writes a playback event, touches a lease or decides cache
// semantics; those stay at the call site.

const (
	// streamCopyBufferSize is the fixed copy buffer. Media bytes are streamed,
	// never buffered whole, so memory use per request stays bounded regardless of
	// the item size or how slowly the client reads.
	streamCopyBufferSize = 32 * 1024
)

// streamCopyOutcome is the safe classification of one completed copy. It is the
// only classification that is logged (never a URL or a token), and it separates
// the plan §C.3 cases: upstream wait/read failure, length truncation, downstream
// cancellation and downstream write failure.
type streamCopyOutcome uint8

const (
	streamCopyOutcomeComplete streamCopyOutcome = iota
	streamCopyOutcomeUpstreamIdleTimeout
	streamCopyOutcomeUpstreamReadFailed
	streamCopyOutcomeLengthTruncated
	streamCopyOutcomeDownstreamCanceled
	streamCopyOutcomeDownstreamWriteFailed
)

// String keeps the accounting line stable for log parsing and tests.
func (o streamCopyOutcome) String() string {
	switch o {
	case streamCopyOutcomeComplete:
		return "complete"
	case streamCopyOutcomeUpstreamIdleTimeout:
		return "upstream-idle-timeout"
	case streamCopyOutcomeUpstreamReadFailed:
		return "upstream-read-failed"
	case streamCopyOutcomeLengthTruncated:
		return "length-truncated"
	case streamCopyOutcomeDownstreamCanceled:
		return "downstream-canceled"
	case streamCopyOutcomeDownstreamWriteFailed:
		return "downstream-write-failed"
	default:
		return "unknown"
	}
}

// streamCopyResult reports what the copy actually did and why it ended.
type streamCopyResult struct {
	BytesWritten int64
	Duration     time.Duration
	Outcome      streamCopyOutcome
	// Err is the raw cause for diagnostics. Callers must redact it before a log
	// line and must never render it into a client response.
	Err error
}

// Complete reports that the body reached its natural or trusted-length end.
func (r streamCopyResult) Complete() bool { return r.Outcome == streamCopyOutcomeComplete }

// streamCopyRequest describes one copy.
type streamCopyRequest struct {
	// Ctx is the inbound request context: its cancellation is the downstream
	// cancel signal and is attributed first, before any upstream error.
	Ctx context.Context
	// Body is the upstream media body.
	Body io.Reader
	// Prefix is an already-read first segment (the handoff proves content before
	// it commits the response). PrefixErr is the error that same read returned; a
	// reader that ended there reports EOF/ErrUnexpectedEOF.
	Prefix    []byte
	PrefixErr error
	// ExpectedLen is the trusted length of this response segment, or a negative
	// value when the upstream framing proves no length (chunked). Only a trusted
	// length can classify a short body as truncation.
	ExpectedLen int64
	// Activity runs after every successful write (the prefix included). It is the
	// caller's lease/limiter keepalive; the copy layer only reports progress.
	Activity func()
	// IdleTimeout, when positive, bounds one blocking upstream read. On expiry
	// CancelRead aborts the in-flight upstream request and the read is classified
	// as an idle timeout unless the client already canceled.
	IdleTimeout time.Duration
	// CancelRead aborts the upstream fetch Body belongs to. Required for
	// IdleTimeout to be enforceable.
	CancelRead func()
}

// copyStreamBody copies Body to w under the shared rules:
//   - a fixed bounded buffer;
//   - bytes read before an error are written before that error is handled;
//   - a natural EOF is success; a trusted shorter length is truncation;
//   - downstream cancellation wins over every other classification.
func copyStreamBody(w io.Writer, req streamCopyRequest) streamCopyResult {
	started := time.Now()
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	written := int64(0)
	finish := func(outcome streamCopyOutcome, err error) streamCopyResult {
		if ctx.Err() != nil {
			outcome, err = streamCopyOutcomeDownstreamCanceled, ctx.Err()
		}
		return streamCopyResult{BytesWritten: written, Duration: time.Since(started), Outcome: outcome, Err: err}
	}
	writeBody := func(p []byte) (streamCopyOutcome, error, bool) {
		n, err := w.Write(p)
		if n > 0 {
			written += int64(n)
			if req.Activity != nil {
				req.Activity()
			}
		}
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				return streamCopyOutcomeDownstreamCanceled, err, true
			}
			return streamCopyOutcomeDownstreamWriteFailed, err, true
		}
		if n != len(p) {
			return streamCopyOutcomeDownstreamWriteFailed, io.ErrShortWrite, true
		}
		return streamCopyOutcomeComplete, nil, false
	}

	if len(req.Prefix) > 0 {
		if outcome, err, failed := writeBody(req.Prefix); failed {
			return finish(outcome, err)
		}
	}
	switch {
	case req.PrefixErr == nil:
	case ctx.Err() != nil || errors.Is(req.PrefixErr, context.Canceled):
		return finish(streamCopyOutcomeDownstreamCanceled, ctx.Err())
	case errors.Is(req.PrefixErr, io.EOF), errors.Is(req.PrefixErr, io.ErrUnexpectedEOF):
		// The prefetched read already ended the body; the trusted-length check
		// below still applies, so a short first read is not silently success.
		return finish(streamCopyLengthOutcome(written, req.ExpectedLen), nil)
	default:
		// n>0 was written above; the same read's failure is handled afterwards.
		return finish(streamCopyOutcomeUpstreamReadFailed, req.PrefixErr)
	}

	buffer := make([]byte, streamCopyBufferSize)
	watch := newStreamIdleWatch(req)
	for {
		if err := ctx.Err(); err != nil {
			return finish(streamCopyOutcomeDownstreamCanceled, err)
		}
		read, readErr, timedOut := watch.read(req.Body, buffer)
		if read > 0 {
			if outcome, err, failed := writeBody(buffer[:read]); failed {
				return finish(outcome, err)
			}
		}
		if ctx.Err() != nil {
			return finish(streamCopyOutcomeDownstreamCanceled, ctx.Err())
		}
		if timedOut {
			return finish(streamCopyOutcomeUpstreamIdleTimeout, context.DeadlineExceeded)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return finish(streamCopyLengthOutcome(written, req.ExpectedLen), nil)
			}
			if errors.Is(readErr, context.Canceled) && ctx.Err() == nil {
				// The proxy's own idle guard canceled the upstream fetch; a client
				// cancel was already attributed above.
				return finish(streamCopyOutcomeUpstreamIdleTimeout, readErr)
			}
			return finish(streamCopyOutcomeUpstreamReadFailed, readErr)
		}
	}
}

// streamCopyLengthOutcome separates a natural end from truncation. Only bytes
// promised by a trusted length can be missing; a chunked response (negative
// expected length) completes at its natural EOF.
func streamCopyLengthOutcome(written, expected int64) streamCopyOutcome {
	if expected >= 0 && written < expected {
		return streamCopyOutcomeLengthTruncated
	}
	return streamCopyOutcomeComplete
}

// streamCopyExpectedLength returns the trusted byte length of this response
// segment. A Range answer (206) is judged by its own Content-Length, a full 200
// by its Content-Length; a chunked answer has no trustworthy length, so a
// natural EOF must be accepted instead of reported as truncation.
func streamCopyExpectedLength(resp *http.Response) int64 {
	if resp == nil {
		return -1
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
	default:
		return -1
	}
	if resp.ContentLength < 0 {
		return -1
	}
	return resp.ContentLength
}

// streamIdleWatch enforces the optional per-read deadline. One timer is armed
// before each blocking Read and stopped as soon as it returns; the mutex plus
// generation make a callback that is already scheduled when the read finishes a
// no-op, so a late callback cannot cancel the next read.
type streamIdleWatch struct {
	timeout    time.Duration
	cancel     func()
	mu         sync.Mutex
	active     bool
	generation uint64
	timedOut   bool
}

func newStreamIdleWatch(req streamCopyRequest) *streamIdleWatch {
	watch := &streamIdleWatch{timeout: req.IdleTimeout, cancel: req.CancelRead}
	if watch.timeout <= 0 || watch.cancel == nil {
		return nil
	}
	return watch
}

// read performs one blocking read under the optional idle deadline and reports
// whether the deadline (rather than the reader) ended the read.
func (w *streamIdleWatch) read(body io.Reader, buffer []byte) (int, error, bool) {
	if w == nil {
		read, err := body.Read(buffer)
		return read, err, false
	}
	w.mu.Lock()
	w.generation++
	generation := w.generation
	w.active = true
	w.timedOut = false
	w.mu.Unlock()
	timer := time.AfterFunc(w.timeout, func() {
		w.mu.Lock()
		fire := w.active && w.generation == generation
		if fire {
			w.active = false
			w.timedOut = true
		}
		w.mu.Unlock()
		if fire {
			w.cancel()
		}
	})
	read, err := body.Read(buffer)
	timer.Stop()
	w.mu.Lock()
	if w.generation == generation {
		w.active = false
	}
	timedOut := w.generation == generation && w.timedOut
	w.mu.Unlock()
	return read, err, timedOut
}

// streamCopyIdleTimeout is the single place a configured upstream read-idle
// timeout would come from. TimeoutsConfig has no StreamIdle field (plan §C keeps
// the default unconfigured and does not widen the config surface here), so the
// value is zero and the per-read watchdog stays inert. A future field only has
// to be read here.
func streamCopyIdleTimeout(*App) time.Duration { return 0 }

// copyMediaStreamBody relays one upstream media body through the shared copy
// entry and records its safe accounting line. When an idle timeout is eventually
// configured, the exit must create the upstream request context with a cancel
// func before the fetch and pass that func as CancelRead: the copy layer only
// arms the per-read timer, it never creates the request.
func (a *App) copyMediaStreamBody(w http.ResponseWriter, r *http.Request, resp *http.Response, exit string) streamCopyResult {
	result := copyStreamBody(w, streamCopyRequest{
		Ctx:         r.Context(),
		Body:        resp.Body,
		ExpectedLen: streamCopyExpectedLength(resp),
		IdleTimeout: streamCopyIdleTimeout(a),
	})
	a.logStreamCopy(r, exit, result)
	return result
}

// logStreamCopy records the per-response accounting: trace id, exit, elapsed
// time, bytes and classification. The URL, its query string, the upstream host
// and every credential are deliberately absent.
func (a *App) logStreamCopy(r *http.Request, exit string, result streamCopyResult) {
	if a.Logger == nil {
		return
	}
	a.Logger.Infof("media_copy trace=%s exit=%s duration_ms=%d bytes=%d outcome=%s",
		playbackTraceID(r), exit, result.Duration.Milliseconds(), result.BytesWritten, result.Outcome)
}
