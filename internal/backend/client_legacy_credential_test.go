package backend

// Handler regressions for the MediaBrowser-generation credential carrier
// (execution package A step 4): X-MediaBrowser-Token as a header and as a query
// parameter is accepted for ordinary sessions only, a request that supplies a
// conflicting current/legacy value is refused with the stable
// client-credential-conflict kind, strict playback tickets stay unusable on
// legacy routes, CORS advertises the new header, and the credential is stripped
// from every outbound request.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestClientLegacyCredentialScope(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		// Header-only legacy credential authenticates an ordinary session.
		headerRR := doClientCompatHeaderRequest(t, f.handler, http.MethodGet, "/System/Info", mediaBrowserTokenHeader, f.userToken)
		if headerRR.Code != http.StatusOK {
			t.Fatalf("legacy header session status = %d, body=%s", headerRR.Code, headerRR.Body.String())
		}

		// Query-only legacy credential, in both the documented and a lower-case
		// spelling the query lookup accepts case-insensitively.
		for _, key := range []string{"X-MediaBrowser-Token", "x-mediabrowser-token"} {
			target := "/System/Info?" + url.QueryEscape(key) + "=" + url.QueryEscape(f.userToken)
			queryRR := doJSONRequest(t, f.handler, http.MethodGet, target, nil, "")
			if queryRR.Code != http.StatusOK {
				t.Fatalf("legacy query %s session status = %d, body=%s", key, queryRR.Code, queryRR.Body.String())
			}
		}

		// The /emby compatibility prefix keeps working with the legacy carrier.
		prefixed := doClientCompatHeaderRequest(t, f.handler, http.MethodGet, "/emby/System/Info", mediaBrowserTokenHeader, f.userToken)
		if prefixed.Code != http.StatusOK {
			t.Fatalf("/emby legacy header status = %d, body=%s", prefixed.Code, prefixed.Body.String())
		}

		// An invalid legacy token is still an invalid session.
		invalid := doClientCompatHeaderRequest(t, f.handler, http.MethodGet, "/System/Info", mediaBrowserTokenHeader, "not-a-token")
		if invalid.Code != http.StatusUnauthorized {
			t.Fatalf("invalid legacy token status = %d, want 401", invalid.Code)
		}

		// A strict playback ticket must not be accepted on an ordinary route,
		// whichever carrier names it.
		strictTicket := doClientCompatHeaderRequest(t, f.handler, http.MethodGet, "/System/Info",
			mediaBrowserTokenHeader, "eio_play_v1_deadbeef")
		if strictTicket.Code != http.StatusUnauthorized {
			t.Fatalf("strict ticket on legacy route status = %d, want 401", strictTicket.Code)
		}
		if kind := compatDecode(t, strictTicket.Body.Bytes())["kind"]; kind != "playback-strict-route-required" {
			t.Fatalf("strict ticket kind = %#v", kind)
		}

		// Two carriers with different values are a contradiction: the request
		// is refused and neither token is echoed back.
		conflictReq := httptest.NewRequest(http.MethodGet, "/System/Info", nil)
		conflictReq.Header.Set("X-Emby-Token", f.userToken)
		conflictReq.Header.Set(mediaBrowserTokenHeader, f.otherToken)
		conflictRR := httptest.NewRecorder()
		f.handler.ServeHTTP(conflictRR, conflictReq)
		if conflictRR.Code != http.StatusBadRequest {
			t.Fatalf("credential conflict status = %d, want 400 (body=%s)", conflictRR.Code, conflictRR.Body.String())
		}
		if kind := compatDecode(t, conflictRR.Body.Bytes())["kind"]; kind != "client-credential-conflict" {
			t.Fatalf("credential conflict kind = %#v", kind)
		}
		if body := conflictRR.Body.String(); strings.Contains(body, f.userToken) || strings.Contains(body, f.otherToken) {
			t.Fatalf("credential conflict response echoed a token: %s", body)
		}

		// Two legacy spellings with different values are the same contradiction.
		bothLegacyReq := httptest.NewRequest(http.MethodGet,
			"/System/Info?"+url.QueryEscape("x-mediabrowser-token")+"="+url.QueryEscape(f.otherToken), nil)
		bothLegacyReq.Header.Set(mediaBrowserTokenHeader, f.userToken)
		bothLegacyRR := httptest.NewRecorder()
		f.handler.ServeHTTP(bothLegacyRR, bothLegacyReq)
		if bothLegacyRR.Code != http.StatusBadRequest {
			t.Fatalf("legacy query/header conflict status = %d, want 400", bothLegacyRR.Code)
		}

		// The same value on both carriers is not a conflict.
		sameReq := httptest.NewRequest(http.MethodGet, "/System/Info", nil)
		sameReq.Header.Set("X-Emby-Token", f.userToken)
		sameReq.Header.Set(mediaBrowserTokenHeader, f.userToken)
		sameRR := httptest.NewRecorder()
		f.handler.ServeHTTP(sameRR, sameReq)
		if sameRR.Code != http.StatusOK {
			t.Fatalf("matching current/legacy credentials status = %d, want 200", sameRR.Code)
		}

		// A browser preflight for the legacy header is granted.
		preflight := httptest.NewRequest(http.MethodOptions, "/System/Info", nil)
		preflight.Header.Set("Origin", "http://compat.test")
		preflight.Header.Set("Access-Control-Request-Method", http.MethodGet)
		preflight.Header.Set("Access-Control-Request-Headers", "x-mediabrowser-token")
		preflightRR := httptest.NewRecorder()
		f.handler.ServeHTTP(preflightRR, preflight)
		if preflightRR.Code != http.StatusOK {
			t.Fatalf("CORS preflight status = %d", preflightRR.Code)
		}
		if allowed := preflightRR.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(allowed, mediaBrowserTokenHeader) {
			t.Fatalf("Access-Control-Allow-Headers = %q, missing %s", allowed, mediaBrowserTokenHeader)
		}

		// The legacy credential is a local session credential: it must never be
		// forwarded to the upstream as a header or as a query parameter.
		itemVirtual := f.app.IDStore.GetOrCreateVirtualID("genre-item", f.serverA)
		outboundTarget := "/Genres/" + itemVirtual +
			"?" + url.QueryEscape("x-mediabrowser-token") + "=" + url.QueryEscape(f.userToken)
		outboundReq := httptest.NewRequest(http.MethodGet, outboundTarget, nil)
		outboundReq.Header.Set(mediaBrowserTokenHeader, f.userToken)
		hitsBeforeOutbound := f.upstreamA.hitCount() + f.upstreamB.hitCount()
		outboundRR := httptest.NewRecorder()
		f.handler.ServeHTTP(outboundRR, outboundReq)
		if f.upstreamA.hitCount()+f.upstreamB.hitCount() <= hitsBeforeOutbound {
			t.Fatalf("expected the anchored read to reach one upstream, status=%d body=%s",
				outboundRR.Code, outboundRR.Body.String())
		}
		for _, recorded := range append(f.upstreamA.snapshot(), f.upstreamB.snapshot()...) {
			if recorded.headers.Get(mediaBrowserTokenHeader) != "" {
				t.Fatalf("legacy header reached the upstream: %#v", recorded)
			}
			for key := range recorded.query {
				if strings.EqualFold(key, mediaBrowserTokenHeader) {
					t.Fatalf("legacy query parameter reached the upstream: %#v", recorded)
				}
			}
		}
	})
}

// TestClientLegacyCredentialWorksForCompatibilityRoutes proves the alias is a
// first-class ordinary-session credential on the new preference and auxiliary
// entries as well, not only on system routes.
func TestClientLegacyCredentialWorksForCompatibilityRoutes(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		req := httptest.NewRequest(http.MethodGet, "/UserSettings/"+f.user.ID, nil)
		req.Header.Set(mediaBrowserTokenHeader, f.userToken)
		rr := httptest.NewRecorder()
		f.handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("/UserSettings with legacy credential status = %d, body=%s", rr.Code, rr.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode user settings: %v", err)
		}
		if _, ok := payload["HomeSections"]; !ok {
			t.Fatalf("user settings default has no HomeSections: %#v", payload)
		}
	})
}
