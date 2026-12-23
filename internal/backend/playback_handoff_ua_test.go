package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestPlaybackHandoffUserAgent(t *testing.T) {
	const (
		base   = "https://upstream.example"
		cdn    = "https://cdn.example/file?sig=fixture"
		video  = "/Videos/item/stream.mkv"
		image  = "/Items/item/Images/Primary"
		player = "FixturePlayer/2.0 (TestOS; Video)"
		saved  = "StoredClient/1.0"
	)
	for _, tc := range []struct{ name, method, path, mode, ua, wantUA string }{
		{"player", "GET", video, "passthrough", player, player},
		{"player", "HEAD", video, "passthrough", player, player},
		{"absent", "GET", video, "passthrough", "", saved},
		{"absent", "HEAD", video, "passthrough", "", saved},
		{"invalid", "GET", video, "passthrough", "Bad\tUA", saved},
		{"last-success", "GET", video, "passthrough", player, player},
		{"custom", "GET", video, "custom", player, "Custom/1"},
		{"custom", "HEAD", video, "custom", player, "Custom/1"},
		{"resident", "GET", video, "resident", player, "Resident/1"},
		{"resident", "HEAD", video, "resident", player, "Resident/1"},
		{"image", "GET", image, "passthrough", player, saved},
	} {
		t.Run(tc.name+"/"+tc.method, func(t *testing.T) {
			captured := http.Header{
				"User-Agent": {saved}, "X-Emby-Client": {"StoredClient"}, "X-Emby-Client-Version": {"1.0"},
				"X-Emby-Device-Name": {"FixtureScreen"}, "X-Emby-Device-Id": {"fixture-device"},
			}
			app := &App{Logger: newPlaybackHandoffTestLogger(), Identity: &ClientIdentityService{
				entries: make(map[string]capturedEntry), lastSuccessByServer: make(map[string]capturedEntry),
			}}
			r := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.ua != "" {
				r.Header.Set("User-Agent", tc.ua)
			}
			req := &RequestContext{Headers: r.Header.Clone(), ProxyToken: "fixture-session"}
			if tc.name == "last-success" {
				app.Identity.SaveLastSuccess("fixture-server", captured)
			} else {
				app.Identity.SetCaptured(req.ProxyToken, captured)
			}
			r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, req))

			calls := 0
			client := newPlaybackHandoffTestClient(base, playbackHandoffRoundTripFunc(func(hop *http.Request) (*http.Response, error) {
				calls++
				if hop.Method != tc.method || hop.URL.Host != "upstream.example" || hop.UserAgent() != tc.wantUA {
					t.Errorf("hop %d got %s %s UA %q, want %s upstream UA %q", calls, hop.Method, hop.URL.Host, hop.UserAgent(), tc.method, tc.wantUA)
				}
				if tc.mode == "passthrough" {
					for key := range captured {
						if key != "User-Agent" && hop.Header.Get(key) != captured.Get(key) {
							t.Errorf("hop %d lost captured %s", calls, key)
						}
					}
				}
				if calls == 1 && hop.URL.Path == tc.path {
					return playbackHandoffTestResponse(hop, http.StatusTemporaryRedirect, "/next", http.NoBody), nil
				}
				if calls != 2 || hop.URL.Path != "/next" {
					t.Fatalf("unexpected hop %d to %q", calls, hop.URL.Path)
				}
				return playbackHandoffTestResponse(hop, http.StatusFound, cdn, http.NoBody), nil
			}))
			client.serverKey = "fixture-server"
			client.Config = UpstreamConfig{SpoofClient: tc.mode, FollowRedirects: false, CustomUserAgent: "Custom/1"}
			if tc.mode == "resident" {
				client.residentIdentity = &residentIdentitySnapshot{Headers: http.Header{"User-Agent": {"Resident/1"}}}
			}
			if tc.path == image {
				if got, err := app.resolveUpstreamHandoffURL(r.Context(), r, client, base+tc.path); err != nil || got != cdn {
					t.Fatalf("image handoff got %q, %v", got, err)
				}
			} else {
				w := httptest.NewRecorder()
				handled, fallback := app.writePlaybackHandoffOrProxy(w, r, client, base+tc.path, "redirect", upstreamHandoff)
				if !handled || fallback || w.Code != http.StatusFound || w.Header().Get("Location") != cdn {
					t.Fatalf("handoff status=%d handled=%v fallback=%v", w.Code, handled, fallback)
				}
			}
			if calls != 2 {
				t.Errorf("got %d upstream requests, want 2", calls)
			}
			logs := playbackHandoffTestLogText(t, app.Logger)
			if strings.Contains(logs, player) || strings.Contains(logs, saved) || strings.Contains(logs, tc.wantUA) {
				t.Error("handoff logged a raw User-Agent")
			}
			if tc.name == "last-success" {
				if !reflect.DeepEqual(app.Identity.GetLastSuccess(client.serverKey), captured) || !strings.Contains(logs, "mismatch=true action=use-player") {
					t.Error("expected a request-only UA change and a mismatch diagnostic")
				}
			} else if !reflect.DeepEqual(app.Identity.GetCaptured(req.ProxyToken), captured) || !reflect.DeepEqual(app.Identity.GetLatestCaptured(), captured) {
				t.Error("handoff changed the stored identity")
			}
		})
	}
}
