package backend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// Exercise the actual PlaybackInfo and /Videos handlers. The mock player
// follows Location itself so we can distinguish a probe from a relayed body.
func TestPlaybackInfoNativeDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, mode, role, base, upstreamURL, wantPath string
		probe, relay, native                          bool
	}{
		{name: "direct Emby root alias", mode: "direct", role: "user", upstreamURL: "/emby/Videos/item/stream.mkv?MediaSourceId=source", wantPath: "/emby/Videos/item/stream.mkv"},
		{name: "direct prefix exactly once", mode: "direct", role: "admin", base: "/emby", upstreamURL: "/emby/Videos/item/stream.mkv?MediaSourceId=source", wantPath: "/emby/Videos/item/stream.mkv"},
		{name: "direct no URL", mode: "direct", role: "user", base: "/emby", wantPath: "/emby/Videos/item/stream.mkv"},
		{name: "player builds native path", mode: "direct", role: "user", base: "/emby", native: true, upstreamURL: "/Videos/item/stream.mkv?MediaSourceId=source&Tag=negotiated", wantPath: "/emby/Videos/item/stream.mkv"},
		{name: "redirect auto-resolves with follow disabled", mode: "redirect", role: "user", base: "/emby", probe: true, upstreamURL: "/Videos/item/stream.mkv?MediaSourceId=source", wantPath: "/emby/Videos/item/stream.mkv"},
		{name: "proxy", mode: "proxy", role: "user", base: "/emby", relay: true, upstreamURL: "/Videos/item/stream.mkv?MediaSourceId=source", wantPath: "/emby/Videos/item/stream.mkv"},
		{name: "player builds native path redirect", mode: "redirect", role: "user", base: "/emby", native: true, probe: true, wantPath: "/emby/Videos/item/stream.mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes, reads atomic.Int32
			const signedQuery = "sig=issued%2Fvalue"
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/media" || r.URL.RawQuery != signedQuery || r.Header.Get("Range") != "bytes=0-3" {
					t.Errorf("unexpected client request to direct URL")
				}
				reads.Add(1)
				w.Header().Set("Content-Type", "video/x-matroska")
				w.Header().Set("Content-Range", "bytes 0-3/4")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "test")
			}))
			defer cdn.Close()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case tc.base + "/Items/item/PlaybackInfo":
					source := map[string]any{"Id": "source", "Container": "mkv", "SupportsDirectPlay": true, "Protocol": "File"}
					if tc.upstreamURL != "" {
						source[directStreamField] = tc.upstreamURL
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"PlaySessionId": "session", "MediaSources": []any{source}})
				case tc.wantPath:
					if tc.native && !tc.probe {
						q := r.URL.Query()
						if q.Get("Tag") != "negotiated" || q.Get("PlaySessionId") != "session" || q.Get("StartTimeTicks") != "1200" || q.Get("AudioStreamIndex") != "2" {
							t.Error("lost negotiated tag, session or late seek/audio selection")
						}
					}
					if r.URL.Query().Get("MediaSourceId") != "source" {
						t.Error("lost original media source ID")
					}
					if r.Header.Get("Range") == "bytes=0-0" {
						probes.Add(1)
						w.Header().Set("Location", "/emby/issued?sig=fixture%2Fvalue")
						w.WriteHeader(http.StatusTemporaryRedirect)
						return
					}
					if !tc.relay && r.URL.Query().Get("api_key") != "mock-auth" {
						t.Error("direct player has no upstream auth")
					}
					if r.Header.Get("Range") == "bytes=0-0" {
						probes.Add(1)
						w.WriteHeader(http.StatusPartialContent)
						return
					}
					fallthrough
				case "/emby/issued":
					if r.Header.Get("Range") == "bytes=0-0" {
						probes.Add(1)
						if tc.probe {
							w.Header().Set("Location", cdn.URL+"/media?"+signedQuery)
							w.WriteHeader(http.StatusFound)
							return
						}
						w.WriteHeader(http.StatusPartialContent)
						return
					}
					reads.Add(1)
					if r.Header.Get("Range") != "bytes=0-3" {
						t.Error("player range not preserved")
					}
					w.Header().Set("Content-Type", "video/x-matroska")
					w.Header().Set("Content-Range", "bytes 0-3/4")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, "test")
				default:
					t.Error("incorrect upstream route")
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			store, err := NewIDStore(t.TempDir(), nil, "server")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			id := store.GetOrCreateVirtualID("item", "server")
			config := UpstreamConfig{ID: "server", PlaybackMode: tc.mode, FollowRedirects: false}
			client := &UpstreamClient{ID: "server", Name: "fixture", BaseURL: upstream.URL + tc.base, StreamBaseURL: upstream.URL + tc.base, Online: true, AccessToken: "mock-auth", UserID: "fixture-user", Config: config, transport: http.DefaultTransport, httpClient: upstream.Client()}
			app := &App{ConfigStore: &ConfigStore{config: &Config{Server: ServerConfig{ID: "local"}, Playback: PlaybackConfig{Mode: "proxy"}, Upstream: []UpstreamConfig{config}}}, Upstream: &UpstreamPool{clients: []*UpstreamClient{client}}, IDStore: store, StreamResources: newStreamResourceStore()}
			request := func(raw string) *http.Request {
				r := httptest.NewRequest("GET", raw, nil)
				r.SetPathValue("itemId", id)
				req := &RequestContext{ProxyUser: &tokenInfo{UserID: "ordinary", Role: tc.role}, ProxyToken: "fixture-local"}
				return r.WithContext(context.WithValue(r.Context(), requestContextKey{}, req))
			}
			rec := httptest.NewRecorder()
			app.handlePlaybackInfo(rec, request("/Items/"+id+"/PlaybackInfo"))
			if rec.Code != 200 || strings.Contains(rec.Body.String(), "mock-auth") || strings.Contains(rec.Body.String(), upstream.URL) {
				t.Fatalf("unsafe or invalid PlaybackInfo status %d", rec.Code)
			}
			var result struct {
				PlaySessionId string
				MediaSources  []struct{ Id, DirectStreamUrl string }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || len(result.MediaSources) != 1 {
				t.Fatal("no media source")
			}
			raw := result.MediaSources[0].DirectStreamUrl
			if !strings.HasPrefix(raw, "/Videos/"+id+"/eio-resource/") {
				t.Fatal("missing relative playback URL")
			}
			if tc.native {
				raw = "/Videos/" + id + "/stream.mkv?Static=true&mediasourceid=" + result.MediaSources[0].Id
				if !tc.probe {
					raw += "&playsessionid=" + result.PlaySessionId + "&starttimeticks=1200&audiostreamindex=2"
				}
			}
			media := request(raw)
			media.SetPathValue("rest", strings.TrimPrefix(media.URL.Path, "/Videos/"+id+"/"))
			media.Header.Set("Range", "bytes=0-3")
			rec = httptest.NewRecorder()
			app.handleVideoProxy(rec, media)
			if tc.relay {
				if rec.Code != 206 || rec.Header().Get("Location") != "" || rec.Body.String() != "test" {
					t.Fatalf("expected relayed Range response, got %d", rec.Code)
				}
			} else {
				if rec.Code != 302 || rec.Body.Len() != 0 || reads.Load() != 0 {
					t.Fatalf("handoff status %d upstream reads %d", rec.Code, reads.Load())
				}
				location := rec.Header().Get("Location")
				if tc.probe {
					if location != cdn.URL+"/media?"+signedQuery {
						t.Fatal("issued direct URL changed")
					}
				} else if !strings.HasPrefix(location, upstream.URL+"/") || strings.Contains(location, "fixture-local") {
					t.Fatal("wrong direct client Location")
				}
				get, err := http.NewRequest("GET", location, nil)
				if err != nil {
					t.Fatal(err)
				}
				get.Header.Set("Range", "bytes=0-3")
				resp, err := upstream.Client().Do(get)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != 206 || string(body) != "test" {
					t.Fatal("client range request failed")
				}
			}
			if reads.Load() != 1 || tc.probe && probes.Load() != 2 || !tc.probe && probes.Load() != 0 {
				t.Fatalf("media reads=%d probes=%d", reads.Load(), probes.Load())
			}
		})
	}
}

func TestPlaybackInfoIssuedCDN(t *testing.T) {
	store, err := NewIDStore(t.TempDir(), nil, "upstream")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const signed = "https://cdn.example.invalid/media/opaque?sig=a%2Fb&expires=1700000000"
	client := &UpstreamClient{ID: "upstream", BaseURL: "https://upstream.example/emby", StreamBaseURL: "https://upstream.example/emby", AccessToken: "mock-auth", Online: true, UserID: "upstream-user"}
	ctx := &RequestContext{ProxyUser: &tokenInfo{UserID: "viewer", Role: "user"}, ProxyToken: "fixture-local"}
	req := httptest.NewRequest("GET", "https://eio.example/Items/item/PlaybackInfo", nil)
	req = req.WithContext(context.WithValue(req.Context(), requestContextKey{}, ctx))
	for _, mode := range []string{"direct", "redirect"} {
		app := &App{IDStore: store, ConfigStore: &ConfigStore{config: &Config{Playback: PlaybackConfig{Mode: mode}, Upstream: []UpstreamConfig{{ID: client.ID}}}}, Upstream: &UpstreamPool{clients: []*UpstreamClient{client}}, StreamResources: newStreamResourceStore()}
		source := map[string]any{"Container": "mkv"}
		plan := planPlaybackStreamForMode(req, source, signed, client, "item", mode)
		if plan.resourceURL != signed || plan.handoff != externalHandoff {
			t.Fatal("lost issued URL")
		}
		if !app.applyPlaybackDirectStreams(httptest.NewRecorder(), "virtual", "fixture-local", "session", "viewer", []playbackDirectStream{plan}) {
			t.Fatal("registration failed")
		}
		raw, _ := url.Parse(playbackStringField(source, directStreamField))
		handle := strings.TrimPrefix(raw.Path, "/Videos/virtual/eio-resource/")
		w := httptest.NewRecorder()
		app.serveStreamResource(w, req, "virtual", handle)
		if w.Code != 302 || w.Header().Get("Location") != signed {
			t.Fatalf("%s did not preserve the exact issued URL", mode)
		}
		app.ConfigStore.config.Playback.Mode = "proxy"
		w = httptest.NewRecorder()
		app.serveStreamResource(w, req, "virtual", handle)
		if w.Code != 409 || w.Header().Get("Location") != "" {
			t.Error("stale client-only URL was used after mode change")
		}
	}
	for _, raw := range []string{"file:///media/movie.mkv", "https://eio.example/Videos/item/stream.mkv", "//cdn.example.invalid/media?sig=x", "https://upstream.example/emby/Videos/wrong/stream.mkv", "https://user@cdn.example/media?sig=x", signed + "&other=mock-auth", signed + "&other=fixture-local", "https://169.254.0.1/stream?sig=x"} {
		if planPlaybackStreamForMode(req, map[string]any{}, raw, client, "item", "direct").resourceURL != "" {
			t.Error("invalid handoff URL accepted")
		}
	}
	if planPlaybackStreamForMode(req, map[string]any{}, signed, client, "item", "proxy").resourceURL != "" {
		t.Fatal("client-only CDN URL used as a server resource")
	}
}
