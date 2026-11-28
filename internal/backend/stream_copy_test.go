package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests cover the shared media-copy entry with controlled readers and
// writers only: no real upstream, no production path. The handler-level exits
// that use the entry are exercised by client_resource_response_test.go.

var errStreamCopyBoom = errors.New("stream copy test: upstream read failure")

// streamCopySizeReader records the largest Read size requested, proving the copy
// engine uses its fixed bounded buffer instead of a whole-body allocation.
type streamCopySizeReader struct {
	reader  io.Reader
	maxRead int
}

func (r *streamCopySizeReader) Read(p []byte) (int, error) {
	if len(p) > r.maxRead {
		r.maxRead = len(p)
	}
	return r.reader.Read(p)
}

// streamCopyErrorReader returns its payload together with an error on the same
// read, so the "n>0 is written before the same read's error" rule is observable.
type streamCopyErrorReader struct {
	payload []byte
	err     error
	sent    bool
}

func (r *streamCopyErrorReader) Read(p []byte) (int, error) {
	if r.sent {
		return 0, io.EOF
	}
	r.sent = true
	return copy(p, r.payload), r.err
}

// streamCopyBlockingReader serves its payload first, then blocks until the copy's
// idle guard aborts the read.
type streamCopyBlockingReader struct {
	payload []byte
	release chan struct{}
	sent    bool
}

func (r *streamCopyBlockingReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, r.payload), nil
	}
	<-r.release
	return 0, context.Canceled
}

// streamCopyFailWriter fails every write, optionally after accepting n bytes.
type streamCopyFailWriter struct {
	accepted int
	err      error
}

func (w *streamCopyFailWriter) Write(p []byte) (int, error) {
	n := w.accepted
	if n > len(p) {
		n = len(p)
	}
	return n, w.err
}

// streamCopyShortWriter accepts one byte less than offered without an error; the
// copy must classify the short write instead of retrying with lost bytes.
type streamCopyShortWriter struct{}

func (streamCopyShortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

func TestStreamCopyBoundedBufferAndCompleteAccounting(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 8000) // 128000 bytes
	reader := &streamCopySizeReader{reader: bytes.NewReader(payload)}
	var out bytes.Buffer
	result := copyStreamBody(&out, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        reader,
		ExpectedLen: int64(len(payload)),
	})
	if !result.Complete() {
		t.Fatalf("outcome = %s, want complete (err=%v)", result.Outcome, result.Err)
	}
	if result.BytesWritten != int64(len(payload)) || out.Len() != len(payload) {
		t.Fatalf("bytes written = %d (buffer %d), want %d", result.BytesWritten, out.Len(), len(payload))
	}
	if !bytes.Equal(out.Bytes(), payload) {
		t.Fatal("copied bytes differ from the source payload")
	}
	if reader.maxRead != streamCopyBufferSize {
		t.Fatalf("largest read = %d, want the fixed %d-byte buffer", reader.maxRead, streamCopyBufferSize)
	}
	if result.Duration < 0 {
		t.Fatalf("negative duration %v", result.Duration)
	}
}

func TestStreamCopyWritesBytesBeforeSameReadError(t *testing.T) {
	var out bytes.Buffer
	result := copyStreamBody(&out, streamCopyRequest{
		Ctx:  context.Background(),
		Body: &streamCopyErrorReader{payload: []byte("xyz"), err: errStreamCopyBoom},
	})
	if out.String() != "xyz" || result.BytesWritten != 3 {
		t.Fatalf("payload before the read error was lost: out=%q bytes=%d", out.String(), result.BytesWritten)
	}
	if result.Outcome != streamCopyOutcomeUpstreamReadFailed || !errors.Is(result.Err, errStreamCopyBoom) {
		t.Fatalf("outcome=%s err=%v, want the upstream read failure", result.Outcome, result.Err)
	}

	// The same rule must hold for the prefetched prefix: the prefix bytes are
	// written before the prefix's own read error is handled.
	out.Reset()
	result = copyStreamBody(&out, streamCopyRequest{
		Ctx:       context.Background(),
		Body:      strings.NewReader(""),
		Prefix:    []byte("abc"),
		PrefixErr: errStreamCopyBoom,
	})
	if out.String() != "abc" || result.BytesWritten != 3 {
		t.Fatalf("prefix before the read error was lost: out=%q bytes=%d", out.String(), result.BytesWritten)
	}
	if result.Outcome != streamCopyOutcomeUpstreamReadFailed || !errors.Is(result.Err, errStreamCopyBoom) {
		t.Fatalf("prefix outcome=%s err=%v, want the upstream read failure", result.Outcome, result.Err)
	}
}

func TestStreamCopyTrustedLengthAndNaturalEOF(t *testing.T) {
	for _, tc := range []struct {
		name        string
		body        string
		expected    int64
		prefix      []byte
		prefixErr   error
		wantOutcome streamCopyOutcome
	}{
		{"complete-trusted", "abc", 3, nil, nil, streamCopyOutcomeComplete},
		{"truncated-trusted", "abc", 5, nil, nil, streamCopyOutcomeLengthTruncated},
		{"chunked-natural-eof", "abc", -1, nil, nil, streamCopyOutcomeComplete},
		{"empty-legal", "", 0, nil, nil, streamCopyOutcomeComplete},
		{"empty-truncated", "", 2, nil, nil, streamCopyOutcomeLengthTruncated},
		{"prefix-eof-complete", "", 2, []byte("ab"), io.EOF, streamCopyOutcomeComplete},
		{"prefix-eof-truncated", "", 4, []byte("ab"), io.EOF, streamCopyOutcomeLengthTruncated},
		{"prefix-unexpected-eof", "", 4, []byte("ab"), io.ErrUnexpectedEOF, streamCopyOutcomeLengthTruncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			result := copyStreamBody(&out, streamCopyRequest{
				Ctx:         context.Background(),
				Body:        strings.NewReader(tc.body),
				Prefix:      tc.prefix,
				PrefixErr:   tc.prefixErr,
				ExpectedLen: tc.expected,
			})
			if result.Outcome != tc.wantOutcome {
				t.Fatalf("outcome = %s, want %s (err=%v)", result.Outcome, tc.wantOutcome, result.Err)
			}
			if got := out.String(); got != string(tc.prefix)+tc.body {
				t.Fatalf("copied %q, want %q", got, string(tc.prefix)+tc.body)
			}
		})
	}
}

func TestStreamCopyCancelWinsOverOtherFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	result := copyStreamBody(&out, streamCopyRequest{
		Ctx:  ctx,
		Body: strings.NewReader("media"),
	})
	if result.Outcome != streamCopyOutcomeDownstreamCanceled {
		t.Fatalf("outcome = %s, want downstream-canceled", result.Outcome)
	}
	if result.BytesWritten != 0 {
		t.Fatalf("wrote %d bytes after the client canceled", result.BytesWritten)
	}

	// A write failure on a live request is a downstream write failure; the same
	// failure on a canceled request must be attributed to the cancellation.
	live := copyStreamBody(&streamCopyFailWriter{err: errors.New("client gone")}, streamCopyRequest{
		Ctx:  context.Background(),
		Body: strings.NewReader("media"),
	})
	if live.Outcome != streamCopyOutcomeDownstreamWriteFailed {
		t.Fatalf("live outcome = %s, want downstream-write-failed", live.Outcome)
	}
	canceledCtx, cancelCanceled := context.WithCancel(context.Background())
	cancelCanceled()
	canceled := copyStreamBody(&streamCopyFailWriter{err: errors.New("client gone")}, streamCopyRequest{
		Ctx:  canceledCtx,
		Body: strings.NewReader("media"),
	})
	if canceled.Outcome != streamCopyOutcomeDownstreamCanceled {
		t.Fatalf("canceled outcome = %s, want downstream-canceled", canceled.Outcome)
	}

	// Bytes accepted before the write error still count, and a short write is not
	// mistaken for success.
	partial := copyStreamBody(&streamCopyFailWriter{accepted: 2, err: errors.New("broken pipe")}, streamCopyRequest{
		Ctx:  context.Background(),
		Body: strings.NewReader("media"),
	})
	if partial.BytesWritten != 2 || partial.Outcome != streamCopyOutcomeDownstreamWriteFailed {
		t.Fatalf("partial write result = %d/%s, want 2/downstream-write-failed", partial.BytesWritten, partial.Outcome)
	}
	short := copyStreamBody(streamCopyShortWriter{}, streamCopyRequest{
		Ctx:  context.Background(),
		Body: strings.NewReader("media"),
	})
	if short.Outcome != streamCopyOutcomeDownstreamWriteFailed || !errors.Is(short.Err, io.ErrShortWrite) {
		t.Fatalf("short write result = %s/%v, want downstream-write-failed/short-write", short.Outcome, short.Err)
	}
}

func TestStreamCopyIdleTimeoutAbortsOnlyTheBlockingRead(t *testing.T) {
	payload := []byte("already-written-prefix")
	release := make(chan struct{})
	reader := &streamCopyBlockingReader{payload: payload, release: release}
	var out bytes.Buffer
	result := copyStreamBody(&out, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        reader,
		ExpectedLen: -1,
		IdleTimeout: 20 * time.Millisecond,
		CancelRead:  func() { close(release) },
	})
	if result.Outcome != streamCopyOutcomeUpstreamIdleTimeout {
		t.Fatalf("outcome = %s, want upstream-idle-timeout", result.Outcome)
	}
	if out.String() != string(payload) {
		t.Fatalf("bytes before the timeout were lost: %q", out.String())
	}
	if result.Duration < 20*time.Millisecond {
		t.Fatalf("duration = %v, want at least the idle timeout", result.Duration)
	}

	// A client cancel while the read is blocked is a downstream cancel, not an
	// upstream idle timeout.
	ctx, cancel := context.WithCancel(context.Background())
	release2 := make(chan struct{})
	reader2 := &streamCopyBlockingReader{payload: payload, release: release2}
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
		close(release2)
	}()
	result = copyStreamBody(&bytes.Buffer{}, streamCopyRequest{
		Ctx:         ctx,
		Body:        reader2,
		ExpectedLen: -1,
		IdleTimeout: time.Second,
		CancelRead:  func() {},
	})
	if result.Outcome != streamCopyOutcomeDownstreamCanceled {
		t.Fatalf("outcome = %s, want downstream-canceled", result.Outcome)
	}
}

// streamCopyPacedReader emits chunks with a delay before each read. Every
// individual read stays under the idle deadline while the whole body takes
// longer, proving the idle guard is per read and not a total-transfer timeout.
type streamCopyPacedReader struct {
	chunk     []byte
	remaining int
	delay     time.Duration
}

func (r *streamCopyPacedReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	time.Sleep(r.delay)
	r.remaining--
	return copy(p, r.chunk), nil
}

// streamCopyStallReader never returns from its first read until the copy's idle
// guard cancels the upstream fetch.
type streamCopyStallReader struct{ release chan struct{} }

func (r *streamCopyStallReader) Read([]byte) (int, error) {
	<-r.release
	return 0, context.Canceled
}

// streamCopySlowWriter accepts every byte but takes delay per write, modelling a
// client that drains slower than the upstream produces.
type streamCopySlowWriter struct {
	delay  time.Duration
	writes int
	bytes  int64
}

func (w *streamCopySlowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	w.writes++
	w.bytes += int64(len(p))
	return len(p), nil
}

func TestStreamCopySlowReaderAndSlowWriterStayCorrect(t *testing.T) {
	// A slow but progressing upstream must not be killed by the per-read idle
	// deadline: each read finishes well inside it although the body takes longer.
	paced := &streamCopyPacedReader{chunk: []byte("ab"), remaining: 3, delay: 5 * time.Millisecond}
	var out bytes.Buffer
	result := copyStreamBody(&out, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        paced,
		ExpectedLen: 6,
		IdleTimeout: 100 * time.Millisecond,
		CancelRead:  func() { t.Error("idle guard canceled a progressing read") },
	})
	if !result.Complete() || result.BytesWritten != 6 || out.String() != "ababab" {
		t.Fatalf("paced copy = %s/%d/%q", result.Outcome, result.BytesWritten, out.String())
	}

	// A slow downstream drain keeps the data intact and reports every write as
	// progress through the activity hook.
	slow := &streamCopySlowWriter{delay: 5 * time.Millisecond}
	progress := 0
	result = copyStreamBody(slow, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        bytes.NewReader(bytes.Repeat([]byte("x"), 100*1024)),
		ExpectedLen: 100 * 1024,
		Activity:    func() { progress++ },
	})
	if !result.Complete() || result.BytesWritten != 100*1024 || slow.bytes != 100*1024 {
		t.Fatalf("slow write copy = %s/%d/%d", result.Outcome, result.BytesWritten, slow.bytes)
	}
	if slow.writes < 2 || progress < 2 {
		t.Fatalf("expected several bounded writes and activity calls, got writes=%d activity=%d", slow.writes, progress)
	}
}

func TestStreamCopyIdleTimeoutOnFirstRead(t *testing.T) {
	release := make(chan struct{})
	var cancelCalls atomic.Int32
	result := copyStreamBody(&bytes.Buffer{}, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        &streamCopyStallReader{release: release},
		ExpectedLen: -1,
		IdleTimeout: 20 * time.Millisecond,
		CancelRead: func() {
			cancelCalls.Add(1)
			close(release)
		},
	})
	if result.Outcome != streamCopyOutcomeUpstreamIdleTimeout {
		t.Fatalf("outcome = %s, want upstream-idle-timeout", result.Outcome)
	}
	if result.BytesWritten != 0 {
		t.Fatalf("first-read timeout wrote %d bytes", result.BytesWritten)
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("cancel called %d time(s), want exactly once", cancelCalls.Load())
	}
}

// TestStreamCopyIdleWatchStopsAfterEachRead pins the "read 结束撤销计时并防迟到
// 回调" rule: an armed timer that belongs to a finished read must never cancel a
// later read, and no timer may stay armed after the copy completed.
func TestStreamCopyIdleWatchStopsAfterEachRead(t *testing.T) {
	var cancels atomic.Int32
	payload := []byte("timers-must-be-disarmed")
	result := copyStreamBody(&bytes.Buffer{}, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        bytes.NewReader(payload),
		ExpectedLen: int64(len(payload)),
		IdleTimeout: 500 * time.Millisecond,
		CancelRead:  func() { cancels.Add(1) },
	})
	if !result.Complete() {
		t.Fatalf("outcome = %s, want complete", result.Outcome)
	}
	// Wait past the timeout: a timer that was left armed from the last read would
	// fire now and bump the counter.
	time.Sleep(600 * time.Millisecond)
	if got := cancels.Load(); got != 0 {
		t.Fatalf("idle guard canceled a read %d time(s) although every read finished before the deadline", got)
	}
}

// TestCopyMediaStreamBodyLogsSafeAccounting checks the per-request accounting
// line: trace, exit, duration, bytes and classification only — never the URL,
// the upstream host or a credential.
func TestCopyMediaStreamBodyLogsSafeAccounting(t *testing.T) {
	const secret = "eio-copy-accounting-upstream-secret"
	withTempApp(t, func(app *App, handler http.Handler) {
		_ = handler
		upstreamRequest := httptest.NewRequest(http.MethodGet, "http://upstream.invalid/Videos/orig/stream.mp4?api_key="+secret, nil)
		req := httptest.NewRequest(http.MethodGet, "/Videos/virtual/stream.mp4?api_key="+secret, nil)
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 4,
			Body:          io.NopCloser(strings.NewReader("data")),
			Request:       upstreamRequest,
		}
		rr := httptest.NewRecorder()
		result := app.copyMediaStreamBody(rr, req, resp, "unit-exit")
		if !result.Complete() || result.BytesWritten != 4 || rr.Body.String() != "data" {
			t.Fatalf("copy result = %s/%d body=%q", result.Outcome, result.BytesWritten, rr.Body.String())
		}

		found := false
		for _, entry := range app.Logger.Entries(0) {
			if !strings.Contains(entry.Message, "media_copy") {
				continue
			}
			found = true
			for _, want := range []string{"exit=unit-exit", "bytes=4", "outcome=complete", "trace="} {
				if !strings.Contains(entry.Message, want) {
					t.Fatalf("accounting line %q is missing %q", entry.Message, want)
				}
			}
			for _, leaked := range []string{secret, "upstream.invalid", "/Videos/orig"} {
				if strings.Contains(entry.Message, leaked) {
					t.Fatalf("accounting line leaked %q: %s", leaked, entry.Message)
				}
			}
		}
		if !found {
			t.Fatal("no media_copy accounting line was recorded")
		}
	})
}

// --- C2/C3 regressions ------------------------------------------------------

// streamCopyHTTPResponse performs one real GET against a synthetic upstream and
// returns the response whose body is a genuine net/http body.
func streamCopyHTTPResponse(t *testing.T, serverURL string) *http.Response {
	t.Helper()
	resp, err := http.Get(serverURL)
	if err != nil {
		t.Fatalf("GET %s: %v", serverURL, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// streamIdleUpstreamConfig is singleUpstreamConfig plus timeouts.streamIdle. The
// fake upstream is reachable and isolated; no real server or upstream is used.
func streamIdleUpstreamConfig(upstreamURL string, idleMillis int) string {
	config := singleUpstreamConfig(upstreamURL)
	return strings.Replace(config, "timeouts:\n  api: 30000",
		"timeouts:\n  streamIdle: "+strconv.Itoa(idleMillis)+"\n  api: 30000", 1)
}

// testStreamIdleUpstream builds the isolated fake Emby used by the idle tests: a
// normal login and a /Videos handler that flushes its headers, writes the given
// first chunk and then blocks until the proxy's fetch context is canceled.
func testStreamIdleUpstream(t *testing.T, token, firstChunk string, started chan<- struct{}, aborted chan<- struct{}) *httptest.Server {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": token, "User": map[string]any{"Id": "up-user"}})
		case strings.HasPrefix(r.URL.Path, "/Videos/"):
			if started != nil {
				select {
				case started <- struct{}{}:
				default:
				}
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", "1048576")
			w.WriteHeader(http.StatusOK)
			if firstChunk != "" {
				_, _ = io.WriteString(w, firstChunk)
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				if aborted != nil {
					select {
					case aborted <- struct{}{}:
					default:
					}
				}
			case <-time.After(5 * time.Second):
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

// TestStreamCopyTruncatedHTTPResponseClassification uses real synthetic HTTP: a
// response that declares Content-Length but ends its body early is truncation,
// while a chunked response that ends naturally is a complete copy.
func TestStreamCopyTruncatedHTTPResponseClassification(t *testing.T) {
	truncated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "abcd")
	}))
	defer truncated.Close()
	resp := streamCopyHTTPResponse(t, truncated.URL)
	if resp.ContentLength != 10 {
		t.Fatalf("synthetic response ContentLength = %d, want the declared 10", resp.ContentLength)
	}
	var out bytes.Buffer
	result := copyStreamBody(&out, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        resp.Body,
		ExpectedLen: streamCopyExpectedLength(resp),
	})
	if result.Outcome != streamCopyOutcomeLengthTruncated {
		t.Fatalf("short Content-Length outcome = %s, want length-truncated (err=%v)", result.Outcome, result.Err)
	}
	if result.BytesWritten != 4 || out.String() != "abcd" {
		t.Fatalf("truncated copy wrote %d bytes %q, want the 4 received bytes", result.BytesWritten, out.String())
	}

	chunked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush() // forces chunked framing: no trustworthy length
		}
		_, _ = io.WriteString(w, "chunked-bytes")
	}))
	defer chunked.Close()
	resp = streamCopyHTTPResponse(t, chunked.URL)
	if resp.ContentLength >= 0 {
		t.Fatalf("synthetic chunked response unexpectedly carries ContentLength=%d", resp.ContentLength)
	}
	out.Reset()
	result = copyStreamBody(&out, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        resp.Body,
		ExpectedLen: streamCopyExpectedLength(resp),
	})
	if !result.Complete() || out.String() != "chunked-bytes" {
		t.Fatalf("chunked natural EOF = %s/%q, want complete/copy of the body", result.Outcome, out.String())
	}
}

// TestStreamCopyNoTrustedLengthReadErrorIsNotSuccess pins the first-read gap: a
// read error without a trusted length is a failed upstream read, never a
// completed copy. The same bytes plus ErrUnexpectedEOF are truncation only when a
// trusted length proves bytes missing.
func TestStreamCopyNoTrustedLengthReadErrorIsNotSuccess(t *testing.T) {
	readErr := &streamCopyErrorReader{payload: []byte("abcd"), err: io.ErrUnexpectedEOF}
	var out bytes.Buffer
	result := copyStreamBody(&out, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        readErr,
		ExpectedLen: -1,
	})
	if result.Outcome != streamCopyOutcomeUpstreamReadFailed || !errors.Is(result.Err, io.ErrUnexpectedEOF) {
		t.Fatalf("no-length ErrUnexpectedEOF = %s/%v, want upstream-read-failed", result.Outcome, result.Err)
	}
	if out.String() != "abcd" {
		t.Fatalf("bytes before the same read's error were lost: %q", out.String())
	}

	out.Reset()
	result = copyStreamBody(&out, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        &streamCopyErrorReader{payload: []byte("abcd"), err: io.ErrUnexpectedEOF},
		ExpectedLen: 10,
	})
	if result.Outcome != streamCopyOutcomeLengthTruncated {
		t.Fatalf("trusted-length ErrUnexpectedEOF = %s, want length-truncated", result.Outcome)
	}

	// The prefetched first read follows the same rule: with no trusted length the
	// error is a failure, with a short trusted length it is truncation and a
	// natural EOF is a legal (possibly empty) end.
	out.Reset()
	result = copyStreamBody(&out, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        strings.NewReader(""),
		Prefix:      []byte("ab"),
		PrefixErr:   io.ErrUnexpectedEOF,
		ExpectedLen: -1,
	})
	if result.Outcome != streamCopyOutcomeUpstreamReadFailed {
		t.Fatalf("no-length prefix ErrUnexpectedEOF = %s, want upstream-read-failed", result.Outcome)
	}
	result = copyStreamBody(&bytes.Buffer{}, streamCopyRequest{
		Ctx:         context.Background(),
		Body:        strings.NewReader(""),
		Prefix:      []byte("ab"),
		PrefixErr:   io.ErrUnexpectedEOF,
		ExpectedLen: 10,
	})
	if result.Outcome != streamCopyOutcomeLengthTruncated {
		t.Fatalf("trusted-length prefix ErrUnexpectedEOF = %s, want length-truncated", result.Outcome)
	}
}

// TestStreamIdleConfigParseAndRender drives the minimal config surface: the new
// timeouts.streamIdle key is parsed, saved back and defaults to 0 (disabled).
func TestStreamIdleConfigParseAndRender(t *testing.T) {
	cfg, err := parseConfigYAML("server:\n  port: 8096\n  id: srv\nadmin:\n  username: admin\n  password: secret\ntimeouts:\n  api: 30000\n  streamIdle: 250\n")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if cfg.Timeouts.StreamIdle != 250 {
		t.Fatalf("streamIdle = %d, want 250", cfg.Timeouts.StreamIdle)
	}
	rendered := renderConfigYAML(cfg)
	if !strings.Contains(rendered, "  streamIdle: 250\n") {
		t.Fatalf("rendered config is missing the streamIdle value:\n%s", rendered)
	}
	roundTrip, err := parseConfigYAML(rendered)
	if err != nil || roundTrip.Timeouts.StreamIdle != 250 {
		t.Fatalf("streamIdle did not round-trip: value=%d err=%v", roundTrip.Timeouts.StreamIdle, err)
	}
	cfg, err = parseConfigYAML("server:\n  port: 8096\n  id: srv\nadmin:\n  username: admin\n  password: secret\ntimeouts:\n  api: 30000\n")
	if err != nil || cfg.Timeouts.StreamIdle != 0 {
		t.Fatalf("default streamIdle = %d (err=%v), want 0/disabled", cfg.Timeouts.StreamIdle, err)
	}
}

// TestStreamIdleFirstReadTimeoutAnswers504 covers the uncommitted first read: a
// stalled upstream body before the status line is an explicit 504, the upstream
// fetch is aborted and the response/log carry no URL or credential.
func TestStreamIdleFirstReadTimeoutAnswers504(t *testing.T) {
	const upstreamToken = "eio-stream-idle-upstream-token"
	started := make(chan struct{}, 1)
	aborted := make(chan struct{}, 1)
	upstream := testStreamIdleUpstream(t, upstreamToken, "", started, aborted)
	withTempAppConfig(t, streamIdleUpstreamConfig(upstream.URL, 40), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("idle-item", app.Upstream.Clients()[0].ID)
		startedAt := time.Now()
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Videos/"+virtualItem+"/stream.mp4?api_key="+token, nil, "")
		if rr.Code != http.StatusGatewayTimeout {
			t.Fatalf("first-read timeout status = %d, want 504; body=%s", rr.Code, rr.Body.String())
		}
		if elapsed := time.Since(startedAt); elapsed > 3*time.Second {
			t.Fatalf("first-read timeout took %v, want the configured idle bound", elapsed)
		}
		if location := rr.Header().Get("Location"); location != "" {
			t.Fatalf("a Location leaked to the client: %q", location)
		}
		if lines := findLogContaining(app, "exit=stream-first-read"); len(lines) == 0 {
			t.Fatal("the uncommitted first-read timeout was not recorded")
		}
		if lines := findLogContaining(app, "outcome=upstream-idle-timeout"); len(lines) == 0 {
			t.Fatal("the idle timeout classification was not recorded")
		}
		assertNoSensitiveLeak(t, rr, app, upstreamToken)
		select {
		case <-aborted:
		case <-time.After(2 * time.Second):
			t.Fatal("the upstream fetch was not aborted after the first-read timeout")
		}
	})
}

// TestStreamIdleAfterCommitTerminatesBody covers the committed case: the first
// bytes are proved and the status is written, then a stalled read is terminated
// and classified without fabricating a status change or leaking the URL.
func TestStreamIdleAfterCommitTerminatesBody(t *testing.T) {
	const upstreamToken = "eio-stream-idle-committed-token"
	const firstChunk = "first-media-chunk"
	upstream := testStreamIdleUpstream(t, upstreamToken, firstChunk, nil, nil)
	withTempAppConfig(t, streamIdleUpstreamConfig(upstream.URL, 100), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("idle-committed-item", app.Upstream.Clients()[0].ID)
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Videos/"+virtualItem+"/stream.mp4?api_key="+token, nil, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("committed stream status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Body.String(); got != firstChunk {
			t.Fatalf("committed body = %q, want the bytes before the stalled read %q", got, firstChunk)
		}
		if lines := findLogContaining(app, "exit=stream"); len(lines) == 0 {
			t.Fatal("the committed media copy was not accounted")
		}
		if lines := findLogContaining(app, "outcome=upstream-idle-timeout"); len(lines) == 0 {
			t.Fatal("the stalled committed copy was not classified as an idle timeout")
		}
		assertNoSensitiveLeak(t, rr, app, upstreamToken)
	})
}

// TestStreamIdleClientCancelAbortsUpstream pins the parent-cancel wiring: the
// inbound request context aborts the upstream media fetch through the cancelable
// child context even with the read idle disabled.
func TestStreamIdleClientCancelAbortsUpstream(t *testing.T) {
	const upstreamToken = "eio-stream-cancel-upstream-token"
	started := make(chan struct{}, 1)
	aborted := make(chan struct{}, 1)
	upstream := testStreamIdleUpstream(t, upstreamToken, "", started, aborted)
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("cancel-item", app.Upstream.Clients()[0].ID)
		req := httptest.NewRequest(http.MethodGet,
			"/Videos/"+virtualItem+"/stream.mp4?api_key="+token, nil)
		ctx, cancel := context.WithCancel(req.Context())
		req = req.WithContext(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			handler.ServeHTTP(httptest.NewRecorder(), req)
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("the upstream media request was never started")
		}
		cancel()
		select {
		case <-aborted:
		case <-time.After(3 * time.Second):
			t.Fatal("canceling the client request did not abort the upstream media fetch")
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("the stream handler did not return after the client canceled")
		}
	})
}
