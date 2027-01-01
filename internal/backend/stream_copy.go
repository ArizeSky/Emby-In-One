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
	streamCopyBufferSize = 64 * 1024
)

var streamCopyBuffers = sync.Pool{New: func() any { return new([streamCopyBufferSize]byte) }}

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
			mediaBytesForwarded.Add(int64(n))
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
	case errors.Is(req.PrefixErr, io.EOF):
		// The prefetched read reached the body's natural end; the trusted-length
		// check still applies, so a short first read is not silently success.
		return finish(streamCopyLengthOutcome(written, req.ExpectedLen), nil)
	case errors.Is(req.PrefixErr, io.ErrUnexpectedEOF):
		// ErrUnexpectedEOF is the transport reporting that a response body ended
		// before the length it promised. It is truncation only when a trusted
		// length is short; without one it is a failed read, never a completion.
		outcome, cause := streamCopyEarlyEnd(written, req.ExpectedLen, req.PrefixErr)
		return finish(outcome, cause)
	default:
		// n>0 was written above; the same read's failure is handled afterwards.
		return finish(streamCopyOutcomeUpstreamReadFailed, req.PrefixErr)
	}

	buffer := streamCopyBuffers.Get().(*[streamCopyBufferSize]byte)
	defer streamCopyBuffers.Put(buffer)
	watch := newStreamIdleWatch(req)
	for {
		if err := ctx.Err(); err != nil {
			return finish(streamCopyOutcomeDownstreamCanceled, err)
		}
		read, readErr, timedOut := watch.read(req.Body, buffer[:])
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
			if errors.Is(readErr, io.ErrUnexpectedEOF) {
				outcome, cause := streamCopyEarlyEnd(written, req.ExpectedLen, readErr)
				return finish(outcome, cause)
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

// streamCopyEarlyEnd classifies a body that io.ErrUnexpectedEOF ended before the
// read returned a natural EOF. With a trusted length a short body is truncation;
// a full trusted body that still reported the error is complete. Without a
// trusted length the response framing was chunked/unknown, so the error is not a
// legal end: it stays an upstream read failure instead of becoming a success.
// 中文：有可信长度承诺时，短体是截断；没有可信长度时，读错误必须算失败，不能当完成。
func streamCopyEarlyEnd(written, expected int64, readErr error) (streamCopyOutcome, error) {
	if expected >= 0 {
		if written < expected {
			return streamCopyOutcomeLengthTruncated, nil
		}
		return streamCopyOutcomeComplete, nil
	}
	return streamCopyOutcomeUpstreamReadFailed, readErr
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

// streamIdleWatch reuses a timer across sequential reads. If Stop reports expiry,
// read waits for the cancel callback before returning or rearming the timer.
type streamIdleWatch struct {
	timeout time.Duration
	cancel  func()
	timer   *time.Timer
	fired   chan struct{}
}

func newStreamIdleWatch(req streamCopyRequest) *streamIdleWatch {
	if req.IdleTimeout <= 0 || req.CancelRead == nil {
		return nil
	}
	return &streamIdleWatch{timeout: req.IdleTimeout, cancel: req.CancelRead, fired: make(chan struct{}, 1)}
}

// read performs one blocking read under the optional idle deadline and reports
// whether the deadline (rather than the reader) ended the read.
func (w *streamIdleWatch) read(body io.Reader, buffer []byte) (int, error, bool) {
	if w == nil {
		read, err := body.Read(buffer)
		return read, err, false
	}
	if w.timer == nil {
		w.timer = time.AfterFunc(w.timeout, func() {
			w.cancel()
			w.fired <- struct{}{}
		})
	} else {
		w.timer.Reset(w.timeout)
	}
	read, err := body.Read(buffer)
	if w.timer.Stop() {
		return read, err, false
	}
	<-w.fired
	return read, err, true
}

// streamCopyIdleTimeout is the single source of the configured upstream read-idle
// timeout: timeouts.streamIdle milliseconds, 0 (default) disables the watchdog.
// 中文：读空闲来自 timeouts.streamIdle（毫秒），默认 0 关闭，并做上界钳制防溢出。
// The value is clamped to the same one-hour ceiling the other timeout options use,
// so a hand-edited config cannot overflow the duration or arm an absurd timer. The
// admin panel/README surface is deliberately left to the parent integration.
func streamCopyIdleTimeout(a *App) time.Duration {
	if a == nil || a.ConfigStore == nil {
		return 0
	}
	millis := a.ConfigStore.Snapshot().Timeouts.StreamIdle
	if millis <= 0 {
		return 0
	}
	if millis > maxTimeoutMillis {
		millis = maxTimeoutMillis
	}
	return time.Duration(millis) * time.Millisecond
}

// streamCopyReadIdlePrefix performs the bounded first read of a successful media
// response before its status is committed, under the same per-read idle deadline
// copyStreamBody uses. It returns the bytes read, the error that same read
// returned, and whether the idle deadline (rather than the reader) ended the
// read. Callers that see no bytes and a deadline can still answer 504; once bytes
// exist the response is committed and the shared copy entry writes them before
// handling the same read's error.
// 中文：首读在提交状态行前进行；只有已读出字节才提交，否则超时可明确回 504。
func streamCopyReadIdlePrefix(body io.Reader, buffer []byte, idle time.Duration, cancelRead func()) (int, error, bool) {
	watch := newStreamIdleWatch(streamCopyRequest{IdleTimeout: idle, CancelRead: cancelRead})
	if watch == nil {
		return 0, nil, false
	}
	for {
		read, err, timedOut := watch.read(body, buffer)
		// A reader is allowed to return (0, nil); keep reading until it produces
		// something, ends or the idle deadline aborts the fetch.
		if read > 0 || err != nil || timedOut {
			return read, err, timedOut
		}
	}
}

// copyMediaStreamBody relays one upstream media body through the shared copy
// entry and records its safe accounting line. It is the no-prefix/no-cancel form
// kept for callers whose fetch lifetime is already bounded (handoff reads and the
// unit fixture); exits that implement the configurable read idle use the cancelable
// form below.
func (a *App) copyMediaStreamBody(w http.ResponseWriter, r *http.Request, resp *http.Response, exit string) streamCopyResult {
	return a.copyMediaStreamBodyWithCancel(w, r, resp, exit, nil, nil, nil)
}

// copyMediaStreamBodyWithCancel relays one upstream media body with an optional
// prefetched first segment and the cancel func of the upstream fetch. The copy
// layer never creates the fetch; it only arms the per-read timer and calls
// cancelRead when a blocked read exceeds timeouts.streamIdle, so the caller must
// have created the upstream request from a cancelable child context.
func (a *App) copyMediaStreamBodyWithCancel(w http.ResponseWriter, r *http.Request, resp *http.Response, exit string, prefix []byte, prefixErr error, cancelRead func()) streamCopyResult {
	return a.copyMediaStreamBodyWithCancelAndActivity(w, r, resp, exit, prefix, prefixErr, cancelRead, nil)
}

// copyMediaStreamBodyWithCancelAndActivity is the same relay with a liveness
// callback invoked after every successful media write. The stream exits use it
// to keep a capacity unit alive for as long as bytes are actually delivered.
func (a *App) copyMediaStreamBodyWithCancelAndActivity(w http.ResponseWriter, r *http.Request, resp *http.Response, exit string, prefix []byte, prefixErr error, cancelRead func(), activity func()) streamCopyResult {
	result := copyStreamBody(w, streamCopyRequest{
		Ctx:         r.Context(),
		Body:        resp.Body,
		Prefix:      prefix,
		PrefixErr:   prefixErr,
		ExpectedLen: streamCopyExpectedLength(resp),
		Activity:    activity,
		IdleTimeout: streamCopyIdleTimeout(a),
		CancelRead:  cancelRead,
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
