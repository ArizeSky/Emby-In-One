package backend

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func newImagePlaybackTestApp(t *testing.T, mode string, proxyImages bool, upstreamHandler http.Handler) (*App, string) {
	t.Helper()
	upstreamServer := httptest.NewServer(upstreamHandler)
	t.Cleanup(upstreamServer.Close)

	const serverID = "image-upstream"
	client := &UpstreamClient{
		ID:            serverID,
		BaseURL:       upstreamServer.URL,
		StreamBaseURL: upstreamServer.URL,
		Online:        true,
		UserID:        "image-test-user",
		AccessToken:   "image-test-token",
		Config:        UpstreamConfig{ID: serverID, PlaybackMode: mode},
		transport:     http.DefaultTransport,
		httpClient:    upstreamServer.Client(),
	}
	idStore, err := NewIDStore(t.TempDir(), nil, serverID)
	if err != nil {
		t.Fatalf("create ID store: %v", err)
	}
	t.Cleanup(func() { _ = idStore.Close() })
	virtualID := idStore.GetOrCreateVirtualID("upstream-item", serverID)
	config := &Config{
		Playback: PlaybackConfig{Mode: mode, ProxyImages: proxyImages},
		Upstream: []UpstreamConfig{{ID: serverID, PlaybackMode: mode}},
	}
	app := &App{
		ConfigStore: &ConfigStore{config: config},
		Upstream:    &UpstreamPool{clients: []*UpstreamClient{client}},
		IDStore:     idStore,
	}
	return app, virtualID
}

func imageRequest(virtualID string) *http.Request {
	req := anonymousImageRequest(virtualID)
	reqCtx := &RequestContext{ProxyUser: &tokenInfo{UserID: "ordinary-user", Role: "user"}}
	return req.WithContext(context.WithValue(req.Context(), requestContextKey{}, reqCtx))
}

func anonymousImageRequest(virtualID string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "http://eio.example/Items/"+virtualID+"/Images/Primary", nil)
	req.SetPathValue("itemId", virtualID)
	req.SetPathValue("imageType", "Primary")
	return req
}

func TestImageHandoffEnabledModes(t *testing.T) {
	for _, test := range []struct {
		name                string
		mode                string
		globalMode          string
		proxyImages         bool
		upstreamProxyImages *bool
		anonymous           bool
		negotiation         bool
		parental            bool
		want                bool
	}{
		{name: "proxy mode", mode: "proxy", want: false},
		{name: "default mode", want: false},
		{name: "global direct default", globalMode: "direct", want: true},
		{name: "proxy overrides global direct", globalMode: "direct", mode: "proxy", want: false},
		{name: "unknown mode", mode: "unknown", want: false},
		{name: "direct mode", mode: "direct", want: true},
		{name: "redirect mode", mode: "redirect", want: true},
		{name: "image proxy enabled", mode: "direct", proxyImages: true, want: false},
		{name: "upstream direct image override", mode: "direct", proxyImages: true, upstreamProxyImages: testBoolPointer(false), want: true},
		{name: "upstream proxy image override", mode: "direct", upstreamProxyImages: testBoolPointer(true), want: false},
		{name: "proxy mode overrides direct image setting", mode: "proxy", upstreamProxyImages: testBoolPointer(false), want: false},
		{name: "anonymous direct", mode: "direct", anonymous: true, want: false},
		{name: "anonymous redirect with direct override", mode: "redirect", proxyImages: true, upstreamProxyImages: testBoolPointer(false), anonymous: true, want: false},
		{name: "parental policy permits direct mode", mode: "direct", parental: true, want: true},
		{name: "strict negotiation", mode: "direct", negotiation: true, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := &App{ConfigStore: &ConfigStore{config: &Config{Playback: PlaybackConfig{Mode: test.globalMode, ProxyImages: test.proxyImages}}}}
			client := &UpstreamClient{Config: UpstreamConfig{PlaybackMode: test.mode, ProxyImages: test.upstreamProxyImages}}
			req := imageRequest("virtual-item")
			reqCtx := requestContextFrom(req.Context())
			if test.anonymous {
				reqCtx.ProxyUser = nil
			}
			if test.negotiation {
				reqCtx.PlaybackNegotiation = &playbackNegotiation{}
			}
			if test.parental {
				reqCtx.Parental = newParentalReadSession(7, false)
			}
			if got := app.imageHandoffEnabled(req, client); got != test.want {
				t.Fatalf("imageHandoffEnabled = %t, want %t", got, test.want)
			}
		})
	}
}

func TestItemImageAnonymousAlwaysRelayed(t *testing.T) {
	for _, mode := range []string{"direct", "redirect"} {
		for _, redirect := range []bool{false, true} {
			t.Run(mode+"/upstreamRedirect="+strconv.FormatBool(redirect), func(t *testing.T) {
				var requests atomic.Int32
				app, virtualID := newImagePlaybackTestApp(t, mode, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if r.Method != http.MethodGet || r.Header.Get("Range") != "" {
						t.Error("anonymous image should use a normal GET without a handoff probe")
					}
					if redirect && r.URL.Path != "/poster" {
						w.Header().Set("Location", "/poster")
						w.WriteHeader(http.StatusFound)
						return
					}
					_, _ = io.WriteString(w, "public-image")
				}))
				client := app.Upstream.ClientByID("image-upstream")
				client.Config.FollowRedirects = true
				req := anonymousImageRequest(virtualID)
				wantRequests := int32(1)
				if redirect {
					// Middleware creates a request context even when there is no user.
					req = req.WithContext(context.WithValue(req.Context(), requestContextKey{}, &RequestContext{}))
					wantRequests++
				}
				response := httptest.NewRecorder()
				app.handleItemImage(response, req)
				if response.Code != http.StatusOK || response.Header().Get("Location") != "" || response.Body.String() != "public-image" {
					t.Fatalf("anonymous request got status %d, want only the relayed image", response.Code)
				}
				if got := requests.Load(); got != wantRequests {
					t.Fatalf("upstream requests = %d, want %d", got, wantRequests)
				}
			})
		}
	}
}

func TestValidHandoffTarget(t *testing.T) {
	app, virtualID := newImagePlaybackTestApp(t, "direct", false, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	client := app.Upstream.ClientByID("image-upstream")
	req := imageRequest(virtualID)
	for _, test := range []struct {
		name string
		url  string
		want bool
	}{
		{name: "upstream origin", url: client.BaseURL + "/Items/upstream-item/Images/Primary", want: true},
		{name: "public CDN", url: "https://cdn.example/poster.jpg?sig=issued", want: true},
		{name: "redirect to EIO host", url: "http://eio.example/Items/" + virtualID + "/Images/Primary", want: false},
		{name: "userinfo", url: "https://user@cdn.example/poster.jpg", want: false},
		{name: "unsupported scheme", url: "ftp://cdn.example/poster.jpg", want: false},
		{name: "private CDN", url: "https://192.168.1.20/poster.jpg", want: true},
		{name: "blocked link-local", url: "http://169.254.169.254/poster.jpg", want: false},
		{name: "EIO default port", url: "http://eio.example:80/poster.jpg", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := validHandoffTarget(req, client, test.url); got != test.want {
				t.Fatalf("validHandoffTarget(%q) = %t, want %t", test.url, got, test.want)
			}
		})
	}
}

func TestItemImageDirectModeHandsOffUpstreamRedirect(t *testing.T) {
	var requests atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("handoff probe = %s Range=%q, want GET with bytes=0-0", r.Method, r.Header.Get("Range"))
		}
		w.Header().Set("Location", "https://cdn.example/poster.jpg?sig=issued")
		w.WriteHeader(http.StatusFound)
	})
	app, virtualID := newImagePlaybackTestApp(t, "direct", false, upstream)
	response := httptest.NewRecorder()
	app.handleItemImage(response, imageRequest(virtualID))

	if response.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302; body=%s", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Location"); got != "https://cdn.example/poster.jpg?sig=issued" {
		t.Fatalf("Location = %q, want the exact upstream-issued URL", got)
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", response.Header().Get("Cache-Control"))
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("upstream request count = %d, want one handoff probe", got)
	}
}

func TestItemImageRedirectModeHandsOffOriginalURLOnSuccess(t *testing.T) {
	var requests atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("handoff probe = %s Range=%q, want GET with bytes=0-0", r.Method, r.Header.Get("Range"))
		}
		w.WriteHeader(http.StatusOK)
	})
	app, virtualID := newImagePlaybackTestApp(t, "redirect", false, upstream)
	response := httptest.NewRecorder()
	app.handleItemImage(response, imageRequest(virtualID))

	if response.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302; body=%s", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Location"); !strings.HasPrefix(got, "http://127.0.0.1:") || !strings.Contains(got, "/Items/upstream-item/Images/Primary") {
		t.Fatalf("Location = %q, want the validated original upstream image URL", got)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("upstream request count = %d, want one handoff probe", got)
	}
}

func TestItemImageHandoffStartsWithRangeGet(t *testing.T) {
	var requests atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("handoff probe = %s Range=%q, want GET with bytes=0-0", r.Method, r.Header.Get("Range"))
		}
		w.Header().Set("Location", "https://cdn.example/fallback.jpg?sig=issued")
		w.WriteHeader(http.StatusFound)
	})
	app, virtualID := newImagePlaybackTestApp(t, "direct", false, upstream)
	response := httptest.NewRecorder()
	app.handleItemImage(response, imageRequest(virtualID))
	if response.Code != http.StatusFound || response.Header().Get("Location") != "https://cdn.example/fallback.jpg?sig=issued" {
		t.Fatalf("response = %d Location=%q, want issued CDN handoff", response.Code, response.Header().Get("Location"))
	}
	if requests.Load() != 1 {
		t.Fatalf("handoff probe count = %d, want one ranged GET", requests.Load())
	}
}

func TestItemImageProxyModeKeepsImageBytesOnEIO(t *testing.T) {
	var requests atomic.Int32
	app, virtualID := newImagePlaybackTestApp(t, "proxy", false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Range") != "" {
			t.Errorf("proxy fetch = %s Range=%q, want GET without Range", r.Method, r.Header.Get("Range"))
		}
		_, _ = io.WriteString(w, "proxied-image")
	}))
	response := httptest.NewRecorder()
	app.handleItemImage(response, imageRequest(virtualID))
	if response.Code != http.StatusOK || response.Body.String() != "proxied-image" || response.Header().Get("Location") != "" {
		t.Fatalf("proxy response = %d %q Location=%q", response.Code, response.Body.String(), response.Header().Get("Location"))
	}
	if requests.Load() != 1 {
		t.Fatalf("proxy request count = %d, want 1", requests.Load())
	}
}

func TestItemImageHEADNeverStartsGET(t *testing.T) {
	var requests atomic.Int32
	app, virtualID := newImagePlaybackTestApp(t, "direct", false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodHead {
			t.Errorf("upstream method = %q, want HEAD", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := imageRequest(virtualID)
	req.Method = http.MethodHead
	response := httptest.NewRecorder()
	app.handleItemImage(response, req)
	if response.Code != http.StatusOK || response.Header().Get("Location") != "" || response.Body.Len() != 0 {
		t.Fatalf("HEAD response = %d body length %d Location=%q", response.Code, response.Body.Len(), response.Header().Get("Location"))
	}
	if requests.Load() != 1 {
		t.Fatalf("HEAD request count = %d, want 1", requests.Load())
	}
}

func TestItemImageParentalPolicyChecksAccessBeforeDelivery(t *testing.T) {
	const imageURL = "https://cdn.example/permitted-image.jpg"
	for _, test := range []struct {
		name         string
		rating       string
		metadataErr  error
		proxyImages  bool
		want         int
		wantLocation string
		wantRequests int32
	}{
		{name: "allowed direct image redirects", rating: "PG-13", want: http.StatusFound, wantLocation: imageURL, wantRequests: 1},
		{name: "allowed image respects upstream proxy setting", rating: "PG-13", proxyImages: true, want: http.StatusOK, wantRequests: 1},
		{name: "disallowed image is denied", rating: "R", want: http.StatusForbidden},
		{name: "unconfirmed rating blocks image", metadataErr: errParentalMetadataShape, want: http.StatusBadGateway},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			app, virtualID := newImagePlaybackTestApp(t, "direct", false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/Items/upstream-item/Images/Primary" {
					t.Errorf("unexpected image request: %s %s", r.Method, r.URL.Path)
				}
				if test.want == http.StatusFound {
					if got := r.Header.Get("Range"); got != "bytes=0-0" {
						t.Errorf("handoff probe Range = %q, want bytes=0-0", got)
					}
					w.Header().Set("Location", imageURL)
					w.WriteHeader(http.StatusFound)
					return
				}
				if got := r.Header.Get("Range"); got != "" {
					t.Errorf("proxied image Range = %q, want empty", got)
				}
				_, _ = io.WriteString(w, "permitted-image")
			}))
			client := app.Upstream.ClientByID("image-upstream")
			client.Config.ProxyImages = testBoolPointer(test.proxyImages)
			session := newParentalReadSession(7, false)
			record := parentalMetadataRecord{complete: true, err: test.metadataErr}
			if test.metadataErr == nil {
				record.item = map[string]any{"Id": "upstream-item", "Type": "Movie", "OfficialRating": test.rating}
			}
			session.store(parentalMetadataKey{client, "upstream-item"}, record)
			req := imageRequest(virtualID)
			reqCtx := &RequestContext{ProxyUser: &tokenInfo{UserID: "child-user", Role: "user"}, Parental: session}
			req = req.WithContext(context.WithValue(req.Context(), requestContextKey{}, reqCtx))
			response := httptest.NewRecorder()
			app.handleItemImage(response, req)
			if got := response.Header().Get("Location"); response.Code != test.want || got != test.wantLocation {
				t.Errorf("parental response = %d Location=%q, want %d Location=%q", response.Code, got, test.want, test.wantLocation)
			}
			if test.want == http.StatusOK && response.Body.String() != "permitted-image" {
				t.Errorf("parental allowed body = %q", response.Body.String())
			}
			if got := requests.Load(); got != test.wantRequests {
				t.Errorf("parental image request count = %d, want %d", got, test.wantRequests)
			}
		})
	}
}

func TestItemImageProxyImagesKeepsImageBytesOnEIO(t *testing.T) {
	var requests atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.Header.Get("Range"); got != "" {
			t.Errorf("Range = %q, want empty for proxied image fetch", got)
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = io.WriteString(w, "image-bytes")
	})
	app, virtualID := newImagePlaybackTestApp(t, "direct", true, upstream)
	response := httptest.NewRecorder()
	app.handleItemImage(response, imageRequest(virtualID))

	if response.Code != http.StatusOK || response.Body.String() != "image-bytes" {
		t.Fatalf("response = %d %q, want proxied image bytes", response.Code, response.Body.String())
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("upstream request count = %d, want one proxied image fetch", got)
	}
}

func TestItemImageInvalidHandoffFallsBackToProxy(t *testing.T) {
	var requests atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method == http.MethodGet && r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Location", "https://user@cdn.example/poster.jpg")
			w.WriteHeader(http.StatusFound)
			return
		}
		if r.Method != http.MethodGet || r.Header.Get("Range") != "" {
			t.Errorf("fallback request = %s Range=%q, want un-ranged GET", r.Method, r.Header.Get("Range"))
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = io.WriteString(w, "fallback-image")
	})
	app, virtualID := newImagePlaybackTestApp(t, "direct", false, upstream)
	response := httptest.NewRecorder()
	app.handleItemImage(response, imageRequest(virtualID))

	if response.Code != http.StatusOK || response.Body.String() != "fallback-image" {
		t.Fatalf("response = %d %q, want EIO-proxied fallback bytes", response.Code, response.Body.String())
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("upstream request count = %d, want one failed probe and one proxied fetch", got)
	}
}

func TestItemImageHandoffKeepsCandidateFallback(t *testing.T) {
	for _, failedStatus := range []int{http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(failedStatus), func(t *testing.T) {
			var failedRequests, fallbackRequests atomic.Int32
			app, virtualID := newImagePlaybackTestApp(t, "direct", false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				failedRequests.Add(1)
				if got := queryValue(r.URL.Query(), "tag"); got != "owner-tag" {
					t.Errorf("tag owner received tag %q", got)
				}
				w.WriteHeader(failedStatus)
			}))
			fallbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fallbackRequests.Add(1)
				if queryKey(r.URL.Query(), "tag") != "" {
					t.Error("fallback image received another server's tag")
				}
				if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" || r.URL.Path != "/Items/fallback-item/Images/Primary" {
					t.Errorf("fallback probe = %s Range=%q %s, want ranged GET for fallback item image", r.Method, r.Header.Get("Range"), r.URL.Path)
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(fallbackServer.Close)
			const fallbackID = "image-fallback"
			app.Upstream.clients = append(app.Upstream.clients, &UpstreamClient{
				ID: fallbackID, Online: true, UserID: "image-test-user", AccessToken: "image-test-token",
				BaseURL: fallbackServer.URL, StreamBaseURL: fallbackServer.URL,
				Config:    UpstreamConfig{ID: fallbackID, PlaybackMode: "direct"},
				transport: http.DefaultTransport, httpClient: fallbackServer.Client(),
			})
			app.ConfigStore.config.Upstream = append(app.ConfigStore.config.Upstream, UpstreamConfig{ID: fallbackID, PlaybackMode: "direct"})
			app.IDStore.AssociateAdditionalInstance(virtualID, "fallback-item", fallbackID)
			app.IDStore.SetImageSource(virtualID, "Primary", "owner-tag", "image-upstream", "upstream-item")
			req := imageRequest(virtualID)
			req.URL.RawQuery = "Tag=owner-tag"
			response := httptest.NewRecorder()
			app.handleItemImage(response, req)
			if response.Code != http.StatusFound || !strings.HasPrefix(response.Header().Get("Location"), fallbackServer.URL+"/Items/fallback-item/Images/Primary") {
				t.Fatalf("fallback response = %d Location=%q, want successful candidate handoff", response.Code, response.Header().Get("Location"))
			}
			if failedRequests.Load() != 2 || fallbackRequests.Load() != 1 {
				t.Fatalf("candidate requests = failed %d fallback %d, want 2 and 1", failedRequests.Load(), fallbackRequests.Load())
			}
		})
	}
}

func TestItemImageUserWithoutParentalPolicyCanHandoff(t *testing.T) {
	var requests atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("handoff probe = %s Range=%q, want GET with bytes=0-0", r.Method, r.Header.Get("Range"))
		}
		w.Header().Set("Location", "https://cdn.example/user-image.jpg")
		w.WriteHeader(http.StatusFound)
	})
	app, virtualID := newImagePlaybackTestApp(t, "direct", false, upstream)
	req := imageRequest(virtualID)
	response := httptest.NewRecorder()
	app.handleItemImage(response, req)

	if response.Code != http.StatusFound || response.Header().Get("Location") != "https://cdn.example/user-image.jpg" {
		t.Fatalf("response = %d Location=%q, want ordinary user image handoff", response.Code, response.Header().Get("Location"))
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("upstream request count = %d, want one handoff probe", got)
	}
}

func TestItemImageConditionalRequestKeepsProxyValidatorPath(t *testing.T) {
	var requests atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.Header.Get("If-None-Match"); got != "\"image-v1\"" {
			t.Errorf("If-None-Match = %q, want forwarded validator", got)
		}
		if got := r.Header.Get("Range"); got != "" {
			t.Errorf("Range = %q, conditional image should skip handoff probe", got)
		}
		w.WriteHeader(http.StatusNotModified)
	})
	app, virtualID := newImagePlaybackTestApp(t, "direct", false, upstream)
	req := imageRequest(virtualID)
	req.URL.RawQuery = "Tag=etag"
	req.Header.Set("If-None-Match", "\"image-v1\"")
	response := httptest.NewRecorder()
	app.handleItemImage(response, req)

	if response.Code != http.StatusNotModified {
		t.Fatalf("status = %d, want 304", response.Code)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("upstream request count = %d, want one conditional proxy fetch", got)
	}
}
