package backend

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// OpenList's built-in /@emby Emby API is not shaped like a real Emby: its
// PlaybackInfo answers with Protocol:"Http", Path as the absolute stream
// address and DirectStreamUrl as the relative form of the same stream. Both
// self-contained stream URLs embed the upstream account's api_key, so passing
// the raw Path through (even after item-ID string replacement) handed the
// shared upstream credential and the upstream's address to the client.
const (
	openListMediaToken = "eio-test-openlist-upstream-secret"
	openListItemID     = "openlist-item"
	openListSourceID   = "openlist-source"
)

// TestPlaybackInfoHttpPathDropsUpstreamCredentials drives the ordinary
// (non-strict) admin PlaybackInfo path against an OpenList-shaped fake
// upstream. The response must contain neither the upstream token nor the
// upstream address, while a Path that can be proven to address this item's own
// stream on this upstream stays playable through an EIO resource URL; a Path
// that cannot be proven (foreign host here) is removed outright.
func TestPlaybackInfoHttpPathDropsUpstreamCredentials(t *testing.T) {
	var upstreamBase string
	var streamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/@emby/Users/AuthenticateByName":
			writeJSON(w, http.StatusOK, map[string]any{"AccessToken": openListMediaToken, "User": map[string]any{"Id": "openlist-user"}})
		case r.Method == http.MethodGet && r.URL.Path == "/@emby/Items/"+openListItemID+"/PlaybackInfo":
			streamPath := "/@emby/Videos/" + openListItemID + "/stream.mkv?Static=true&MediaSourceId=" + openListSourceID + "&api_key=" + openListMediaToken
			writeJSON(w, http.StatusOK, map[string]any{
				"PlaySessionId": "openlist-session",
				"MediaSources": []any{
					map[string]any{
						"Id": openListSourceID, "Name": "OpenList", "Protocol": "Http", "Container": "mkv",
						"Path":            upstreamBase + streamPath,
						"DirectStreamUrl": streamPath,
					},
					map[string]any{
						"Id": "unmappable", "Name": "unmappable", "Protocol": "Http", "Container": "mkv",
						"Path":            "https://foreign.invalid/@emby/Videos/" + openListItemID + "/stream.mkv?api_key=" + openListMediaToken,
						"DirectStreamUrl": "/@emby/Videos/" + openListItemID + "/stream.mkv?Static=true&MediaSourceId=unmappable&api_key=" + openListMediaToken,
					},
				},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/@emby/Videos/"+openListItemID+"/stream"):
			streamHits.Add(1)
			if got := r.URL.Query().Get("api_key"); got != openListMediaToken {
				t.Errorf("upstream stream request lost its own api_key: %q", got)
			}
			// OpenList answers its stream route with a 302 to a signed direct
			// link on the same origin; this proxy follows it internally and must
			// never relay that Location to the client.
			http.Redirect(w, r, "/d/Videos/"+openListItemID+"/stream.mkv?sign=eio-synthetic-signature", http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/d/Videos/"+openListItemID+"/stream.mkv":
			streamHits.Add(1)
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Length", "9")
			_, _ = io.WriteString(w, "OPENLIST!")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	upstreamBase = upstream.URL

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL+"/@emby"), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		item := app.IDStore.GetOrCreateVirtualID(openListItemID, app.Upstream.Clients()[0].ID)

		response := doJSONRequest(t, handler, http.MethodGet, "/Items/"+item+"/PlaybackInfo", nil, token)
		if response.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo status=%d body=%s", response.Code, response.Body.String())
		}
		body := response.Body.String()
		for _, secret := range []string{openListMediaToken, upstream.URL, "@emby"} {
			if strings.Contains(body, secret) {
				t.Fatalf("PlaybackInfo leaked %q: %s", secret, body)
			}
		}
		if location := response.Header().Get("Location"); location != "" {
			t.Fatalf("PlaybackInfo set a Location: %q", location)
		}
		for name, values := range response.Header() {
			for _, value := range values {
				if strings.Contains(value, openListMediaToken) {
					t.Fatalf("PlaybackInfo header %s leaked the upstream token: %q", name, value)
				}
			}
		}

		var payload struct {
			MediaSources []map[string]any `json:"MediaSources"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode PlaybackInfo: %v", err)
		}
		if len(payload.MediaSources) != 2 {
			t.Fatalf("MediaSources=%d, want 2", len(payload.MediaSources))
		}
		mapped := payload.MediaSources[0]
		pathRaw, _ := mapped["Path"].(string)
		if !isLocalPlaybackURL(pathRaw, item) {
			t.Fatalf("HTTP Path was not mapped to a local EIO resource URL: %q", pathRaw)
		}
		directRaw, _ := mapped["DirectStreamUrl"].(string)
		if !isLocalPlaybackURL(directRaw, item) {
			t.Fatalf("DirectStreamUrl was not mapped to a local EIO resource URL: %q", directRaw)
		}
		if payload.MediaSources[1]["Path"] != nil {
			t.Fatalf("unmappable HTTP Path survived: %q", payload.MediaSources[1]["Path"])
		}

		// The mapped Path must still stream: proving the fix maps a safe
		// address instead of deleting the field. The upstream's own 302 to its
		// signed direct link is followed inside this proxy, so neither the token
		// nor an upstream Location reaches the client.
		fetched := doJSONRequest(t, handler, http.MethodGet, pathRaw, nil, "")
		if fetched.Code != http.StatusOK || fetched.Body.String() != "OPENLIST!" {
			t.Fatalf("mapped Path stream status=%d body=%q", fetched.Code, fetched.Body.String())
		}
		if location := fetched.Header().Get("Location"); location != "" {
			t.Fatalf("mapped stream relayed a Location: %q", location)
		}
		for name, values := range fetched.Header() {
			for _, value := range values {
				if strings.Contains(value, openListMediaToken) || strings.Contains(value, "@emby") {
					t.Fatalf("mapped stream header %s leaked the upstream target: %q", name, value)
				}
			}
		}
		if body := fetched.Body.String(); strings.Contains(body, openListMediaToken) || strings.Contains(body, upstream.URL) {
			t.Fatalf("mapped stream leaked the upstream target: %q", body)
		}
		if got := streamHits.Load(); got < 2 {
			t.Fatalf("mapped Path did not reach both the upstream stream route and its redirect target: hits=%d", got)
		}

		// Strict negotiation keeps its existing contract: commitPlaybackNegotiation
		// removes the HTTP Path outright, so no upstream address or credential can
		// survive there either. An admin request keeps privacyPlaybackMediaSources
		// pass-through, so this proves the commit phase itself, not that filter.
		strict := doJSONRequest(t, handler, http.MethodGet, "/eio/playback/v1/Items/"+item+"/PlaybackInfo", nil, token)
		if strict.Code != http.StatusOK {
			t.Fatalf("strict PlaybackInfo status=%d body=%s", strict.Code, strict.Body.String())
		}
		strictBody := strict.Body.String()
		for _, secret := range []string{openListMediaToken, upstream.URL, "@emby"} {
			if strings.Contains(strictBody, secret) {
				t.Fatalf("strict PlaybackInfo leaked %q: %s", secret, strictBody)
			}
		}
		if strings.Contains(strictBody, `"Path"`) {
			t.Fatalf("strict PlaybackInfo kept an HTTP Path: %s", strictBody)
		}
		var strictPayload struct {
			MediaSources []map[string]any `json:"MediaSources"`
		}
		if err := json.Unmarshal(strict.Body.Bytes(), &strictPayload); err != nil {
			t.Fatalf("decode strict PlaybackInfo: %v", err)
		}
		if len(strictPayload.MediaSources) != 2 {
			t.Fatalf("strict MediaSources=%d, want 2", len(strictPayload.MediaSources))
		}
		for _, source := range strictPayload.MediaSources {
			direct, _ := source["DirectStreamUrl"].(string)
			if !strings.HasPrefix(direct, "/eio/playback/v1/") {
				t.Fatalf("strict DirectStreamUrl was not attempt-bound: %q", direct)
			}
		}
	})
}
