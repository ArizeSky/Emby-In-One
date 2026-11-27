package backend

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	publicfs "emby-in-one/public"
)

const webManifestPath = "/web/manifest.webmanifest"

// webManifest is the subset of the Web App Manifest the install entry relies
// on; unknown members are ignored, exactly as a browser would.
type webManifest struct {
	ID          string            `json:"id"`
	Scope       string            `json:"scope"`
	StartURL    string            `json:"start_url"`
	Name        string            `json:"name"`
	ShortName   string            `json:"short_name"`
	Description string            `json:"description"`
	Display     string            `json:"display"`
	ThemeColor  string            `json:"theme_color"`
	Background  string            `json:"background_color"`
	Icons       []webManifestIcon `json:"icons"`
}

type webManifestIcon struct {
	Src     string `json:"src"`
	Sizes   string `json:"sizes"`
	Type    string `json:"type"`
	Purpose string `json:"purpose"`
}

func requestWebMethod(t *testing.T, handler http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(method, path, nil))
	return rr
}

// TestWebManifestServesInstallMetadata pins the exact route: the install
// metadata is served as application/manifest+json with revalidation, and head
// requests answer the same headers without a body. The fixed id/scope/start_url
// are what make the installed app and its storage belong to /web/.
func TestWebManifestServesInstallMetadata(t *testing.T) {
	withEmbeddedPanel(t, func(handler http.Handler) {
		rr := requestWebPath(t, handler, webManifestPath)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s = %d (body=%s)", webManifestPath, rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Content-Type"); got != "application/manifest+json" {
			t.Fatalf("Content-Type = %q, want application/manifest+json", got)
		}
		if got := rr.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("Cache-Control = %q, want no-cache", got)
		}

		var manifest webManifest
		if err := json.Unmarshal(rr.Body.Bytes(), &manifest); err != nil {
			t.Fatalf("manifest is not JSON: %v (body=%s)", err, rr.Body.String())
		}
		for name, got := range map[string]string{
			"id":        manifest.ID,
			"scope":     manifest.Scope,
			"start_url": manifest.StartURL,
		} {
			if got != "/web/" {
				t.Fatalf("%s = %q, want /web/", name, got)
			}
		}
		if manifest.Display != "standalone" {
			t.Fatalf("display = %q, want standalone", manifest.Display)
		}
		for name, want := range map[string]string{
			"name":        manifest.Name,
			"short_name":  manifest.ShortName,
			"description": manifest.Description,
		} {
			if strings.TrimSpace(want) == "" {
				t.Fatalf("%s is empty", name)
			}
		}
		colorPattern := regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
		for name, got := range map[string]string{
			"theme_color":      manifest.ThemeColor,
			"background_color": manifest.Background,
		} {
			if !colorPattern.MatchString(got) {
				t.Fatalf("%s = %q, want a #rrggbb colour from the web UI palette", name, got)
			}
		}

		type iconKey struct{ size, purpose string }
		seen := map[iconKey]bool{}
		for _, icon := range manifest.Icons {
			if icon.Type != "image/png" {
				t.Fatalf("icon %q type = %q, want image/png", icon.Src, icon.Type)
			}
			if !strings.HasPrefix(icon.Src, "/web/web/icons/") {
				t.Fatalf("icon %q is not a real static asset path under /web/web/icons/", icon.Src)
			}
			seen[iconKey{icon.Sizes, icon.Purpose}] = true
		}
		for _, want := range []iconKey{
			{"192x192", "any"}, {"512x512", "any"},
			{"192x192", "maskable"}, {"512x512", "maskable"},
		} {
			if !seen[want] {
				t.Fatalf("manifest has no %s %s icon: %+v", want.size, want.purpose, manifest.Icons)
			}
		}

		head := requestWebMethod(t, handler, http.MethodHead, webManifestPath)
		if head.Code != http.StatusOK {
			t.Fatalf("HEAD %s = %d", webManifestPath, head.Code)
		}
		if got := head.Header().Get("Content-Type"); got != "application/manifest+json" {
			t.Fatalf("HEAD Content-Type = %q, want application/manifest+json", got)
		}
		if got := head.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("HEAD Cache-Control = %q, want no-cache", got)
		}
		if head.Body.Len() != 0 {
			t.Fatalf("HEAD response carried %d body bytes", head.Body.Len())
		}
	})
}

// TestWebManifestIconsReachableAsPNGs follows every icon the manifest names
// through the handler and checks the bytes really are a PNG of the declared
// size: a manifest installability check rejects an icon URL that 404s or whose
// Content-Type is not an image.
func TestWebManifestIconsReachableAsPNGs(t *testing.T) {
	withEmbeddedPanel(t, func(handler http.Handler) {
		manifest := decodeWebManifest(t, requestWebPath(t, handler, webManifestPath))
		if len(manifest.Icons) < 4 {
			t.Fatalf("manifest names %d icons, want at least the 192/512 any+maskable set", len(manifest.Icons))
		}
		for _, icon := range manifest.Icons {
			rr := requestWebPath(t, handler, icon.Src)
			if rr.Code != http.StatusOK {
				t.Fatalf("GET %s = %d", icon.Src, rr.Code)
			}
			if got := rr.Header().Get("Content-Type"); got != "image/png" {
				t.Fatalf("GET %s: Content-Type = %q, want image/png", icon.Src, got)
			}
			body := rr.Body.Bytes()
			if len(body) < 24 || string(body[:8]) != "\x89PNG\r\n\x1a\n" {
				t.Fatalf("GET %s: not a PNG file", icon.Src)
			}
			width := binary.BigEndian.Uint32(body[16:20])
			height := binary.BigEndian.Uint32(body[20:24])
			sizeParts := strings.SplitN(icon.Sizes, "x", 2)
			if len(sizeParts) != 2 {
				t.Fatalf("icon %q sizes = %q, want WxH", icon.Src, icon.Sizes)
			}
			wantW, _ := strconv.Atoi(sizeParts[0])
			wantH, _ := strconv.Atoi(sizeParts[1])
			if int(width) != wantW || int(height) != wantH {
				t.Fatalf("icon %q is %dx%d, manifest declares %s", icon.Src, width, height, icon.Sizes)
			}
		}
	})
}

// TestWebManifestPrefersDiskCopy reproduces a checkout/install with public/web
// on disk: the on-disk manifest wins, the on-disk document still wins, and a
// missing on-disk manifest falls back to the embedded copy.
func TestWebManifestPrefersDiskCopy(t *testing.T) {
	const diskManifest = `{"id":"/web/","scope":"/web/","start_url":"/web/","name":"from-disk"}`
	withDiskWeb(t, map[string]string{
		"web.html":             "<!DOCTYPE html><html><body>document-from-disk</body></html>",
		"manifest.webmanifest": diskManifest,
	}, func(handler http.Handler) {
		rr := requestWebPath(t, handler, webManifestPath)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s = %d (body=%s)", webManifestPath, rr.Code, rr.Body.String())
		}
		if got := strings.TrimSpace(rr.Body.String()); got != diskManifest {
			t.Fatalf("manifest = %q, want the on-disk copy %q", got, diskManifest)
		}
		if got := requestWebPath(t, handler, "/web/").Body.String(); !strings.Contains(got, "document-from-disk") {
			t.Fatalf("GET /web/ did not serve the on-disk document: %s", got)
		}
	})
}

func TestWebManifestFallsBackToEmbeddedCopy(t *testing.T) {
	withDiskWeb(t, map[string]string{
		"web.html": "<!DOCTYPE html><html><body>document-from-disk</body></html>",
	}, func(handler http.Handler) {
		want, err := publicfs.Assets.ReadFile("web/manifest.webmanifest")
		if err != nil {
			t.Fatalf("read embedded manifest: %v", err)
		}
		rr := requestWebPath(t, handler, webManifestPath)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s = %d (body=%s)", webManifestPath, rr.Code, rr.Body.String())
		}
		if rr.Body.String() != string(want) {
			t.Fatalf("manifest did not fall back to the embedded copy")
		}
	})
}

// TestWebManifestDoesNotBreakSPADeepLinks keeps the single-page fallback intact
// while proving a .webmanifest path is never answered with HTML: a manifest
// parsed as HTML is an install failure that is hard to diagnose.
func TestWebManifestDoesNotBreakSPADeepLinks(t *testing.T) {
	withEmbeddedPanel(t, func(handler http.Handler) {
		for _, path := range []string{"/web/", "/web/library/abc", "/web/no/such/route"} {
			rr := requestWebPath(t, handler, path)
			if rr.Code != http.StatusOK {
				t.Fatalf("GET %s = %d (body=%s)", path, rr.Code, rr.Body.String())
			}
			if got := rr.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
				t.Fatalf("GET %s: Content-Type = %q, want the client document", path, got)
			}
			if body := rr.Body.String(); !strings.Contains(body, `id="app"`) {
				t.Fatalf("GET %s did not return the client document", path)
			}
		}

		// The generic static path is not the canonical manifest URL, but it must
		// still serve the file rather than swallow it in the SPA fallback.
		rr := requestWebPath(t, handler, "/web/web/manifest.webmanifest")
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /web/web/manifest.webmanifest = %d", rr.Code)
		}
		if got := rr.Header().Get("Content-Type"); strings.HasPrefix(got, "text/html") {
			t.Fatalf("a .webmanifest path was served as HTML: %q", got)
		}
		if body := strings.TrimSpace(rr.Body.String()); !strings.HasPrefix(body, "{") {
			t.Fatalf(".webmanifest body is not JSON: %q", body)
		}

		// A deep link that merely looks like a manifest must 404 as an asset, not
		// render the document.
		missing := requestWebPath(t, handler, "/web/missing.webmanifest")
		if missing.Code != http.StatusNotFound {
			t.Fatalf("GET /web/missing.webmanifest = %d, want 404", missing.Code)
		}
	})
}

// TestWebDocumentWiresManifestAndInstallEntry checks the served document, not
// just the files: the browser only performs an install when the document links
// the manifest and the install script runs in the same load.
func TestWebDocumentWiresManifestAndInstallEntry(t *testing.T) {
	withEmbeddedPanel(t, func(handler http.Handler) {
		body := requestWebPath(t, handler, "/web/").Body.String()
		for _, want := range []string{
			`rel="manifest" href="/web/manifest.webmanifest"`,
			`/web/web/pwa-install.css?v=v1.4.4-rc6`,
			`/web/web/pwa-install.js?v=v1.4.4-rc6`,
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("the client document is missing %q", want)
			}
		}
		if got := strings.Count(body, "data-eio-install"); got != 2 {
			t.Fatalf("data-eio-install appears %d times, want the topbar and mobile-menu entries", got)
		}
	})
}

func decodeWebManifest(t *testing.T, rr *httptest.ResponseRecorder) webManifest {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s = %d (body=%s)", webManifestPath, rr.Code, rr.Body.String())
	}
	var manifest webManifest
	if err := json.Unmarshal(rr.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("manifest is not JSON: %v", err)
	}
	return manifest
}

// withDiskWeb reproduces the install/checkout layout where public/ exists on
// disk, so detectWebDir selects it. detectWebDir probes public/web/web.html, so
// the caller must always supply that file; every other asset follows the
// per-file disk-then-embedded rule.
func withDiskWeb(t *testing.T, files map[string]string, fn func(handler http.Handler)) {
	t.Helper()
	dir := panelWorkspace(t)
	if _, ok := files["web.html"]; !ok {
		t.Fatal("withDiskWeb needs a web.html marker to make detectWebDir pick the on-disk public root")
	}
	for name, body := range files {
		path := filepath.Join(dir, "public", "web", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create public/web dir: %v", err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write public/web/%s: %v", name, err)
		}
	}
	_, handler := newTestApp(t)
	fn(handler)
}
