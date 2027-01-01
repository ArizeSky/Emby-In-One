package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func privacyTestRequest(role string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/Items/item", nil)
	reqCtx := &RequestContext{ProxyUser: &tokenInfo{Role: role}}
	return r.WithContext(context.WithValue(r.Context(), requestContextKey{}, reqCtx))
}

func privacyTestMediaSource(index int) map[string]any {
	return map[string]any{
		"Id":              "source-" + string(rune('a'+index)),
		"Container":       "mkv",
		"Path":            "/upstream/private/movie-" + string(rune('a'+index)) + ".mkv",
		"DirectStreamUrl": "http://upstream.invalid/stream?api_key=upstream-secret",
		"TranscodingUrl":  "http://upstream.invalid/transcode?api_key=upstream-secret",
		"MediaStreams":    []any{map[string]any{"Type": "Subtitle", "Path": "/upstream/private/subtitle.srt", "DeliveryUrl": "http://upstream.invalid/subtitle"}},
		"RunTimeTicks":    int64(123),
	}
}

func assertRedactedMediaSourcePath(t *testing.T, source map[string]any) {
	t.Helper()
	value, present := source["Path"]
	if !present {
		t.Fatal("MediaSource.Path is absent; required-field clients reject the response")
	}
	if value != redactedMediaSourcePath {
		t.Fatalf("MediaSource.Path = %#v, want redacted empty string", value)
	}
}

func TestRestrictedMediaSourcePathIsPresentButRedacted(t *testing.T) {
	t.Run("detail", func(t *testing.T) {
		sources := []map[string]any{privacyTestMediaSource(0), privacyTestMediaSource(1)}
		for _, source := range privacyDetailMediaSources(privacyTestRequest("user"), sources, "item") {
			assertRedactedMediaSourcePath(t, source)
		}
	})

	t.Run("list", func(t *testing.T) {
		item := map[string]any{"Id": "episode", "MediaSources": []any{privacyTestMediaSource(0), privacyTestMediaSource(1)}}
		privacyListItemMedia(privacyTestRequest("user"), []map[string]any{item})
		for _, source := range clientMediaSourceMaps(item["MediaSources"]) {
			assertRedactedMediaSourcePath(t, source)
		}
	})

	t.Run("generic response", func(t *testing.T) {
		payload := map[string]any{
			"Items": []any{
				map[string]any{"Id": "episode", "MediaSources": []any{privacyTestMediaSource(0), privacyTestMediaSource(1)}},
			},
		}
		sanitizeRestrictedMediaNode(payload)
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body := string(encoded)
		for _, secret := range []string{"/upstream/private", "upstream.invalid", "upstream-secret"} {
			if strings.Contains(body, secret) {
				t.Fatalf("restricted response leaked %q: %s", secret, body)
			}
		}
		for _, source := range clientMediaSourceMaps(payload["Items"].([]any)[0].(map[string]any)["MediaSources"]) {
			assertRedactedMediaSourcePath(t, source)
		}
	})

	t.Run("playback", func(t *testing.T) {
		source := privacyTestMediaSource(0)
		source["DirectStreamUrl"] = "/Videos/episode/stream.mkv"
		privacyPlaybackMediaSources(privacyTestRequest("user"), []map[string]any{source}, "episode")
		assertRedactedMediaSourcePath(t, source)
		if got := source["DirectStreamUrl"]; got != "/Videos/episode/stream.mkv" {
			t.Fatalf("local playback URL was removed: %#v", got)
		}
	})
}

func TestAdminMediaSourcePathIsUnchanged(t *testing.T) {
	source := privacyTestMediaSource(0)
	want := source["Path"]
	privacyDetailMediaSources(privacyTestRequest("admin"), []map[string]any{source}, "item")
	if got := source["Path"]; got != want {
		t.Fatalf("admin MediaSource.Path = %#v, want %#v", got, want)
	}
}
