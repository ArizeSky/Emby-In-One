package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestValidatePlaybackMode(t *testing.T) {
	for _, mode := range []string{"proxy", "direct", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			if err := validatePlaybackMode(mode); err != nil {
				t.Fatalf("validatePlaybackMode(%q) = %v", mode, err)
			}
		})
	}
	if err := validatePlaybackMode("unknown"); err == nil {
		t.Fatal("validatePlaybackMode accepted an unknown mode")
	}
}

func TestClientFacingPlaybackURLAddsUpstreamAuthWhenMissing(t *testing.T) {
	client := &UpstreamClient{BaseURL: "https://upstream.example", AccessToken: "upstream-test-token"}
	got := clientFacingPlaybackURL(client, "https://upstream.example/emby/Videos/item/stream.mkv?MediaSourceId=source")
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if parsed.Query().Get("api_key") != "upstream-test-token" {
		t.Fatalf("api_key = %q, want upstream token", parsed.Query().Get("api_key"))
	}
	if parsed.Query().Get("MediaSourceId") != "source" {
		t.Fatalf("MediaSourceId = %q, want preserved source", parsed.Query().Get("MediaSourceId"))
	}

	got = clientFacingPlaybackURL(client, "https://upstream.example/stream.mkv?api_key=issued-token&Tag=signed")
	parsed, err = url.Parse(got)
	if err != nil {
		t.Fatalf("parse signed result: %v", err)
	}
	if parsed.Query().Get("api_key") != "issued-token" || parsed.Query().Get("Tag") != "signed" {
		t.Fatalf("issued query was changed: %q", parsed.RawQuery)
	}
	got = clientFacingPlaybackURL(client, "https://upstream.example/stream.mkv?api_key=&MediaSourceId=source")
	if got != "https://upstream.example/stream.mkv?api_key=upstream-test-token&MediaSourceId=source" {
		t.Fatalf("empty auth query was not repaired: %q", got)
	}
}

func TestNativePlaybackSourceURLHandlesAudioAndHTTPPathFallbacks(t *testing.T) {
	audio := map[string]any{
		"SupportsDirectPlay": true,
		"MediaType":          "Audio",
		"Container":          "flac",
	}
	got := nativePlaybackSourceURL(audio, "original-item", "original-source")
	if !strings.HasPrefix(got, "/Audio/original-item/stream.flac?") || !strings.Contains(got, "MediaSourceId=original-source") {
		t.Fatalf("audio fallback URL = %q, want upstream Audio route and source ID", got)
	}

	httpSource := map[string]any{"Protocol": "Http", "Path": "https://upstream.example/Audio/original-item/stream.flac?MediaSourceId=original-source"}
	if got := nativePlaybackSourceURL(httpSource, "original-item", "original-source"); got != httpSource["Path"] {
		t.Fatalf("HTTP source fallback URL = %q, want its supplied Path", got)
	}
	if got := strictPlaybackFallbackURL(audio, "virtual-item"); !strings.HasPrefix(got, "/Audio/virtual-item/stream.flac") {
		t.Fatalf("strict audio fallback URL = %q, want Audio route", got)
	}
}

func TestPlaybackModeForRequestRespectsRoutingExceptStrictWeb(t *testing.T) {
	app := &App{
		ConfigStore: &ConfigStore{config: &Config{Playback: PlaybackConfig{Mode: "direct"}}},
	}
	client := &UpstreamClient{Config: UpstreamConfig{PlaybackMode: "redirect"}}

	adminRequest := httptest.NewRequest("GET", "/Items/item/PlaybackInfo", nil)
	adminContext := &RequestContext{ProxyUser: &tokenInfo{Role: "admin"}}
	adminRequest = adminRequest.WithContext(context.WithValue(adminRequest.Context(), requestContextKey{}, adminContext))
	if got := app.playbackModeForRequest(adminRequest, client); got != "redirect" {
		t.Fatalf("admin playback mode = %q, want redirect", got)
	}

	userRequest := httptest.NewRequest("GET", "/Items/item/PlaybackInfo", nil)
	userContext := &RequestContext{ProxyUser: &tokenInfo{UserID: "user-1", Role: "user"}}
	userRequest = userRequest.WithContext(context.WithValue(userRequest.Context(), requestContextKey{}, userContext))
	if got := app.playbackModeForRequest(userRequest, client); got != "redirect" {
		t.Fatalf("ordinary user playback mode = %q, want redirect", got)
	}

	for _, policy := range []*parentalReadSession{
		newParentalReadSession(7, false),
		newParentalReadSession(0, true),
		newParentalReadSession(15, true),
	} {
		userContext.Parental = policy
		for _, mode := range []string{"", "proxy", "direct", "redirect"} {
			configured := &UpstreamClient{Config: UpstreamConfig{PlaybackMode: mode}}
			want := mode
			if want == "" {
				want = "direct"
			}
			if got := app.playbackModeForRequest(userRequest, configured); got != want {
				t.Errorf("max=%d blockUnrated=%t upstream=%q: got %q, want %q", policy.maxRating, policy.blockUnrated, mode, got, want)
			}
		}
	}

	strictRequest := httptest.NewRequest("GET", "/eio/playback/v1/Items/item/PlaybackInfo", nil)
	strictContext := &RequestContext{PlaybackNegotiation: &playbackNegotiation{}}
	strictRequest = strictRequest.WithContext(context.WithValue(strictRequest.Context(), requestContextKey{}, strictContext))
	if got := app.playbackModeForRequest(strictRequest, client); got != "proxy" {
		t.Fatalf("strict playback mode = %q, want proxy", got)
	}
}

func TestResourceHandoffCannotReuseRelayHandle(t *testing.T) {
	store := newStreamResourceStore()
	entry := streamResourceEntry{UserID: "user", VirtualItemID: "virtual", ServerID: "server", OriginalID: "original", ResourceURL: "https://upstream.example/Videos/original/stream.mkv"}
	relay := entry
	entry.Handoff = upstreamHandoff
	handles, ok := store.registerAll([]streamResourceEntry{relay, entry})
	if !ok || handles[0] == handles[1] {
		t.Fatal("relay and handoff reused one handle")
	}
}

func TestServeStreamResourceRedirectOnlyReturnsUpstreamLocation(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("handoff probe = %s Range=%q, want GET bytes=0-0", r.Method, r.Header.Get("Range"))
		}
		w.Header().Set("Location", target.URL+"/media?sig=signed")
		w.WriteHeader(http.StatusFound)
	}))
	defer upstream.Close()
	upstreamURL := upstream.URL + "/emby/Videos/original/stream.mkv"
	client := &UpstreamClient{
		ID:            "server-1",
		Online:        true,
		UserID:        "upstream-user",
		BaseURL:       upstream.URL + "/emby",
		StreamBaseURL: upstream.URL + "/emby",
		AccessToken:   "upstream-test-token",
	}
	store := newStreamResourceStore()
	handles, ok := store.registerAll([]streamResourceEntry{{
		UserID:        "admin",
		VirtualItemID: "virtual-item",
		ServerID:      "server-1",
		OriginalID:    "original",
		ResourceURL:   upstreamURL,
		Handoff:       upstreamHandoff,
	}})
	if !ok {
		t.Fatal("register redirect resource")
	}

	app := &App{
		ConfigStore:     &ConfigStore{config: &Config{Playback: PlaybackConfig{Mode: "redirect"}, Upstream: []UpstreamConfig{{ID: "server-1"}}}},
		Upstream:        &UpstreamPool{clients: []*UpstreamClient{client}},
		StreamResources: store,
	}
	req := httptest.NewRequest("GET", "/Videos/virtual-item/eio-resource/"+handles[0]+".mkv", nil)
	reqCtx := &RequestContext{ProxyUser: &tokenInfo{Role: "admin"}}
	req = req.WithContext(context.WithValue(req.Context(), requestContextKey{}, reqCtx))
	response := httptest.NewRecorder()

	app.serveStreamResource(response, req, "virtual-item", handles[0]+".mkv")
	if response.Code != 302 {
		t.Fatalf("status = %d, want 302; body=%s", response.Code, response.Body.String())
	}
	location, err := url.Parse(response.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if location.Host != strings.TrimPrefix(target.URL, "http://") || location.Query().Get("sig") != "signed" {
		t.Fatalf("unexpected redirect Location: %q", response.Header().Get("Location"))
	}
	if response.Body.Len() != 0 {
		t.Fatalf("redirect response unexpectedly carried %d body bytes", response.Body.Len())
	}
}

func TestServeStreamResourceRedirectOnlyHEADDoesNotProbeWithGET(t *testing.T) {
	var upstreamRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		upstreamRequests.Add(1)
	}))
	defer upstream.Close()
	client := &UpstreamClient{
		ID: "server-1", Online: true, UserID: "upstream-user",
		BaseURL: upstream.URL + "/emby", StreamBaseURL: upstream.URL + "/emby", AccessToken: "upstream-test-token",
	}
	store := newStreamResourceStore()
	handles, ok := store.registerAll([]streamResourceEntry{{
		UserID: "admin", VirtualItemID: "virtual-item", ServerID: "server-1", OriginalID: "original",
		ResourceURL: upstream.URL + "/emby/Videos/original/stream.mkv", Handoff: upstreamHandoff,
	}})
	if !ok {
		t.Fatal("register redirect resource")
	}
	app := &App{
		ConfigStore:     &ConfigStore{config: &Config{Playback: PlaybackConfig{Mode: "redirect"}, Upstream: []UpstreamConfig{{ID: "server-1"}}}},
		Upstream:        &UpstreamPool{clients: []*UpstreamClient{client}},
		StreamResources: store,
	}
	req := httptest.NewRequest(http.MethodHead, "/Videos/virtual-item/eio-resource/"+handles[0]+".mkv", nil)
	reqCtx := &RequestContext{ProxyUser: &tokenInfo{Role: "admin"}}
	req = req.WithContext(context.WithValue(req.Context(), requestContextKey{}, reqCtx))
	response := httptest.NewRecorder()
	app.serveStreamResource(response, req, "virtual-item", handles[0]+".mkv")
	if response.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302; body=%s", response.Code, response.Body.String())
	}
	if !strings.HasPrefix(response.Header().Get("Location"), upstream.URL+"/emby/Videos/original/stream.mkv?") {
		t.Fatalf("HEAD Location = %q, want original upstream URL", response.Header().Get("Location"))
	}
	if got := upstreamRequests.Load(); got != 0 {
		t.Fatalf("upstream requests = %d, want no GET probe for client HEAD", got)
	}
}

func TestResolveUpstreamHandoffURLUsesOriginalURLWithoutRedirect(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("handoff probe = %s Range=%q, want GET bytes=0-0", r.Method, r.Header.Get("Range"))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	client := &UpstreamClient{ID: "server-1", BaseURL: upstream.URL, StreamBaseURL: upstream.URL, AccessToken: "token", UserID: "user"}
	app := &App{}
	request := httptest.NewRequest("GET", "http://proxy.test/stream", nil)
	got, err := app.resolveUpstreamHandoffURL(request.Context(), request, client, upstream.URL+"/media")
	if err != nil {
		t.Fatalf("resolveUpstreamHandoffURL() error = %v", err)
	}
	if got != upstream.URL+"/media?api_key=token" {
		t.Fatalf("handoff URL = %q, want upstream URL with auth", got)
	}
}

func TestResolveUpstreamHandoffURLUsesRangeGETToCaptureCDNRedirect(t *testing.T) {
	target := "https://cdn.example/media?sig=issued"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			// Some servers answer HEAD successfully but issue the CDN URL only on GET.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("fallback probe = %s Range=%q, want GET bytes=0-0", r.Method, r.Header.Get("Range"))
		}
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusFound)
	}))
	defer upstream.Close()
	client := &UpstreamClient{ID: "server-1", BaseURL: upstream.URL, StreamBaseURL: upstream.URL, AccessToken: "token", UserID: "user"}
	app := &App{}
	request := httptest.NewRequest("GET", "http://proxy.test/stream", nil)
	got, err := app.resolveUpstreamHandoffURL(request.Context(), request, client, upstream.URL+"/media")
	if err != nil {
		t.Fatalf("resolveUpstreamHandoffURL() error = %v", err)
	}
	if got != target {
		t.Fatalf("handoff URL = %q, want exact CDN Location %q", got, target)
	}
}

func TestPlaybackResourcesKeepSourceAndSessionSeparate(t *testing.T) {
	store := newStreamResourceStore()
	entry := streamResourceEntry{UserID: "user", VirtualItemID: "item", ServerID: "server", OriginalID: "orig", ResourceURL: "https://upstream.example/Videos/orig/stream.mkv", NativeSession: "session", SourceID: "v1", PlaybackMedia: true, Handoff: upstreamHandoff}
	first, _ := store.put(entry)
	entry.SourceID = "v2"
	second, _ := store.put(entry)
	if first == second || store.nativeHandle("user", "item", "server", "orig", "v2", "session") != second {
		t.Fatal("distinct versions reused the same handle")
	}
	if store.nativeHandle("other", "item", "server", "orig", "v2", "session") != "" || store.nativeHandle("user", "item", "server", "orig", "v1", "different") != "" {
		t.Fatal("wrong user or session matched")
	}
}

func TestNoStaticFallbackForLiveAndManifestSources(t *testing.T) {
	for _, protocol := range []string{"Hls", "Dash", "Live"} {
		source := map[string]any{"Protocol": protocol, "SupportsDirectPlay": true, "IsLiveStream": protocol == "Live"}
		if nativePlaybackSourceURL(source, "item", "source") != "" {
			t.Error("constructed invalid static URL")
		}
	}
}
