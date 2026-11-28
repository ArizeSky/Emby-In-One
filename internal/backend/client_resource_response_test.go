package backend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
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
			ResourceURI:   raw,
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

	t.Run("signed-external-target-needs-preserved-bytes", func(t *testing.T) {
		// A signed target whose exact issued bytes the caller cannot hand back
		// (no ResourceURI) is not delivery evidence: follow it or fail, never
		// emit a re-serialized URL whose signature would no longer verify.
		raw := cdnBase + "/film.mkv?sig=orphan&expires=1"
		req := provenExternal(raw)
		req.ResourceURI = ""
		req.AllowServerFollow = true
		decision := decideClientResource(req)
		check(t, decision, clientResourceServerFollow, clientResourceReasonUnprovenSignature)
		req.AllowServerFollow = false
		decision = decideClientResource(req)
		check(t, decision, clientResourceUnavailable, clientResourceReasonUnprovenSignature)
	})

	t.Run("unsigned-external-target-needs-registered-authority", func(t *testing.T) {
		// Without a query signature, only an authoritative resource registration
		// (PlaybackInfo/manifest/minted resource) may authorize delivery; a hop
		// derived while resolving a redirect is not such evidence.
		raw := cdnBase + "/film.mkv?part=2"
		req := provenExternal(raw)
		req.AllowServerFollow = true
		check(t, decideClientResource(req), clientResourceServerFollow, clientResourceReasonUnsignedTarget)

		registered := req
		registered.Provenance = newResourceQueryProvenance(resourceQueryProvenancePlaybackInfo, raw)
		decision := decideClientResource(registered)
		check(t, decision, clientResourceExactURL, clientResourceReasonExactTarget)
		if decision.URL != raw {
			t.Fatalf("registered unsigned target URL = %q, want the issued bytes %q", decision.URL, raw)
		}
		registered.AllowServerFollow = false
		check(t, decideClientResource(registered), clientResourceExactURL, clientResourceReasonExactTarget)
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

// --- C1 regressions ---------------------------------------------------------

// mediaFieldFixtureDTO is the child-DTO shape the attachment/Intros exits hand
// out: it carries every upstream media address this proxy must adjudicate, with a
// synthetic sentinel embedded in the query so a leak is unambiguous.
func mediaFieldFixtureDTO(upstreamOrigin, sentinel string) map[string]any {
	return map[string]any{
		"Id":              "sf-1",
		"Name":            "Feature One",
		"Type":            "Video",
		"Container":       "mkv",
		"UserData":        map[string]any{"Played": false},
		"Path":            "/media/library/secret-file.mkv",
		"DirectStreamUrl": "/Videos/sf-1/stream.mkv?Static=true&api_key=" + sentinel,
		"TranscodingUrl":  upstreamOrigin + "/Videos/sf-1/master.m3u8?api_key=" + sentinel,
		"MediaSources": []any{map[string]any{
			"Id":              "ms-1",
			"Path":            "/media/library/secret-file.mkv",
			"DirectStreamUrl": "/Videos/sf-1/stream.mkv?MediaSourceId=ms-1&api_key=" + sentinel,
			"TranscodingUrl":  "https://cdn.invalid/Videos/sf-1/master.m3u8?api_key=" + sentinel,
			"MediaStreams": []any{map[string]any{
				"Type":        "Subtitle",
				"Codec":       "ass",
				"DeliveryUrl": "/Videos/sf-1/ms-1/Subtitles/1/0/Stream.ass?api_key=" + sentinel,
			}},
		}},
	}
}

// TestClientItemMediaFieldsAdjudicatedAcrossPlaybackModes drives the DTO-level
// controlled exit in the normal, strict and handoff request shapes: every
// upstream media address is removed after adjudication, non-media fields stay,
// and neither the response DTO nor a log line carries the sentinel credential.
func TestClientItemMediaFieldsAdjudicatedAcrossPlaybackModes(t *testing.T) {
	const sentinel = "eio-item-media-field-sentinel"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "upstream-field-token", "User": map[string]any{"Id": "up-user"}})
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		_ = handler
		client := app.Upstream.Clients()[0]
		playback := &playbackIdentityBinding{}
		modes := []struct {
			name   string
			reqCtx *RequestContext
		}{
			{"normal", &RequestContext{ProxyUser: &tokenInfo{Role: "user", UserID: "viewer"}, ProxyToken: "local-session-token"}},
			{"strict", &RequestContext{ProxyUser: &tokenInfo{Role: "user", UserID: "viewer"}, ProxyToken: "local-session-token", Playback: playback}},
			{"handoff", &RequestContext{ProxyUser: &tokenInfo{Role: "user", UserID: "viewer"}, ProxyToken: "local-session-token", Playback: playback, PlaybackCredential: "playback-capability"}},
		}
		for _, mode := range modes {
			t.Run(mode.name, func(t *testing.T) {
				dto := mediaFieldFixtureDTO(upstream.URL, sentinel)
				req := httptest.NewRequest(http.MethodGet, "/Items/sf-1", nil)
				req = req.WithContext(context.WithValue(req.Context(), requestContextKey{}, mode.reqCtx))
				decisions := app.sanitizeClientItemMediaFields(req, client, []map[string]any{dto})
				if len(decisions) != 7 {
					t.Fatalf("adjudicated %d fields, want all 7 known media addresses", len(decisions))
				}
				for _, decision := range decisions {
					if decision.Outcome == clientResourceExactURL {
						t.Fatalf("an upstream media address was approved for client delivery: %s/%s", decision.Outcome, decision.Reason)
					}
				}
				for _, key := range []string{"Path", "DirectStreamUrl", "TranscodingUrl"} {
					if _, exists := dto[key]; exists {
						t.Fatalf("top-level media field %s survived adjudication: %#v", key, dto[key])
					}
				}
				sources := dto["MediaSources"].([]any)
				source := sources[0].(map[string]any)
				for _, key := range []string{"Path", "DirectStreamUrl", "TranscodingUrl"} {
					if _, exists := source[key]; exists {
						t.Fatalf("MediaSource field %s survived adjudication: %#v", key, source[key])
					}
				}
				stream := source["MediaStreams"].([]any)[0].(map[string]any)
				if _, exists := stream["DeliveryUrl"]; exists {
					t.Fatalf("MediaStream DeliveryUrl survived adjudication: %#v", stream["DeliveryUrl"])
				}
				if stream["Codec"] != "ass" || source["Id"] != "ms-1" || dto["Id"] != "sf-1" {
					t.Fatalf("non-media fields were changed by the media-field exit: %#v", dto)
				}
				if dto["UserData"] == nil {
					t.Fatal("local UserData was dropped together with the media fields")
				}
				raw, err := json.Marshal(dto)
				if err != nil {
					t.Fatalf("marshal sanitized DTO: %v", err)
				}
				for _, leaked := range []string{sentinel, "/media/library", "api_key"} {
					if strings.Contains(string(raw), leaked) {
						t.Fatalf("sanitized DTO leaked %q: %s", leaked, raw)
					}
				}
				for _, entry := range app.Logger.Entries(0) {
					for _, leaked := range []string{sentinel, "/media/library", "cdn.invalid"} {
						if strings.Contains(entry.Message, leaked) {
							t.Fatalf("media-field decision log leaked %q: %s", leaked, entry.Message)
						}
					}
				}
			})
		}
	})
}

// TestPublicProfileLinkPolicy covers the public-profile classification: only a
// clean http(s) link on a non-private origin is emitted, with its original bytes,
// and the DTO loses the field entirely when nothing survives.
func TestPublicProfileLinkPolicy(t *testing.T) {
	client := hopCustomClient(t, "http://upstream.invalid:8096", false)
	app := &App{}
	req := httptest.NewRequest(http.MethodGet, "http://proxy.test:8096/Items/person-1", nil)
	dto := map[string]any{"ExternalUrls": []any{
		map[string]any{"Name": "TMDB", "Url": "https://www.themoviedb.org/movie/1?language=zh"},
		map[string]any{"Name": "Encoded", "Url": "https://www.imdb.com/name/nm1/?ref_=fn_al%2Fnm&language=zh"},
		map[string]any{"Name": "Private origin", "Url": "http://upstream.invalid:8096/Images/1"},
		map[string]any{"Name": "Private address", "Url": "http://127.0.0.1:8096/Items/x"},
		map[string]any{"Name": "Credential", "Url": "https://cdn.invalid/x?api_key=public-profile-sentinel"},
		map[string]any{"Name": "Userinfo", "Url": "https://user:pw@www.imdb.com/x"},
		map[string]any{"Name": "Relative", "Url": "/Videos/x"},
		map[string]any{"Name": "NonHTTP", "Url": "ftp://www.imdb.com/x"},
		map[string]any{"Name": "Bounce", "Url": "http://proxy.test:8096/Videos/x"},
	}}
	decisions := app.sanitizeClientPublicProfileLinks(req, client, dto)
	if len(decisions) != 9 {
		t.Fatalf("adjudicated %d profile links, want 9", len(decisions))
	}
	kept, _ := dto["ExternalUrls"].([]any)
	if len(kept) != 2 {
		t.Fatalf("kept %d profile links, want the 2 clean public ones: %#v", len(kept), dto["ExternalUrls"])
	}
	want := map[string]string{
		"TMDB":    "https://www.themoviedb.org/movie/1?language=zh",
		"Encoded": "https://www.imdb.com/name/nm1/?ref_=fn_al%2Fnm&language=zh",
	}
	for _, raw := range kept {
		link := raw.(map[string]any)
		name, _ := link["Name"].(string)
		url, _ := link["Url"].(string)
		if want[name] != url {
			t.Fatalf("profile link %q kept %q, want its exact issued bytes %q", name, url, want[name])
		}
	}
	// A DTO whose links all fail the policy loses the field instead of emitting a
	// partially sanitized URL.
	bad := map[string]any{"ExternalUrls": []any{
		map[string]any{"Name": "Credential", "Url": "https://cdn.invalid/x?api_key=sentinel"},
		map[string]any{"Name": "Private address", "Url": "http://127.0.0.1/x"},
	}}
	if got := app.sanitizeClientPublicProfileLinks(req, client, bad); len(got) != 2 {
		t.Fatalf("adjudicated %d rejected links, want 2 decisions", len(got))
	}
	if _, exists := bad["ExternalUrls"]; exists {
		t.Fatalf("a fully rejected ExternalUrls field was still emitted: %#v", bad["ExternalUrls"])
	}
}

// TestItemDetailSanitizesPublicProfileLinks exercises the production call point:
// the merged item-detail response passes the display-only ExternalUrls list
// through the public-profile decision before it reaches the client.
func TestItemDetailSanitizesPublicProfileLinks(t *testing.T) {
	const sentinel = "eio-profile-link-sentinel"
	const userinfo = "profile-user:profile-pw"
	var primaryURL string
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/user-a/Items/item-a":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "item-a", "Name": "Merged Item", "Type": "Movie",
				"ExternalUrls": []any{
					map[string]any{"Name": "TMDB", "Url": "https://www.themoviedb.org/movie/1?language=zh"},
					map[string]any{"Name": "Private", "Url": primaryURL + "/Images/1"},
					map[string]any{"Name": "Credential", "Url": "https://cdn.invalid/x?api_key=" + sentinel},
					map[string]any{"Name": "Userinfo", "Url": "https://" + userinfo + "@www.imdb.com/x"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	primaryURL = primary.URL
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/user-b/Items/item-b":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item-b", "Name": "Merged Item", "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	withTempAppConfig(t, twoUpstreamConfig(primary.URL, secondary.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)
		app.IDStore.AssociateAdditionalInstance(virtualItem, "item-b", app.Upstream.Clients()[1].ID)
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items/"+virtualItem, nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("merged detail status = %d, body=%s", rr.Code, rr.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal merged detail: %v", err)
		}
		links, _ := payload["ExternalUrls"].([]any)
		if len(links) != 1 {
			t.Fatalf("merged detail ExternalUrls = %#v, want only the clean public link", payload["ExternalUrls"])
		}
		link := links[0].(map[string]any)
		if link["Name"] != "TMDB" || link["Url"] != "https://www.themoviedb.org/movie/1?language=zh" {
			t.Fatalf("surviving profile link = %#v", link)
		}
		for _, leaked := range []string{sentinel, userinfo, primary.URL, "cdn.invalid"} {
			if strings.Contains(rr.Body.String(), leaked) {
				t.Fatalf("merged detail leaked %q: %s", leaked, rr.Body.String())
			}
		}
		assertNoSensitiveLeak(t, rr, app, sentinel, userinfo)
	})
}

// TestExternalMediaRedirectRequiresOwnSignature pins the independent evidence
// check for an external Location: signed target bytes are handed over exactly,
// while an unsigned target (or one whose signed bytes cannot be preserved) is
// followed server-side or fails explicitly.
func TestExternalMediaRedirectRequiresOwnSignature(t *testing.T) {
	const upstreamToken = "eio-external-redirect-upstream-token"
	const cdnBody = "cdn-external-bytes"
	var cdnHits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		w.Header().Set("Content-Type", "video/x-matroska")
		_, _ = io.WriteString(w, cdnBody)
	}))
	defer cdn.Close()
	var redirectTarget atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": upstreamToken, "User": map[string]any{"Id": "up-user"}})
		case strings.HasPrefix(r.URL.Path, "/Videos/"):
			w.Header().Set("Location", redirectTarget.Load().(string))
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cases := []struct {
		name         string
		location     func(cdnURL string) string
		follow       bool
		wantStatus   int
		wantBody     string
		wantLocation bool
		wantCDNHits  int32
	}{
		{
			name:         "signed-target-bytes-preserved",
			location:     func(cdnURL string) string { return cdnURL + "/film.mkv?sig=eio%2Fpart&expires=1&x=%20&part=2" },
			follow:       true,
			wantStatus:   http.StatusFound,
			wantLocation: true,
			wantCDNHits:  0,
		},
		{
			name:        "unsigned-target-followed-server-side",
			location:    func(cdnURL string) string { return cdnURL + "/film.mkv?part=2" },
			follow:      true,
			wantStatus:  http.StatusOK,
			wantBody:    cdnBody,
			wantCDNHits: 1,
		},
		{
			name:        "unsigned-target-with-follow-disabled-fails",
			location:    func(cdnURL string) string { return cdnURL + "/film.mkv?part=2" },
			follow:      false,
			wantStatus:  http.StatusBadGateway,
			wantCDNHits: 0,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			redirectTarget.Store(testCase.location(cdn.URL))
			cdnHits.Store(0)
			config := strmProxyConfig(upstream.URL, true)
			if !testCase.follow {
				config = strings.Replace(config, "    username: \"u1\"\n",
					"    username: \"u1\"\n    followRedirects: false\n", 1)
			}
			withTempAppConfig(t, config, func(app *App, handler http.Handler) {
				token := loginToken(t, handler, "secret")
				virtualItem := app.IDStore.GetOrCreateVirtualID("external-item", app.Upstream.Clients()[0].ID)
				rr := doJSONRequest(t, handler, http.MethodGet,
					"/Videos/"+virtualItem+"/stream.mkv?api_key="+token, nil, "")
				if rr.Code != testCase.wantStatus {
					t.Fatalf("status = %d, want %d; body=%s", rr.Code, testCase.wantStatus, rr.Body.String())
				}
				if testCase.wantLocation {
					if got := rr.Header().Get("Location"); got != redirectTarget.Load().(string) {
						t.Fatalf("Location = %q, want the exact issued bytes %q", got, redirectTarget.Load().(string))
					}
				} else if location := rr.Header().Get("Location"); location != "" {
					t.Fatalf("an external Location leaked to the client: %q", location)
				}
				if testCase.wantBody != "" && rr.Body.String() != testCase.wantBody {
					t.Fatalf("body = %q, want %q", rr.Body.String(), testCase.wantBody)
				}
				if got := cdnHits.Load(); got != testCase.wantCDNHits {
					t.Fatalf("CDN hits = %d, want %d", got, testCase.wantCDNHits)
				}
				assertNoSensitiveLeak(t, rr, app, upstreamToken)
			})
		})
	}
}

// TestSameOriginRedirectKeepsRange covers the same-origin regression across the
// exits: a normal proxied stream and a controlled resource both follow an
// upstream same-origin redirect server-side while preserving the client's Range
// header on every hop.
func TestSameOriginRedirectKeepsRange(t *testing.T) {
	const upstreamToken = "eio-same-origin-range-token"
	const media = "0123456789"
	var mu sync.Mutex
	var seenRanges []string
	var upstreamURL string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": upstreamToken, "User": map[string]any{"Id": "user-a"}})
		case r.URL.Path == "/Videos/" || strings.HasPrefix(r.URL.Path, "/Videos/"):
			w.Header().Set("Location", upstreamURL+"/media/file.mp4")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/gate/file.mp4":
			w.Header().Set("Location", upstreamURL+"/media/file.mp4")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/media/file.mp4":
			mu.Lock()
			seenRanges = append(seenRanges, r.Header.Get("Range"))
			mu.Unlock()
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Accept-Ranges", "bytes")
			if r.Header.Get("Range") == "bytes=2-5" {
				w.Header().Set("Content-Length", "4")
				w.Header().Set("Content-Range", "bytes 2-5/"+strconv.Itoa(len(media)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, media[2:6])
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(media)))
			_, _ = io.WriteString(w, media)
		default:
			http.NotFound(w, r)
		}
	}))
	upstreamURL = upstream.URL
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.Clients()[0]
		virtualItem := app.IDStore.GetOrCreateVirtualID("range-item", client.ID)

		rangeRequest := func(target string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("Range", "bytes=2-5")
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			return rr
		}

		// Normal proxied stream: the same-origin Location is fetched here, and the
		// client's Range reaches the final hop.
		mu.Lock()
		seenRanges = nil
		mu.Unlock()
		stream := rangeRequest("/Videos/" + virtualItem + "/stream.mp4?api_key=" + token)
		if stream.Code != http.StatusPartialContent || stream.Body.String() != "2345" {
			t.Fatalf("same-origin stream status=%d body=%q", stream.Code, stream.Body.String())
		}
		if got, want := stream.Header().Get("Content-Range"), "bytes 2-5/10"; got != want {
			t.Fatalf("stream Content-Range = %q, want %q", got, want)
		}
		mu.Lock()
		finalHops := append([]string(nil), seenRanges...)
		mu.Unlock()
		if len(finalHops) != 1 || finalHops[0] != "bytes=2-5" {
			t.Fatalf("final hop saw Range headers %v, want one bytes=2-5", finalHops)
		}

		// Controlled resource (the strict/handoff delivery exit): the registered
		// target redirects same-origin and the Range still survives every hop.
		resourceURL := upstream.URL + "/gate/file.mp4"
		provenance := newResourceQueryProvenance(resourceQueryProvenancePlaybackInfo, resourceURL, upstreamToken)
		ids, ok := app.StreamResources.registerAll([]streamResourceEntry{{
			UserID:        app.Auth.ProxyUserID(),
			VirtualItemID: virtualItem,
			ServerID:      client.ID,
			OriginalID:    "item-a",
			ResourceURL:   resourceURL,
			Provenance:    provenance,
		}})
		if !ok || len(ids) == 0 {
			t.Fatal("register controlled resource")
		}
		mu.Lock()
		seenRanges = nil
		mu.Unlock()
		resource := rangeRequest("/Videos/" + virtualItem + "/eio-resource/" + ids[0] + "?api_key=" + token)
		if resource.Code != http.StatusPartialContent || resource.Body.String() != "2345" {
			t.Fatalf("resource stream status=%d body=%q", resource.Code, resource.Body.String())
		}
		mu.Lock()
		resourceHops := append([]string(nil), seenRanges...)
		mu.Unlock()
		if len(resourceHops) != 1 || resourceHops[0] != "bytes=2-5" {
			t.Fatalf("controlled resource final hop saw Range headers %v, want one bytes=2-5", resourceHops)
		}
		assertNoSensitiveLeak(t, stream, app, upstreamToken)
		assertNoSensitiveLeak(t, resource, app, upstreamToken)
	})
}

// TestDecideStreamRedirectSignatureEvidenceAcrossContexts drives the redirect
// decision for the normal, strict and handoff request shapes: the delivery
// evidence rule is the same in every mode (the caller decides whether an exact
// target is handed over or followed), and a signed target keeps its issued bytes.
func TestDecideStreamRedirectSignatureEvidenceAcrossContexts(t *testing.T) {
	client := hopCustomClient(t, "http://upstream.invalid:8096", true)
	app := &App{}
	request := httptest.NewRequest(http.MethodGet, "http://proxy.test:8096/Videos/virtual/stream.mkv", nil)
	signedBytes := "http://cdn.invalid/film.mkv?sig=eio%2Fpart&expires=1&part=2"
	makeResponse := func(location string) *http.Response {
		upstreamRequest := httptest.NewRequest(http.MethodGet, "http://upstream.invalid:8096/Videos/item/stream.mkv", nil)
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{location}},
			Request:    upstreamRequest,
		}
	}
	contexts := []struct {
		name   string
		reqCtx *RequestContext
	}{
		{"normal", nil},
		{"strict", &RequestContext{Playback: &playbackIdentityBinding{}}},
		{"handoff", &RequestContext{Playback: &playbackIdentityBinding{}, PlaybackCredential: "playback-capability"}},
	}
	for _, mode := range contexts {
		t.Run(mode.name, func(t *testing.T) {
			signed := app.decideStreamRedirect(request, client, mode.reqCtx, makeResponse(signedBytes))
			if signed.Outcome != clientResourceExactURL || signed.URL != signedBytes {
				t.Fatalf("signed target = %s/%s %q, want exact issued bytes", signed.Outcome, signed.Reason, signed.URL)
			}
			unsigned := app.decideStreamRedirect(request, client, mode.reqCtx, makeResponse("http://cdn.invalid/film.mkv?part=2"))
			if unsigned.Outcome != clientResourceServerFollow {
				t.Fatalf("unsigned target = %s/%s, want a server-side follow", unsigned.Outcome, unsigned.Reason)
			}
		})
	}
}
