package backend

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// All hosts are synthetic. net/http still processes the actual redirect chain.
type lineTestTransport func(*http.Request) (*http.Response, error)

func (f lineTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newLineTestClient(follow bool, transport lineTestTransport) *UpstreamClient {
	c := newUpstreamClient(Config{}, UpstreamConfig{
		URL: "http://api.test", FollowRedirects: follow,
		StreamingURLs: []string{"http://primary.test", "http://backup.test"},
		SpoofClient:   "custom", CustomUserAgent: "ProbeTest/1.0",
	}, 0, nil)
	c.transport = transport
	return c
}

func lineTestResponse(r *http.Request, status int, location string) *http.Response {
	h := make(http.Header)
	if location != "" {
		h.Set("Location", location)
	}
	return &http.Response{Request: r, StatusCode: status, Header: h, Body: http.NoBody}
}

func TestStreamProbeMeasuresOnlyConfiguredLine(t *testing.T) {
	for _, location := range []string{"http://target.test/file", "/invalid%zz"} {
		t.Run(location, func(t *testing.T) {
			var hosts []string
			c := newLineTestClient(true, func(r *http.Request) (*http.Response, error) {
				hosts = append(hosts, r.URL.Host)
				switch r.URL.Host {
				case "primary.test":
					return lineTestResponse(r, http.StatusFound, location), nil
				case "backup.test":
					return lineTestResponse(r, http.StatusForbidden, ""), nil
				}
				return nil, errors.New("target unavailable")
			})
			c.probeStreamBases(context.Background(), nil)
			if !slices.Equal(hosts, []string{"primary.test", "backup.test"}) {
				t.Errorf("probe hosts = %v", hosts)
			}
			if !slices.Equal(c.streamBaseCandidates(), c.StreamBaseURLs) {
				t.Error("a responding line was marked dead")
			}
		})
	}
}

func TestStreamRedirectFailureKeepsRespondingBase(t *testing.T) {
	targetErr := errors.New("target unavailable")
	for _, tt := range []struct {
		name, location string
		follow         bool
		wantErr        error
	}{
		{"disabled", "/other", false, errUpstreamRedirectNotFollowed},
		{"target failed", "http://target.test/file", true, targetErr},
		{"invalid location", "/invalid%zz", true, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newLineTestClient(tt.follow, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Host {
				case "primary.test":
					return lineTestResponse(r, http.StatusFound, tt.location), nil
				case "target.test":
					return nil, targetErr
				default:
					t.Error("attempted backup after a response")
					return lineTestResponse(r, http.StatusOK, ""), nil
				}
			})
			// With every line cooling down, the next request tries them in order.
			// A response must clear the primary's previous failure mark.
			for _, base := range c.StreamBaseURLs {
				c.markStreamBaseFailed(base)
			}
			resp, err := c.Stream(context.Background(), nil, nil, "/Videos/item/stream", nil)
			if resp != nil {
				resp.Body.Close()
				t.Error("unexpected response")
			}
			if err == nil || tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("stream error = %v", err)
			}
			if got := c.streamBaseCandidates(); !slices.Equal(got, c.StreamBaseURLs[:1]) {
				t.Errorf("live lines = %v, want primary only", got)
			}
		})
	}
}

func TestDisabledRedirectOmitsLocationFromErrorAndLog(t *testing.T) {
	for _, stream := range []bool{false, true} {
		c := newLineTestClient(false, func(r *http.Request) (*http.Response, error) {
			return lineTestResponse(r, http.StatusFound, "/next?sig=synthetic-marker"), nil
		})
		c.logger = &Logger{consoleLevel: 100, fileLevel: 100, maxBuffer: 20}
		_, err := c.doRequest(context.Background(), nil, http.MethodGet, "/Items", nil, nil, http.Header{}, stream)
		if !errors.Is(err, errUpstreamRedirectNotFollowed) {
			t.Fatalf("unexpected redirect error (stream=%v)", stream)
		}
		if strings.Contains(err.Error(), "/next") {
			t.Errorf("error contains Location (stream=%v)", stream)
		}
		for _, entry := range c.logger.Entries(20) {
			if strings.Contains(entry.Message, "/next") {
				t.Errorf("diagnostic contains Location (stream=%v)", stream)
			}
		}
	}
}

func TestStreamProbeCancellationIsNotLineFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newLineTestClient(true, func(r *http.Request) (*http.Response, error) {
		cancel()
		return nil, r.Context().Err()
	})
	c.probeStreamBases(ctx, nil)
	if !slices.Equal(c.streamBaseCandidates(), c.StreamBaseURLs) {
		t.Fatal("stopping the probe marked a line dead")
	}
}

func TestStreamFirstHopTimeoutUsesBackupOnlyForLiveCaller(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		var hosts []string
		c := newLineTestClient(true, func(r *http.Request) (*http.Response, error) {
			hosts = append(hosts, r.URL.Host)
			if r.URL.Host == "primary.test" {
				if canceled {
					cancel()
					return nil, r.Context().Err()
				}
				return nil, context.DeadlineExceeded
			}
			return lineTestResponse(r, http.StatusPartialContent, ""), nil
		})
		resp, err := c.Stream(ctx, nil, nil, "/Videos/item/stream", nil)
		cancel()
		if resp != nil {
			resp.Body.Close()
		}
		if canceled {
			if !errors.Is(err, context.Canceled) || len(hosts) != 1 || len(c.streamBaseCandidates()) != 2 {
				t.Errorf("caller cancellation affected liveness or retried: hosts=%v err=%v", hosts, err)
			}
		} else if err != nil || resp == nil || resp.StatusCode != http.StatusPartialContent || !slices.Equal(hosts, []string{"primary.test", "backup.test"}) || !slices.Equal(c.streamBaseCandidates(), c.StreamBaseURLs[1:]) {
			t.Errorf("no backup after transport timeout: hosts=%v err=%v", hosts, err)
		}
	}
}

func TestInvalidProxyTransportFailsClosed(t *testing.T) {
	cfg := Config{Proxies: []ProxyConfig{{ID: "proxy", URL: "invalid://proxy.test"}}}
	client := newUpstreamClient(cfg, UpstreamConfig{URL: "http://api.test", ProxyID: "proxy"}, 0, nil)
	if _, ok := client.transport.(blockedProxyTransport); !ok {
		t.Fatalf("client transport = %T, want blockedProxyTransport", client.transport)
	}
}
