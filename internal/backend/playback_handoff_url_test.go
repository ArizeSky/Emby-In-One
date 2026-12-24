package backend

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const playbackHandoffTestToken = "handoff-upstream-token-test-only"

type playbackHandoffRoundTripFunc func(*http.Request) (*http.Response, error)

func (f playbackHandoffRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type playbackHandoffTrackingBody struct {
	reads  atomic.Int32
	closed atomic.Bool
}

func (b *playbackHandoffTrackingBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return copy(p, "media bytes must stay unread"), io.EOF
}

func (b *playbackHandoffTrackingBody) Close() error {
	b.closed.Store(true)
	return nil
}

func newPlaybackHandoffTestClient(baseURL string, transport http.RoundTripper) *UpstreamClient {
	return &UpstreamClient{
		ID:            "handoff-test",
		BaseURL:       baseURL,
		StreamBaseURL: baseURL,
		AccessToken:   playbackHandoffTestToken,
		UserID:        "handoff-user",
		transport:     transport,
		timeouts:      TimeoutsConfig{API: 2000},
	}
}

func newPlaybackHandoffTestRequest(proxyHost string) *http.Request {
	return httptest.NewRequest(http.MethodGet, "http://"+proxyHost+"/Videos/item/stream", nil)
}

func playbackHandoffTestResponse(r *http.Request, status int, location string, body io.ReadCloser) *http.Response {
	header := make(http.Header)
	if location != "" {
		header.Set("Location", location)
	}
	contentLength := int64(-1)
	if body == nil {
		body = http.NoBody
	}
	if body == http.NoBody {
		contentLength = 0
	}
	return &http.Response{StatusCode: status, Header: header, Body: body, ContentLength: contentLength, Request: r}
}

func newPlaybackHandoffTestLogger() *Logger {
	return &Logger{consoleLevel: 100, fileLevel: 100, maxBuffer: 100}
}

func playbackHandoffTestLogText(t *testing.T, logger *Logger) string {
	t.Helper()
	entries := logger.Entries(100)
	var messages strings.Builder
	for _, entry := range entries {
		if entry.Level != "info" {
			t.Errorf("handoff log level = %q, want info", entry.Level)
		}
		messages.WriteString(entry.Message)
		messages.WriteByte('\n')
	}
	return messages.String()
}

func TestResolveUpstreamHandoffURLLogsCredentialSafeDiagnostics(t *testing.T) {
	const initialURL = "https://upstream.example/emby/Videos/item/stream.mkv?initial_secret=initial-query-secret"
	type scenario struct {
		name      string
		initial   string
		transport func() http.RoundTripper
		configure func(*UpstreamClient)
		wantError bool
		wantLog   []string
		secrets   []string
	}
	cases := []scenario{
		{
			name:    "same-upstream then external success",
			initial: initialURL,
			transport: func() http.RoundTripper {
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/stream.mkv") {
						return playbackHandoffTestResponse(r, http.StatusFound, "/emby/Videos/item/step.mkv?step_secret=step-query-secret", http.NoBody), nil
					}
					return playbackHandoffTestResponse(r, http.StatusFound, "https://cdn.example/media.mkv?sig=cdn-query-secret", http.NoBody), nil
				})
			},
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=1 method=GET range=bytes=0-0 status=302 location=same-upstream outcome=follow reason=same-upstream-redirect",
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=2 method=GET range=bytes=0-0 status=302 location=external outcome=success reason=external-location",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=success reason=external-location hops=2 status=302",
			},
			secrets: []string{"initial-query-secret", "step-query-secret", "cdn-query-secret"},
		},
		{
			name:    "no redirect 2xx",
			initial: initialURL,
			transport: func() http.RoundTripper {
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return playbackHandoffTestResponse(r, http.StatusPartialContent, "", http.NoBody), nil
				})
			},
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=1 method=GET range=bytes=0-0 status=206 location=none outcome=success reason=direct-response",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=success reason=direct-response hops=1 status=206",
			},
			secrets: []string{"initial-query-secret"},
		},
		{
			name:    "4xx response",
			initial: initialURL,
			transport: func() http.RoundTripper {
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return playbackHandoffTestResponse(r, http.StatusForbidden, "", http.NoBody), nil
				})
			},
			wantError: true,
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=1 method=GET range=bytes=0-0 status=403 location=none outcome=failure reason=upstream-status",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=failure reason=upstream-status hops=1 status=403",
			},
			secrets: []string{"initial-query-secret"},
		},
		{
			name:    "invalid Location",
			initial: initialURL,
			transport: func() http.RoundTripper {
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return playbackHandoffTestResponse(r, http.StatusFound, "ftp://cdn.example/media.mkv?bad_location_secret=invalid-query-secret", http.NoBody), nil
				})
			},
			wantError: true,
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=1 method=GET range=bytes=0-0 status=302 location=invalid outcome=failure reason=invalid-location",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=failure reason=invalid-location hops=1 status=302",
			},
			secrets: []string{"initial-query-secret", "invalid-query-secret"},
		},
		{
			name:    "malformed Location query",
			initial: initialURL,
			transport: func() http.RoundTripper {
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return playbackHandoffTestResponse(r, http.StatusFound, "https://cdn.example/media.mkv?sig=valid;malformed_query_secret=malformed-query-secret", http.NoBody), nil
				})
			},
			wantError: true,
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=1 method=GET range=bytes=0-0 status=302 location=external outcome=failure reason=malformed-query",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=failure reason=malformed-query hops=1 status=302",
			},
			secrets: []string{"initial-query-secret", "malformed-query-secret"},
		},
		{
			name:    "token-blocked Location",
			initial: initialURL,
			transport: func() http.RoundTripper {
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					location := "https://cdn.example/media.mkv?api_key=" + playbackHandoffTestToken + "&sig=blocked-query-secret"
					return playbackHandoffTestResponse(r, http.StatusFound, location, http.NoBody), nil
				})
			},
			wantError: true,
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=1 method=GET range=bytes=0-0 status=302 location=external outcome=failure reason=private-token-location",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=failure reason=private-token-location hops=1 status=302",
			},
			secrets: []string{"initial-query-secret", playbackHandoffTestToken, "blocked-query-secret"},
		},
		{
			name:    "empty client-facing URL after 2xx",
			initial: initialURL,
			transport: func() http.RoundTripper {
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return playbackHandoffTestResponse(r, http.StatusPartialContent, "", http.NoBody), nil
				})
			},
			configure: func(client *UpstreamClient) { client.AccessToken = "" },
			wantError: true,
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=1 method=GET range=bytes=0-0 status=206 location=none outcome=failure reason=client-facing-url-empty",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=failure reason=client-facing-url-empty hops=1 status=206",
			},
			secrets: []string{"initial-query-secret"},
		},
		{
			name:    "redirect loop",
			initial: "https://upstream.example/emby/Videos/item/stream.mkv?loop_secret=initial-loop-query-secret",
			transport: func() http.RoundTripper {
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/stream.mkv") {
						return playbackHandoffTestResponse(r, http.StatusFound, "https://upstream.example/emby/Videos/item/other.mkv?loop_secret=next-loop-query-secret", http.NoBody), nil
					}
					return playbackHandoffTestResponse(r, http.StatusFound, "https://upstream.example/emby/Videos/item/stream.mkv?loop_secret=initial-loop-query-secret", http.NoBody), nil
				})
			},
			wantError: true,
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=3 method=none range=none status=none location=same-upstream outcome=failure reason=redirect-loop",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=failure reason=redirect-loop hops=2 status=302",
			},
			secrets: []string{"initial-loop-query-secret", "next-loop-query-secret"},
		},
		{
			name:    "timeout",
			initial: initialURL,
			transport: func() http.RoundTripper {
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return nil, fmt.Errorf("request %s?timeout_secret=timeout-query-secret: %w", r.URL.String(), context.DeadlineExceeded)
				})
			},
			configure: func(client *UpstreamClient) { client.timeouts.API = 15 },
			wantError: true,
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=1 method=GET range=bytes=0-0 status=none location=none outcome=failure reason=timeout",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=failure reason=timeout hops=1 status=none",
			},
			secrets: []string{"initial-query-secret", "timeout-query-secret"},
		},
		{
			name:    "hop limit",
			initial: initialURL,
			transport: func() http.RoundTripper {
				var calls int
				return playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					location := fmt.Sprintf("https://upstream.example/emby/Videos/item/redirect-%d.mkv?hop_secret=hop-query-secret-%d", calls, calls)
					return playbackHandoffTestResponse(r, http.StatusFound, location, http.NoBody), nil
				})
			},
			wantError: true,
			wantLog: []string{
				"playback_handoff_hop trace=handoff-trace-test server=handoff-test hop=5 method=GET range=bytes=0-0 status=302 location=same-upstream outcome=follow reason=same-upstream-redirect",
				"playback_handoff trace=handoff-trace-test server=handoff-test outcome=failure reason=hop-limit hops=5 status=302",
			},
			secrets: []string{
				"initial-query-secret", "hop-query-secret-1", "hop-query-secret-2",
				"hop-query-secret-3", "hop-query-secret-4", "hop-query-secret-5",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := newPlaybackHandoffTestLogger()
			client := newPlaybackHandoffTestClient("https://upstream.example/emby", tc.transport())
			if tc.configure != nil {
				tc.configure(client)
			}
			app := &App{Logger: logger}
			request := newPlaybackHandoffTestRequest("proxy.example")
			ctx := context.WithValue(request.Context(), outboundTraceKey{}, &outboundTrace{id: "handoff-trace-test"})
			request = request.WithContext(ctx)
			_, err := app.resolveUpstreamHandoffURL(ctx, request, client, tc.initial)
			if (err != nil) != tc.wantError {
				t.Fatalf("resolve error = %v, wantError=%t", err, tc.wantError)
			}
			logText := playbackHandoffTestLogText(t, logger)
			for _, field := range tc.wantLog {
				if !strings.Contains(logText, field) {
					t.Errorf("handoff log missing %q\nlogs:\n%s", field, logText)
				}
			}
			for _, secret := range tc.secrets {
				if strings.Contains(logText, secret) {
					t.Errorf("handoff log contains query value %q\nlogs:\n%s", secret, logText)
				}
			}
		})
	}
}

func TestResolveUpstreamHandoffURLCreatesAndPropagatesOutboundTrace(t *testing.T) {
	logger := newPlaybackHandoffTestLogger()
	var client *UpstreamClient
	client = newPlaybackHandoffTestClient("https://upstream.example/emby", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return playbackHandoffTestResponse(r, http.StatusNoContent, "", http.NoBody), nil
	}))
	client.logger = logger
	app := &App{Logger: logger}
	request := newPlaybackHandoffTestRequest("proxy.example")
	_, err := app.resolveUpstreamHandoffURL(request.Context(), request, client, "https://upstream.example/emby/Videos/item/stream.mkv?api_key=stale-trace-query-value")
	if err != nil {
		t.Fatalf("resolve handoff failed: %v", err)
	}
	traceField := func(message string) string {
		for _, field := range strings.Fields(message) {
			if strings.HasPrefix(field, "trace=") {
				return strings.TrimPrefix(field, "trace=")
			}
		}
		return ""
	}
	var summaryTrace, queryPolicyTrace string
	for _, entry := range logger.Entries(100) {
		if strings.HasPrefix(entry.Message, "playback_handoff trace=") {
			summaryTrace = traceField(entry.Message)
		}
		if strings.HasPrefix(entry.Message, "outbound_policy trace=") {
			queryPolicyTrace = traceField(entry.Message)
		}
	}
	if summaryTrace == "" || summaryTrace == "none" {
		t.Fatalf("handoff summary has no generated trace ID")
	}
	if queryPolicyTrace != summaryTrace {
		t.Fatalf("query-policy trace = %q, summary trace = %q", queryPolicyTrace, summaryTrace)
	}
	var logText strings.Builder
	for _, entry := range logger.Entries(100) {
		logText.WriteString(entry.Message)
		logText.WriteByte('\n')
	}
	if strings.Contains(logText.String(), "stale-trace-query-value") {
		t.Fatal("handoff/query-policy log contains a raw query value")
	}
}

func TestResolveUpstreamHandoffURLUsesGETRangeForRedirectOnlyStreams(t *testing.T) {
	const upstreamURL = "https://upstream.example/emby/Videos/item/stream.mkv"
	const cdnLocation = "https://cdn.example/media.mkv?X-Amz-Signature=a%2fb&part=one%2ftwo"
	body := &playbackHandoffTrackingBody{}
	var calls atomic.Int32
	client := newPlaybackHandoffTestClient("https://upstream.example/emby", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.Method == http.MethodHead {
			// This server would accept HEAD, but only GET creates the CDN handoff.
			return playbackHandoffTestResponse(r, http.StatusNoContent, "", http.NoBody), nil
		}
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("probe method/range = %s/%q, want GET/bytes=0-0", r.Method, r.Header.Get("Range"))
		}
		return playbackHandoffTestResponse(r, http.StatusFound, cdnLocation, body), nil
	}))
	app := &App{}
	got, err := app.resolveUpstreamHandoffURL(context.Background(), newPlaybackHandoffTestRequest("proxy.example"), client, upstreamURL)
	if err != nil {
		t.Fatalf("resolve handoff failed: %v", err)
	}
	if got != cdnLocation {
		t.Fatal("handoff did not preserve the exact signed CDN Location")
	}
	if gotCalls := calls.Load(); gotCalls != 1 {
		t.Fatalf("upstream probe count = %d, want one GET range probe", gotCalls)
	}
	if gotReads := body.reads.Load(); gotReads != 0 {
		t.Fatalf("handoff probe read %d media-body chunks", gotReads)
	}
	if !body.closed.Load() {
		t.Fatal("handoff probe response body was not closed")
	}
}

func TestResolveUpstreamHandoffURLFollowsSameOriginThenReturnsSignedCDNLocation(t *testing.T) {
	const initialURL = "https://upstream.example/emby/Videos/item/stream.mkv"
	const intermediateURL = "https://upstream.example/emby/redirected/item.mkv?step=two"
	const cdnLocation = "https://cdn.example/media.mkv?X-Amz-Signature=example-signature&part=one%2ftwo"
	var methods []string
	var ranges []string
	var externalRequests atomic.Int32
	client := newPlaybackHandoffTestClient("https://upstream.example/emby", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "cdn.example" {
			externalRequests.Add(1)
			return nil, io.EOF
		}
		methods = append(methods, r.Method)
		ranges = append(ranges, r.Header.Get("Range"))
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("same-origin probe method/range = %s/%q, want GET/bytes=0-0", r.Method, r.Header.Get("Range"))
		}
		if r.URL.Path == "/emby/Videos/item/stream.mkv" {
			return playbackHandoffTestResponse(r, http.StatusFound, "/emby/redirected/item.mkv?step=two", http.NoBody), nil
		}
		if r.URL.Path == "/emby/redirected/item.mkv" {
			return playbackHandoffTestResponse(r, http.StatusFound, cdnLocation, http.NoBody), nil
		}
		t.Errorf("unexpected same-origin handoff path %q", r.URL.Path)
		return playbackHandoffTestResponse(r, http.StatusNotFound, "", http.NoBody), nil
	}))

	got, err := (&App{}).resolveUpstreamHandoffURL(context.Background(), newPlaybackHandoffTestRequest("proxy.example"), client, initialURL)
	if err != nil {
		t.Fatalf("resolve handoff failed: %v", err)
	}
	if got != cdnLocation {
		t.Fatal("handoff did not preserve the exact signed CDN Location")
	}
	if len(methods) != 2 || methods[0] != http.MethodGet || methods[1] != http.MethodGet {
		t.Fatalf("same-origin hop methods = %v, want two GET probes", methods)
	}
	if len(ranges) != 2 || ranges[0] != "bytes=0-0" || ranges[1] != "bytes=0-0" {
		t.Fatalf("same-origin hop Range values = %v, want bytes=0-0 on each hop", ranges)
	}
	if gotExternal := externalRequests.Load(); gotExternal != 0 {
		t.Fatalf("EIO contacted the external CDN %d times", gotExternal)
	}
}

func TestResolveUpstreamHandoffURLRejectsRotatedTokenAfterMultiHopRedirects(t *testing.T) {
	const (
		initialURL = "https://upstream.example/emby/Videos/item/stream.mkv"
		stepOneURL = "https://upstream.example/emby/redirected/step-one.mkv"
		stepTwoURL = "https://upstream.example/emby/redirected/step-two.mkv"
		tokenOne   = "handoff-rotated-token-one"
		tokenTwo   = "handoff-rotated-token-two"
	)
	cdnLocation := "https://cdn.example/media.mkv?api_key=" + playbackHandoffTestToken + "&sig=issued-signature"
	var sentTokens []string
	var client *UpstreamClient
	client = newPlaybackHandoffTestClient("https://upstream.example/emby", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		sentTokens = append(sentTokens, r.Header.Get("X-Emby-Token"))
		switch r.URL.String() {
		case initialURL:
			client.setOnline(tokenOne, "handoff-user")
			return playbackHandoffTestResponse(r, http.StatusFound, stepOneURL, http.NoBody), nil
		case stepOneURL:
			client.setOnline(tokenTwo, "handoff-user")
			return playbackHandoffTestResponse(r, http.StatusFound, stepTwoURL, http.NoBody), nil
		case stepTwoURL:
			return playbackHandoffTestResponse(r, http.StatusFound, cdnLocation, http.NoBody), nil
		default:
			t.Fatalf("unexpected handoff URL %q", r.URL.String())
			return nil, io.EOF
		}
	}))

	got, err := (&App{}).resolveUpstreamHandoffURL(context.Background(), newPlaybackHandoffTestRequest("proxy.example"), client, initialURL)
	if err == nil {
		t.Fatalf("accepted external CDN Location containing the old token: %q", got)
	}
	if got != "" || strings.Contains(got, playbackHandoffTestToken) {
		t.Fatalf("returned external CDN URL = %q, want no URL containing the old token", got)
	}
	if len(sentTokens) != 3 || sentTokens[0] != playbackHandoffTestToken || sentTokens[1] != tokenOne || sentTokens[2] != tokenTwo {
		t.Fatalf("tokens sent across handoff chain = %v, want old, token-one, token-two", sentTokens)
	}
}

func TestClientFacingPlaybackURLPreservesExternalSignedURLWithoutAddingUpstreamAuth(t *testing.T) {
	const externalURL = "https://cdn.example/video.mkv?sig=a%2fb%3D&part=one%2ftwo"
	client := newPlaybackHandoffTestClient("https://upstream.example/emby", nil)
	got := clientFacingPlaybackURL(client, externalURL)
	if got != externalURL {
		t.Fatal("external signed playback URL was changed")
	}
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse client-facing URL: %v", err)
	}
	if parsed.Query().Has("api_key") || parsed.Query().Has("X-Emby-Token") {
		t.Fatal("client-facing external URL contains an injected upstream credential")
	}
}

func TestResolveUpstreamHandoffURLRejectsUpstreamTokenInSignedExternalLocation(t *testing.T) {
	const upstreamURL = "https://upstream.example/emby/Videos/item/stream.mkv"
	client := newPlaybackHandoffTestClient("https://upstream.example/emby", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		location := "https://cdn.example/media.mkv?api_key=" + playbackHandoffTestToken + "&sig=issued-signature"
		return playbackHandoffTestResponse(r, http.StatusFound, location, http.NoBody), nil
	}))
	got, err := (&App{}).resolveUpstreamHandoffURL(context.Background(), newPlaybackHandoffTestRequest("proxy.example"), client, upstreamURL)
	if err == nil {
		if strings.Contains(got, playbackHandoffTestToken) {
			t.Fatal("upstream token was exposed in the external CDN handoff URL")
		}
		t.Fatal("external signed Location carrying the upstream token was accepted")
	}
}

func TestResolveUpstreamHandoffURLRejectsTimeoutLoopAndProxyBounce(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		client := newPlaybackHandoffTestClient("https://upstream.example/emby", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}))
		client.timeouts.API = 15
		_, err := (&App{}).resolveUpstreamHandoffURL(context.Background(), newPlaybackHandoffTestRequest("proxy.example"), client, "https://upstream.example/emby/Videos/item/stream.mkv")
		if err == nil {
			t.Fatal("timed-out handoff probe was accepted")
		}
	})

	t.Run("redirect loop", func(t *testing.T) {
		var calls atomic.Int32
		client := newPlaybackHandoffTestClient("https://upstream.example/emby", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			location := "https://upstream.example/emby/Videos/item/other.mkv"
			if strings.HasSuffix(r.URL.Path, "/other.mkv") {
				location = "https://upstream.example/emby/Videos/item/stream.mkv"
			}
			return playbackHandoffTestResponse(r, http.StatusFound, location, http.NoBody), nil
		}))
		_, err := (&App{}).resolveUpstreamHandoffURL(context.Background(), newPlaybackHandoffTestRequest("proxy.example"), client, "https://upstream.example/emby/Videos/item/stream.mkv")
		if err == nil {
			t.Fatal("redirect cycle was accepted")
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("requests before cycle rejection = %d, want 2", got)
		}
	})

	t.Run("proxy bounce", func(t *testing.T) {
		var calls atomic.Int32
		client := newPlaybackHandoffTestClient("https://upstream.example/emby", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return playbackHandoffTestResponse(r, http.StatusFound, "http://proxy.example/Videos/item/stream.mkv", http.NoBody), nil
		}))
		_, err := (&App{}).resolveUpstreamHandoffURL(context.Background(), newPlaybackHandoffTestRequest("proxy.example"), client, "https://upstream.example/emby/Videos/item/stream.mkv")
		if err == nil {
			t.Fatal("redirect back to the proxy was accepted")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("requests before proxy-bounce rejection = %d, want 1", got)
		}
	})

	// Keep this package test's cancellation behavior deterministic on slow CI.
	time.Sleep(0)
}

func TestHandoffRetriesOnlyRejectedRange(t *testing.T) {
	var requests int
	client := newPlaybackHandoffTestClient("https://upstream.example", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if requests == 1 && r.Header.Get("Range") == "bytes=0-0" {
			return playbackHandoffTestResponse(r, 416, "", http.NoBody), nil
		}
		if r.Header.Get("Range") != "" || r.Method != "GET" {
			t.Fatal("invalid fallback request")
		}
		return playbackHandoffTestResponse(r, 302, "https://cdn.example/movie?sign=a%2Fb", http.NoBody), nil
	}))
	app := &App{Logger: newPlaybackHandoffTestLogger()}
	got, err := app.resolveUpstreamHandoffURL(context.Background(), newPlaybackHandoffTestRequest("proxy.example"), client, "https://upstream.example/Videos/item/stream.mkv")
	if err != nil || got != "https://cdn.example/movie?sign=a%2Fb" || requests != 2 {
		t.Fatal("416 fallback did not return the exact external URL")
	}
	if !strings.Contains(playbackHandoffTestLogText(t, app.Logger), "range=none status=302") {
		t.Fatal("missing no-range retry diagnostic")
	}
}

func TestHandoffRotatedCredentialAndSignature(t *testing.T) {
	const base = "https://upstream.example/Videos/item/stream.mkv"
	const raw = base + "?api_key=" + "old-fixture" + "&Tag=a%2Fb"
	client := newPlaybackHandoffTestClient("https://upstream.example", nil)
	ctx := &RequestContext{ResourceQueryProvenance: newResourceQueryProvenance(resourceQueryProvenancePlaybackInfo, raw, "old-fixture")}
	for _, tc := range []struct{ mode, method string }{{"direct", "GET"}, {"direct", "HEAD"}} {
		r := httptest.NewRequest(tc.method, "/Videos/item/stream", nil)
		r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, ctx))
		w := httptest.NewRecorder()
		if !(&App{}).writePlaybackHandoff(w, r, client, raw, tc.mode, upstreamHandoff) || w.Header().Get("Location") != base+"?api_key="+playbackHandoffTestToken+"&Tag=a%2Fb" {
			t.Fatal("did not refresh known rotated credential")
		}
	}
	const signed = base + "?sign=a%2fb&exp=10"
	if got := clientFacingPlaybackURL(client, signed); got != signed {
		t.Fatal("changed upstream signature")
	}
	if nativePlaybackRequestURL(streamResourceEntry{ResourceURL: signed}, url.Values{"StartTimeTicks": {"10"}}) != signed {
		t.Fatal("rewrote signed URL after seek")
	}
}

func TestHandoffHonorsBackoffAndRequestsRecovery(t *testing.T) {
	for _, status := range []int{401, 403, 429, 503} {
		client := newPlaybackHandoffTestClient("https://upstream.example", playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp := playbackHandoffTestResponse(r, status, "", http.NoBody)
			resp.Header.Set("Retry-After", "6")
			return resp, nil
		}))
		recovered := make(chan bool, 1)
		client.onAuthError = func(*UpstreamClient) { recovered <- true }
		w := httptest.NewRecorder()
		ok := (&App{}).writePlaybackHandoff(w, newPlaybackHandoffTestRequest("proxy.example"), client, "https://upstream.example/Videos/item/stream.mkv", "redirect", upstreamHandoff)
		if ok || w.Header().Get("Location") != "" {
			t.Fatal("redirect on upstream error")
		}
		if status == 429 || status == 503 {
			if status != w.Code || w.Header().Get("Retry-After") != "6" {
				t.Error("did not preserve upstream backoff")
			}
		} else {
			if w.Code != 502 || w.Header().Get("Retry-After") != "" {
				t.Error("wrong response on upstream denial")
			}
			select {
			case <-recovered:
			case <-time.After(time.Second):
				t.Fatal("no authentication recovery")
			}
		}
	}
}

func TestHandoffUsesConfiguredBackup(t *testing.T) {
	const primary = "http://primary.test/Videos/item/stream.mkv?Tag=one%2Ftwo"
	var calls int
	client := newLineTestClient(false, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host == "primary.test" {
			return nil, context.DeadlineExceeded
		}
		if r.URL.Host != "backup.test" || r.URL.RawQuery != "Tag=one%2Ftwo" {
			t.Fatal("wrong backup or query")
		}
		return lineTestResponse(r, 302, "https://cdn.example/video?sign=value"), nil
	})
	for i := 0; i < 2; i++ {
		got, err := (&App{}).resolveUpstreamHandoffURL(context.Background(), newPlaybackHandoffTestRequest("proxy.example"), client, primary)
		if err != nil || got != "https://cdn.example/video?sign=value" {
			t.Fatal("did not use live backup")
		}
	}
	if calls != 3 {
		t.Fatalf("calls=%d, wanted one primary and two backup requests", calls)
	}
	if _, lines := handoffStreamLines(client, primary+"&sign=a%2fb"); len(lines) != 0 {
		t.Fatal("signed line was eligible for rewriting")
	}
}

func TestRedirectSelfSourceFallsBackToProxy(t *testing.T) {
	const base = "https://upstream.example"
	for _, tc := range []struct {
		method           string
		follow, fallback bool
	}{
		{http.MethodGet, false, true},
		{http.MethodHead, true, true},
		{http.MethodHead, false, false}, // First HEAD already has the proxy response.
	} {
		body := &playbackHandoffTrackingBody{}
		calls := 0
		client := newPlaybackHandoffTestClient(base, playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != tc.method || r.Header.Get("X-Emby-Token") != playbackHandoffTestToken {
				t.Error("wrong upstream method or authentication")
			}
			if r.Method == http.MethodHead && r.Header.Get("Range") != "" {
				t.Error("unexpected synthetic Range for HEAD")
			}
			resp := playbackHandoffTestResponse(r, http.StatusPartialContent, r.URL.String(), body)
			resp.Header.Set("Content-Length", "4096")
			resp.Header.Set("Set-Cookie", "private=fixture")
			resp.Header.Set("Content-Disposition", "inline; filename="+playbackHandoffTestToken)
			return resp, nil
		}))
		client.Config.FollowRedirects = tc.follow
		r := httptest.NewRequest(tc.method, "/Videos/item/stream", nil)
		w := httptest.NewRecorder()
		raw := base + "/Videos/item/stream.mkv?api_key=" + playbackHandoffTestToken
		handled, fallback := (&App{}).writePlaybackHandoffOrProxy(w, r, client, raw, "redirect", upstreamHandoff)
		if fallback != tc.fallback || handled == fallback {
			t.Fatalf("%s follow=%v handled=%v fallback=%v", tc.method, tc.follow, handled, fallback)
		}
		if w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Content-Disposition") != "" || w.Body.Len() != 0 {
			t.Fatal("self-source handoff exposed private headers or a body")
		}
		if !tc.fallback && (calls != 1 || w.Code != http.StatusPartialContent ||
			w.Header().Get("Content-Length") != "4096" || body.reads.Load() != 0 || !body.closed.Load()) {
			t.Fatal("expected one HEAD to relay the upstream status and safe headers without reading media")
		}
	}
}

func TestRedirectHEADRejectsUnsafeLocation(t *testing.T) {
	const base = "https://upstream.example"
	for name, location := range map[string]string{
		"missing":        "",
		"loop":           "/Videos/item/stream",
		"proxy bounce":   "http://proxy.example/stream",
		"userinfo":       "https://user@cdn.example/file",
		"scheme":         "file:///media/movie",
		"malformed":      "https://cdn.example/file?sig=%zz",
		"upstream token": "https://cdn.example/file?other=" + playbackHandoffTestToken,
		"private path":   "https://cdn.example/files/" + playbackHandoffTestToken,
		"current token":  "https://cdn.example/file?other=fixture-rotated",
		"proxy token":    "https://cdn.example/file?sig=fixture-local",
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			client := newPlaybackHandoffTestClient(base, nil)
			client.transport = playbackHandoffRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				// Both the token sent and the one current on response are private.
				client.setOnline("fixture-rotated", "handoff-user")
				return playbackHandoffTestResponse(r, http.StatusTemporaryRedirect, location, http.NoBody), nil
			})
			r := httptest.NewRequest(http.MethodHead, "http://proxy.example/Videos/item/stream", nil)
			r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, &RequestContext{ProxyToken: "fixture-local"}))
			w := httptest.NewRecorder()
			handled, fallback := (&App{}).writePlaybackHandoffOrProxy(w, r, client, base+"/Videos/item/stream", "redirect", upstreamHandoff)
			if handled || fallback || calls != 1 || w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" || w.Body.Len() != 0 {
				t.Fatalf("expected rejection, got handled=%v fallback=%v requests=%d status=%d", handled, fallback, calls, w.Code)
			}
		})
	}
}

func TestRedirectProbeRejectionFallsBackToProxy(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusNotImplemented, http.StatusRequestEntityTooLarge} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "" {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()
		client := newPlaybackHandoffTestClient(upstream.URL, nil)
		client.Config = UpstreamConfig{PlaybackMode: "redirect", FollowRedirects: true}
		w := httptest.NewRecorder()
		r := newPlaybackHandoffTestRequest("proxy.example")
		handled, fallback := (&App{}).writePlaybackHandoffOrProxy(w, r, client, upstream.URL+"/Videos/item/stream.mkv", "redirect", upstreamHandoff)
		if handled || !fallback {
			t.Fatalf("status %d: handled=%v fallback=%v, want proxy fallback", status, handled, fallback)
		}
	}
}

// Provenance matching accepts canonicalized scheme case without altering delivered URL bytes.
func TestExternalHandoffMatchesUppercaseSchemeProvenance(t *testing.T) {
	raw := "HTTPS://cdn.example/video.mkv?sig=abc%2Fdef"
	prov := newResourceQueryProvenance(resourceQueryProvenancePlaybackInfo, raw, "secret-token")
	if prov == nil || !prov.matches(parseClientResourceTarget(raw)) {
		t.Fatal("provenance failed to match canonicalized URL")
	}
}

// Verify redirect probe 400/405 fallback goes through EIO relay (forwardStream).
func TestProxyStreamRedirectProbe400RelaysBytes(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-media"))
	}))
	defer origin.Close()

	store, err := NewIDStore(t.TempDir(), nil, "srv")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := store.GetOrCreateVirtualID("item1", "srv")
	cfg := UpstreamConfig{ID: "srv", PlaybackMode: "redirect", FollowRedirects: true}
	client := &UpstreamClient{
		ID: "srv", BaseURL: origin.URL, StreamBaseURL: origin.URL, Online: true,
		AccessToken: "up-token", UserID: "up-user", Config: cfg,
		transport: origin.Client().Transport, httpClient: origin.Client(),
	}
	app := &App{
		IDStore: store, ConfigStore: &ConfigStore{config: &Config{Playback: PlaybackConfig{Mode: "redirect"}, Upstream: []UpstreamConfig{cfg}}},
		Upstream: &UpstreamPool{clients: []*UpstreamClient{client}}, StreamResources: newStreamResourceStore(),
	}
	r := httptest.NewRequest("GET", "/Videos/"+id+"/stream.mkv", nil)
	r.SetPathValue("itemId", id)
	r.SetPathValue("rest", "stream.mkv")
	r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, &RequestContext{ProxyUser: &tokenInfo{UserID: "u1", Role: "admin"}}))
	w := httptest.NewRecorder()
	app.proxyStream(w, r, videoStreamRoute)
	if w.Code != http.StatusOK || w.Body.String() != "ok-media" {
		t.Fatalf("expected relayed media on probe 400, got status=%d body=%q location=%q", w.Code, w.Body.String(), w.Header().Get("Location"))
	}
}
