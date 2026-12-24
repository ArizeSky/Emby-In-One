package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestFetchResourceFollowingRedirects(t *testing.T) {
	t.Run("follows 302 and preserves Range", func(t *testing.T) {
		const rangeValue = "bytes=10-14"
		const responseBody = "range"
		const contentRange = "bytes 10-14/100"
		var targetRequests atomic.Int32

		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetRequests.Add(1)
			if got := r.Header.Get("Range"); got != rangeValue {
				t.Errorf("target Range = %q, want %q", got, rangeValue)
			}
			w.Header().Set("Content-Range", contentRange)
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, responseBody)
		}))
		defer target.Close()

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Range"); got != rangeValue {
				t.Errorf("initial Range = %q, want %q", got, rangeValue)
			}
			w.Header().Set("Location", target.URL+"/media")
			w.WriteHeader(http.StatusFound)
		}))
		defer upstream.Close()

		app, client := newStreamRedirectTestApp(upstream.URL, true)
		defer client.transport.(*http.Transport).CloseIdleConnections()
		request := httptest.NewRequest(http.MethodGet, "http://proxy.test/resource", nil)
		request.Header.Set("Range", rangeValue)

		response, err := app.fetchResourceFollowingRedirects(request, client, upstream.URL+"/media")
		if err != nil {
			t.Fatalf("fetchResourceFollowingRedirects() error = %v", err)
		}
		defer response.Body.Close()

		if response.StatusCode != http.StatusPartialContent {
			t.Errorf("status = %d, want %d", response.StatusCode, http.StatusPartialContent)
		}
		if got := response.Header.Get("Content-Range"); got != contentRange {
			t.Errorf("Content-Range = %q, want %q", got, contentRange)
		}
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}
		if got := string(body); got != responseBody {
			t.Errorf("body = %q, want %q", got, responseBody)
		}
		if got := targetRequests.Load(); got != 1 {
			t.Errorf("target request count = %d, want 1", got)
		}
	})

	t.Run("does not follow 302 when disabled", func(t *testing.T) {
		var targetRequests atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetRequests.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer target.Close()

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", target.URL+"/media")
			w.WriteHeader(http.StatusFound)
		}))
		defer upstream.Close()

		app, client := newStreamRedirectTestApp(upstream.URL, false)
		defer client.transport.(*http.Transport).CloseIdleConnections()
		request := httptest.NewRequest(http.MethodGet, "http://proxy.test/resource", nil)

		response, err := app.fetchResourceFollowingRedirects(request, client, upstream.URL+"/media")
		if err != nil {
			t.Fatalf("fetchResourceFollowingRedirects() error = %v", err)
		}
		defer response.Body.Close()

		if response.StatusCode != http.StatusFound {
			t.Errorf("status = %d, want original %d", response.StatusCode, http.StatusFound)
		}
		if got, want := response.Header.Get("Location"), target.URL+"/media"; got != want {
			t.Errorf("Location = %q, want %q", got, want)
		}
		if got := targetRequests.Load(); got != 0 {
			t.Errorf("target request count = %d, want 0", got)
		}
	})
}

func TestDisabledRedirectFollowingKeepsHTTPResponseAndDoesNotFailOver(t *testing.T) {
	var secondaryRequests atomic.Int32
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondaryRequests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer secondary.Close()

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", secondary.URL+"/media")
		w.WriteHeader(http.StatusFound)
	}))
	defer primary.Close()

	transport := &http.Transport{Proxy: nil}
	client := &UpstreamClient{
		BaseURL:        primary.URL,
		StreamBaseURLs: []string{primary.URL, secondary.URL},
		Config:         UpstreamConfig{URL: primary.URL, FollowRedirects: false},
		httpClient:     &http.Client{},
		transport:      transport,
	}
	defer transport.CloseIdleConnections()

	response, err := client.doRequestForMode(context.Background(), nil, http.MethodGet, "/media", nil, nil, http.Header{"User-Agent": {"redirect-test"}}, true, authModeNormal)
	if response != nil {
		response.Body.Close()
		t.Fatal("doRequestForMode() returned a response while redirect following is disabled")
	}
	if !errors.Is(err, errUpstreamRedirectNotFollowed) {
		t.Fatalf("doRequestForMode() error = %v, want errUpstreamRedirectNotFollowed", err)
	}
	if got := secondaryRequests.Load(); got != 0 {
		t.Errorf("secondary base requests = %d, want 0", got)
	}
	client.mu.RLock()
	_, markedFailed := client.streamFailures[primary.URL]
	client.mu.RUnlock()
	if markedFailed {
		t.Error("primary base was marked failed after returning an HTTP redirect")
	}
}

func TestStreamProbeTreatsDisabledRedirectAsAlive(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/other")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	client := &UpstreamClient{Config: UpstreamConfig{FollowRedirects: false}}
	probeClient := &http.Client{CheckRedirect: client.redirectPolicyFor(false, authModeNormal)}
	if !probeOneStreamBase(context.Background(), probeClient, server.URL+streamLivenessProbePath, nil) {
		t.Fatal("probeOneStreamBase() = false for an HTTP 302 response")
	}
}

func newStreamRedirectTestApp(baseURL string, followRedirects bool) (*App, *UpstreamClient) {
	transport := &http.Transport{Proxy: nil}
	client := &UpstreamClient{
		BaseURL:   baseURL,
		Config:    UpstreamConfig{URL: baseURL, FollowRedirects: followRedirects},
		transport: transport,
	}
	return &App{}, client
}
