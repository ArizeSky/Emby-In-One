package backend

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// These tests cover the client-URL decision entry and the response exits that
// now use it. They run the real App.Handler() against fake upstreams/httptest
// CDNs and check the client response, the headers and the log buffer for a
// synthetic shared credential; no real upstream is contacted.

// assertNoSensitiveLeak fails when any of the secrets appear in the response
// body, a response header or a log line. The secrets are synthetic sentinels.
func assertNoSensitiveLeak(t *testing.T, rr *httptest.ResponseRecorder, app *App, secrets ...string) {
	t.Helper()
	for name, values := range rr.Header() {
		for _, value := range values {
			for _, secret := range secrets {
				if secret != "" && strings.Contains(value, secret) {
					t.Fatalf("response header %s leaked %q: %q", name, secret, value)
				}
			}
		}
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(rr.Body.String(), secret) {
			t.Fatalf("response body leaked %q: %s", secret, rr.Body.String())
		}
	}
	if app == nil || app.Logger == nil {
		return
	}
	for _, entry := range app.Logger.Entries(0) {
		for _, secret := range secrets {
			if secret != "" && strings.Contains(entry.Message, secret) {
				t.Fatalf("log line leaked %q: %s", secret, entry.Message)
			}
		}
	}
}

// findLogContaining returns the log messages that contain want. Tests use it for
// the new accounting lines, which are stable key=value formats.
func findLogContaining(app *App, want string) []string {
	if app == nil || app.Logger == nil {
		return nil
	}
	matches := []string{}
	for _, entry := range app.Logger.Entries(0) {
		if strings.Contains(entry.Message, want) {
			matches = append(matches, entry.Message)
		}
	}
	return matches
}

func mustParseClientResourceURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed := parseClientResourceTarget(raw)
	if parsed == nil {
		t.Fatalf("parse client resource target %q", raw)
	}
	return parsed
}

// TestClientResourceDecisionProtectsSharedCredentials drives the decision entry
// directly: an upstream origin must never be emitted, an external target only
// with its own proven signature, and a credential this proxy knows to be private
// always forces the server-side follow or an explicit failure.
func TestClientResourceDecisionProtectsSharedCredentials(t *testing.T) {
	client := hopCustomClient(t, "http://upstream.invalid:8096", true)
	const cdnBase = "http://cdn.invalid"
	const privateToken = "eio-shared-upstream-credential"
	privateValues := []string{privateToken}
	trustedTarget := mustParseClientResourceURL(t, "http://upstream.invalid:8096/Videos/item/stream.mp4?api_key="+privateToken)
	localRoute := "/Videos/virtual/eio-resource/handle.mp4"

	check := func(t *testing.T, decision clientResourceDecision, outcome clientResourceOutcome, reason clientResourceReason) {
		t.Helper()
		if decision.Outcome != outcome || decision.Reason != reason {
			t.Fatalf("decision = %s/%s, want %s/%s", decision.Outcome, decision.Reason, outcome, reason)
		}
	}

	t.Run("trusted-origin-mints-controlled-route", func(t *testing.T) {
		decision := decideClientResource(clientResourceRequest{
			Purpose:       clientResourceForMediaRedirect,
			Client:        client,
			Authorized:    true,
			Target:        trustedTarget,
			PrivateValues: privateValues,
			MintLocalMedia: func() (string, bool) {
				return localRoute, true
			},
		})
		check(t, decision, clientResourceLocalMedia, clientResourceReasonLocalMediaMinted)
		if decision.URL != localRoute {
			t.Fatalf("URL = %q, want the minted local route", decision.URL)
		}
	})

	t.Run("trusted-origin-capacity-failure-is-explicit", func(t *testing.T) {
		decision := decideClientResource(clientResourceRequest{
			Purpose:    clientResourceForMediaRedirect,
			Client:     client,
			Authorized: true,
			Target:     trustedTarget,
			MintLocalMedia: func() (string, bool) {
				return "", false
			},
		})
		check(t, decision, clientResourceUnavailable, clientResourceReasonLocalMediaCapacity)
	})

	t.Run("trusted-origin-follows-server-side", func(t *testing.T) {
		decision := decideClientResource(clientResourceRequest{
			Purpose:           clientResourceForMediaRedirect,
			Client:            client,
			Authorized:        true,
			Target:            trustedTarget,
			AllowServerFollow: true,
		})
		check(t, decision, clientResourceServerFollow, clientResourceReasonUpstreamOriginFollow)
		if decision.URL != trustedTarget.String() {
			t.Fatalf("follow URL = %q", decision.URL)
		}
	})

	t.Run("trusted-origin-without-follow-fails", func(t *testing.T) {
		decision := decideClientResource(clientResourceRequest{
			Purpose:    clientResourceForMediaRedirect,
			Client:     client,
			Authorized: true,
			Target:     trustedTarget,
		})
		check(t, decision, clientResourceUnavailable, clientResourceReasonLocalMediaRequired)
	})

	t.Run("resource-dto-requires-a-local-route", func(t *testing.T) {
		decision := decideClientResource(clientResourceRequest{
			Purpose:           clientResourceForResourceDTO,
			Client:            client,
			Authorized:        true,
			Target:            trustedTarget,
			CanMintLocalMedia: true,
		})
		check(t, decision, clientResourceLocalMedia, clientResourceReasonLocalMediaMinted)
		if decision.URL != "" {
			t.Fatalf("deferred mint must not carry a URL, got %q", decision.URL)
		}
	})

	t.Run("public-profile-rejects-private-origin", func(t *testing.T) {
		decision := decideClientResource(clientResourceRequest{
			Purpose:    clientResourceForPublicProfile,
			Client:     client,
			Authorized: true,
			Target:     trustedTarget,
		})
		check(t, decision, clientResourceUnavailable, clientResourceReasonPublicOrigin)
	})

	provenExternal := func(raw string) clientResourceRequest {
		target := mustParseClientResourceURL(t, raw)
		return clientResourceRequest{
			Purpose:       clientResourceForMediaRedirect,
			Client:        client,
			Authorized:    true,
			Target:        target,
			Provenance:    newResourceQueryProvenance(resourceQueryProvenanceRedirect, target.String()),
			PrivateValues: privateValues,
		}
	}

	t.Run("proven-external-signature-bytes-are-preserved", func(t *testing.T) {
		raw := cdnBase + "/film.mkv?sig=eio%2fsynthetic&expires=1&part=2"
		req := provenExternal(raw)
		req.AllowServerFollow = true
		decision := decideClientResource(req)
		check(t, decision, clientResourceExactURL, clientResourceReasonExactTarget)
		if decision.URL != raw {
			t.Fatalf("URL = %q, want the issued bytes %q", decision.URL, raw)
		}
	})

	t.Run("shared-credential-in-external-target-forces-follow", func(t *testing.T) {
		raw := cdnBase + "/film.mkv?api_key=" + privateToken
		req := provenExternal(raw)
		req.AllowServerFollow = true
		decision := decideClientResource(req)
		check(t, decision, clientResourceServerFollow, clientResourceReasonSharedCredential)
		if decision.URL != raw {
			t.Fatalf("follow URL = %q", decision.URL)
		}
	})

	t.Run("shared-credential-without-follow-fails", func(t *testing.T) {
		decision := decideClientResource(provenExternal(cdnBase + "/film.mkv?api_key=" + privateToken))
		check(t, decision, clientResourceUnavailable, clientResourceReasonSharedCredential)
	})

	t.Run("delegated-upstream-credential-forces-follow", func(t *testing.T) {
		raw := cdnBase + "/film.mkv?api_key=" + privateToken
		target := mustParseClientResourceURL(t, raw)
		provenance := newResourceQueryProvenance(resourceQueryProvenanceRedirect, target.String())
		provenance.delegated = privateToken
		decision := decideClientResource(clientResourceRequest{
			Purpose:           clientResourceForMediaRedirect,
			Client:            client,
			Authorized:        true,
			Target:            target,
			Provenance:        provenance,
			PrivateValues:     privateValues,
			AllowServerFollow: true,
		})
		check(t, decision, clientResourceServerFollow, clientResourceReasonSharedCredential)
	})

	t.Run("unproven-external-target-follows-or-fails", func(t *testing.T) {
		raw := cdnBase + "/film.mkv?sig=unknown"
		decision := decideClientResource(clientResourceRequest{
			Purpose:           clientResourceForMediaRedirect,
			Client:            client,
			Authorized:        true,
			Target:            mustParseClientResourceURL(t, raw),
			AllowServerFollow: true,
		})
		check(t, decision, clientResourceServerFollow, clientResourceReasonUnprovenTarget)
		decision = decideClientResource(clientResourceRequest{
			Purpose:    clientResourceForMediaRedirect,
			Client:     client,
			Authorized: true,
			Target:     mustParseClientResourceURL(t, raw),
		})
		check(t, decision, clientResourceUnavailable, clientResourceReasonUnprovenTarget)
	})

	t.Run("resource-dto-rejects-external-target", func(t *testing.T) {
		raw := cdnBase + "/film.mkv?sig=proven"
		target := mustParseClientResourceURL(t, raw)
		decision := decideClientResource(clientResourceRequest{
			Purpose:    clientResourceForResourceDTO,
			Client:     client,
			Authorized: true,
			Target:     target,
			Provenance: newResourceQueryProvenance(resourceQueryProvenanceRedirect, target.String()),
		})
		check(t, decision, clientResourceUnavailable, clientResourceReasonUnprovenTarget)
	})

	t.Run("public-profile-external-link-is-display-only", func(t *testing.T) {
		raw := "https://www.themoviedb.org/movie/1?language=zh"
		decision := decideClientResource(clientResourceRequest{
			Purpose:    clientResourceForPublicProfile,
			Client:     client,
			Authorized: true,
			Target:     mustParseClientResourceURL(t, raw),
		})
		check(t, decision, clientResourceExactURL, clientResourceReasonExactTarget)
		if decision.URL != raw {
			t.Fatalf("URL = %q, want %q", decision.URL, raw)
		}
		credentialed := decideClientResource(clientResourceRequest{
			Purpose:    clientResourceForPublicProfile,
			Client:     client,
			Authorized: true,
			Target:     mustParseClientResourceURL(t, cdnBase+"/film.mkv?api_key=anything"),
		})
		check(t, credentialed, clientResourceUnavailable, clientResourceReasonPublicCredential)
	})

	t.Run("proxy-bounce-is-refused", func(t *testing.T) {
		decision := decideClientResource(clientResourceRequest{
			Purpose:    clientResourceForMediaRedirect,
			Client:     client,
			Authorized: true,
			ProxyHost:  "proxy.test:8096",
			Target:     mustParseClientResourceURL(t, "http://proxy.test:8096/Videos/item/stream.mp4"),
		})
		check(t, decision, clientResourceUnavailable, clientResourceReasonProxyLoop)
	})

	t.Run("unsupported-and-unresolved-targets-fail", func(t *testing.T) {
		for _, target := range []*url.URL{
			{Scheme: "ftp", Host: "cdn.invalid", Path: "/film.mkv"},
			{Scheme: "http", Host: "cdn.invalid", User: url.User("u"), Path: "/film.mkv"},
		} {
			decision := decideClientResource(clientResourceRequest{
				Purpose:    clientResourceForMediaRedirect,
				Client:     client,
				Authorized: true,
				Target:     target,
			})
			check(t, decision, clientResourceUnavailable, clientResourceReasonUnsupportedTarget)
		}
		check(t, decideClientResource(clientResourceRequest{
			Purpose: clientResourceForMediaRedirect, Client: client, Authorized: true,
		}), clientResourceUnavailable, clientResourceReasonUnresolvedTarget)
	})

	t.Run("unauthorized-or-unbound-source-fails", func(t *testing.T) {
		check(t, decideClientResource(clientResourceRequest{
			Purpose: clientResourceForMediaRedirect, Client: client, Target: trustedTarget,
		}), clientResourceUnavailable, clientResourceReasonNotAuthorized)
		check(t, decideClientResource(clientResourceRequest{
			Purpose: clientResourceForMediaRedirect, Authorized: true, Target: trustedTarget,
		}), clientResourceUnavailable, clientResourceReasonSourceUnbound)
	})
}

// TestStreamRedirectDelegatedCredentialIsRelayedNotExposed pins the "无法证明时用
// 已获准的服务端跟随" rule: an external Location that still carries the shared
// upstream account credential is fetched by the proxy (the client never receives
// the Location), while an upstream-issued signature keeps working on the CDN hop.
func TestStreamRedirectDelegatedCredentialIsRelayedNotExposed(t *testing.T) {
	const upstreamToken = "eio-media-upstream-token-sentinel"
	var cdnHits atomic.Int32
	var cdnQuery atomic.Value
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		cdnQuery.Store(r.URL.RawQuery)
		w.Header().Set("Content-Type", "video/x-matroska")
		_, _ = io.WriteString(w, "cdn-delegated-bytes")
	}))
	defer cdn.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": upstreamToken, "User": map[string]any{"Id": "up-user"}})
		case strings.HasPrefix(r.URL.Path, "/Videos/"):
			w.Header().Set("Location", cdn.URL+"/film.mkv?api_key="+upstreamToken)
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, strmProxyConfig(upstream.URL, true), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualEpisode := app.IDStore.GetOrCreateVirtualID("episode-a", app.Upstream.Clients()[0].ID)
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Videos/"+virtualEpisode+"/stream.mkv?api_key="+token, nil, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want the internally relayed 200; body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Body.String(); got != "cdn-delegated-bytes" {
			t.Fatalf("body = %q, want the relayed CDN bytes", got)
		}
		if location := rr.Header().Get("Location"); location != "" {
			t.Fatalf("a Location carrying the shared credential reached the client: %q", location)
		}
		if n := cdnHits.Load(); n != 1 {
			t.Fatalf("CDN saw %d hit(s), want the proxy's own single follow", n)
		}
		if got, _ := cdnQuery.Load().(string); got != "api_key="+upstreamToken {
			t.Fatalf("the CDN hop lost its delegated credential: %q", got)
		}
		assertNoSensitiveLeak(t, rr, app, upstreamToken)
	})
}

// TestStreamRedirectProvenTargetKeepsSignatureBytes covers the handoff rule for a
// proven external target: the original URI bytes (including an encoded signature)
// are preserved exactly, no upstream redirect HTML is relayed and the proxy does
// not fetch the CDN on the player's behalf.
func TestStreamRedirectProvenTargetKeepsSignatureBytes(t *testing.T) {
	const upstreamToken = "eio-exact-redirect-upstream-token"
	const rawSignature = "sig=eio%2fsynthetic-signature&expires=1&part=2"
	var cdnHits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		w.Header().Set("Content-Type", "video/x-matroska")
		_, _ = io.WriteString(w, "cdn-exact-bytes")
	}))
	defer cdn.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": upstreamToken, "User": map[string]any{"Id": "up-user"}})
		case strings.HasPrefix(r.URL.Path, "/Videos/"):
			w.Header().Set("Location", cdn.URL+"/film.mkv?"+rawSignature)
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, strmProxyConfig(upstream.URL, true), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualEpisode := app.IDStore.GetOrCreateVirtualID("episode-a", app.Upstream.Clients()[0].ID)
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Videos/"+virtualEpisode+"/stream.mkv?api_key="+token, nil, "")
		if rr.Code != http.StatusFound {
			t.Fatalf("status = %d, want the upstream's 302; body=%s", rr.Code, rr.Body.String())
		}
		want := cdn.URL + "/film.mkv?" + rawSignature
		if got := rr.Header().Get("Location"); got != want {
			t.Fatalf("Location = %q, want the exact issued bytes %q", got, want)
		}
		if n := rr.Body.Len(); n != 0 {
			t.Fatalf("the upstream redirect HTML body was relayed (%d bytes)", n)
		}
		if n := cdnHits.Load(); n != 0 {
			t.Fatalf("proxy fetched the CDN %d time(s); the player alone must", n)
		}
		if lines := findLogContaining(app, "outcome=exact-url"); len(lines) == 0 {
			t.Fatal("the exact client redirect decision was not recorded")
		}
		assertNoSensitiveLeak(t, rr, app, upstreamToken)
	})
}

// TestParentalRestrictedStreamRedirectStaysControlled drives the restricted-user
// contract through the real Handler: even when the upstream answers with an
// external Location, a parental-restricted client only receives the relayed
// bytes, never the upstream/CDN URL.
func TestParentalRestrictedStreamRedirectStaysControlled(t *testing.T) {
	const upstreamToken = "eio-parental-upstream-token-sentinel"
	var cdnHits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		w.Header().Set("Content-Type", "video/x-matroska")
		_, _ = io.WriteString(w, "parental-cdn-bytes")
	}))
	defer cdn.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": upstreamToken, "User": map[string]any{"Id": "up-user"}})
		case strings.HasSuffix(r.URL.Path, "/Items/film"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "film", "Name": "Restricted film", "Type": "Movie", "OfficialRating": "G",
			})
		case strings.HasPrefix(r.URL.Path, "/Videos/"):
			w.Header().Set("Location", cdn.URL+"/film.mkv?sig=parental")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	// directRedirect makes net/http return the 3xx to the handler instead of
	// following it transparently, so the restricted-user manual follow is the
	// path under test.
	config := strings.Replace(strmProxyConfig(upstream.URL, true), `mode: "proxy"`, `mode: "redirect"`, 1)
	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		_, childToken := review23User(t, app)
		virtualFilm := app.IDStore.GetOrCreateVirtualID("film", app.Upstream.Clients()[0].ID)
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Videos/"+virtualFilm+"/stream.mkv", nil, childToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("restricted stream status = %d, want the relayed 200; body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Body.String(); got != "parental-cdn-bytes" {
			t.Fatalf("body = %q, want the relayed CDN bytes", got)
		}
		if location := rr.Header().Get("Location"); location != "" {
			t.Fatalf("restricted client received a Location: %q", location)
		}
		if n := cdnHits.Load(); n != 1 {
			t.Fatalf("CDN saw %d hit(s), want the proxy's own single follow", n)
		}
		assertNoSensitiveLeak(t, rr, app, upstreamToken)
	})
}

// TestStreamResourceUnresolvedRedirectFailsClosed covers the controlled-resource
// exit: fetchResourceFollowingRedirects already tried the approved server-side
// follow, so a still-unresolved redirect is an explicit 502 — the upstream
// Location or its HTML body is never relayed from a resource route.
func TestStreamResourceUnresolvedRedirectFailsClosed(t *testing.T) {
	const upstreamToken = "eio-resource-upstream-token-sentinel"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": upstreamToken, "User": map[string]any{"Id": "up-user"}})
		case r.URL.Path == "/Videos/item/stream.mkv":
			// An unparsable Location keeps the response a redirect: the proxy must
			// fail closed instead of forwarding it.
			w.Header().Set("Location", "http://[::1")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/Videos/item/good.mkv":
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Length", "10")
			_, _ = io.WriteString(w, "good-bytes")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.Clients()[0]
		virtualItem := app.IDStore.GetOrCreateVirtualID("item", client.ID)
		register := func(upstreamURL string) string {
			provenance := newResourceQueryProvenance(resourceQueryProvenancePlaybackInfo, upstreamURL, upstreamToken)
			ids, ok := app.StreamResources.registerAll([]streamResourceEntry{{
				UserID:        app.Auth.ProxyUserID(),
				VirtualItemID: virtualItem,
				ServerID:      client.ID,
				OriginalID:    "item",
				ResourceURL:   upstreamURL,
				Provenance:    provenance,
			}})
			if !ok || len(ids) == 0 {
				t.Fatal("register stream resource")
			}
			return "/Videos/" + virtualItem + "/eio-resource/" + ids[0]
		}

		broken := doJSONRequest(t, handler, http.MethodGet, register(upstream.URL+"/Videos/item/stream.mkv"), nil, token)
		if broken.Code != http.StatusBadGateway {
			t.Fatalf("unresolved redirect status = %d, want 502; body=%s", broken.Code, broken.Body.String())
		}
		if location := broken.Header().Get("Location"); location != "" {
			t.Fatalf("unresolved redirect Location reached the client: %q", location)
		}
		assertNoSensitiveLeak(t, broken, app, upstreamToken)

		good := doJSONRequest(t, handler, http.MethodGet, register(upstream.URL+"/Videos/item/good.mkv"), nil, token)
		if good.Code != http.StatusOK || good.Body.String() != "good-bytes" {
			t.Fatalf("resource relay status=%d body=%q", good.Code, good.Body.String())
		}
		if lines := findLogContaining(app, "exit=stream-resource"); len(lines) == 0 {
			t.Fatal("the resource copy accounting line was not recorded")
		}
		assertNoSensitiveLeak(t, good, app, upstreamToken)
	})
}

// TestMediaCopyExitStatusesAndAccounting drives the native stream exit through
// HEAD, full GET, a real Range segment and a 416, and checks the per-request copy
// accounting line stays free of the shared credential.
func TestMediaCopyExitStatusesAndAccounting(t *testing.T) {
	const upstreamToken = "eio-status-upstream-token-sentinel"
	const media = "0123456789"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": upstreamToken, "User": map[string]any{"Id": "up-user"}})
		case r.URL.Path == "/Videos/item-a/stream.mp4":
			if got := r.URL.Query().Get("api_key"); got != upstreamToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(media)))
			if r.Method == http.MethodHead {
				return
			}
			switch rangeHeader := r.Header.Get("Range"); {
			case rangeHeader == "bytes=2-4":
				w.Header().Set("Content-Length", "3")
				w.Header().Set("Content-Range", "bytes 2-4/10")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, media[2:5])
			case strings.HasPrefix(rangeHeader, "bytes=20-"):
				w.Header().Set("Content-Length", "0")
				w.Header().Set("Content-Range", "bytes */10")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			default:
				_, _ = io.WriteString(w, media)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)
		streamPath := "/Videos/" + virtualItem + "/stream.mp4?api_key=" + token

		full := doJSONRequest(t, handler, http.MethodGet, streamPath, nil, "")
		if full.Code != http.StatusOK || full.Body.String() != media {
			t.Fatalf("full GET status=%d body=%q", full.Code, full.Body.String())
		}

		headReq := httptest.NewRequest(http.MethodHead, streamPath, nil)
		head := httptest.NewRecorder()
		handler.ServeHTTP(head, headReq)
		if head.Code != http.StatusOK || head.Body.Len() != 0 {
			t.Fatalf("HEAD status=%d body=%d bytes", head.Code, head.Body.Len())
		}
		if got := head.Header().Get("Accept-Ranges"); got != "bytes" {
			t.Fatalf("HEAD lost the range header: %q", got)
		}

		rangeReq := httptest.NewRequest(http.MethodGet, streamPath, nil)
		rangeReq.Header.Set("Range", "bytes=2-4")
		ranged := httptest.NewRecorder()
		handler.ServeHTTP(ranged, rangeReq)
		if ranged.Code != http.StatusPartialContent || ranged.Body.String() != "234" {
			t.Fatalf("range GET status=%d body=%q", ranged.Code, ranged.Body.String())
		}

		missReq := httptest.NewRequest(http.MethodGet, streamPath, nil)
		missReq.Header.Set("Range", "bytes=20-")
		miss := httptest.NewRecorder()
		handler.ServeHTTP(miss, missReq)
		if miss.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("range miss status=%d, want 416; body=%s", miss.Code, miss.Body.String())
		}

		for _, want := range []string{"outcome=complete", "exit=stream"} {
			if len(findLogContaining(app, want)) == 0 {
				t.Fatalf("no copy accounting line contained %q", want)
			}
		}
		for _, rr := range []*httptest.ResponseRecorder{full, head, ranged, miss} {
			assertNoSensitiveLeak(t, rr, app, upstreamToken)
		}
	})
}
