package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	publicfs "emby-in-one/public"
)

// The panel and player share the public/ root, including vendor/.
func staticFileServer(prefix, diskDir string) http.Handler {
	assets := embeddedStaticAssets()
	files := http.FileServer(http.FS(publicfs.Assets))
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := path.Clean("/" + r.URL.Path)
		if asset, ok := assets[name[1:]]; ok {
			setStaticETag(w, asset, name, "")
		}
		files.ServeHTTP(w, r)
	})
	if diskDir != "" {
		handler = preferDiskFileServer(diskDir, handler)
	}
	return http.StripPrefix(prefix, publicStaticAssetFilter(revalidateStatic(handler.ServeHTTP)))
}

type embeddedStaticAsset struct {
	etag     string
	gzipETag string
}

// Build validators once from the immutable files that the public routes can serve.
var embeddedStaticAssets = sync.OnceValue(func() map[string]embeddedStaticAsset {
	assets := make(map[string]embeddedStaticAsset)
	buffer := make([]byte, 32*1024)
	err := fs.WalkDir(publicfs.Assets, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !staticAssetPathAllowed(name) {
			return nil
		}
		file, err := publicfs.Assets.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		hash := sha256.New()
		size, err := io.CopyBuffer(hash, file, buffer)
		if err != nil {
			return err
		}
		digest := hex.EncodeToString(hash.Sum(nil))
		asset := embeddedStaticAsset{etag: `"` + digest + `"`}
		if size >= minGzipSize {
			// A gzip encoder may produce different bytes after a Go upgrade.
			asset.gzipETag = `W/"` + digest + `-gzip"`
		}
		assets[name] = asset
		return nil
	})
	if err != nil {
		panic(err)
	}
	return assets
})

func setStaticETag(w http.ResponseWriter, asset embeddedStaticAsset, name, contentType string) {
	tag := asset.etag
	if gz, ok := w.(*gzipResponseWriter); ok && asset.gzipETag != "" {
		if contentType == "" {
			contentType = mime.TypeByExtension(path.Ext(name))
		}
		if gzipContentType(contentType) {
			tag = asset.gzipETag
			gz.encodedETag = true
		}
	}
	w.Header().Set("ETag", tag)
}

// Static URLs are reused across upgrades, so clients revalidate cached bytes.
func revalidateStatic(next http.HandlerFunc) http.HandlerFunc {
	return gzipResponse(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next(w, r)
	})
}

// Requests for an asset go to the file server. SPA deep links load the document.
func handleWebSPA(files http.Handler, document http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if hasStaticExtension(r.URL.Path) {
			files.ServeHTTP(w, r)
			return
		}
		document(w, r)
	}
}

func serveWebDocument(dir string) http.HandlerFunc {
	return serveWebAsset(dir, "web/web.html", "text/html; charset=utf-8")
}

func handleWebManifest(dir string) http.HandlerFunc {
	return serveWebAsset(dir, "web/manifest.webmanifest", "application/manifest+json")
}

// The document and manifest have canonical HTTP paths outside the file server.
func serveWebAsset(dir, name, contentType string) http.HandlerFunc {
	asset := embeddedStaticAssets()[name]
	return revalidateStatic(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		if dir != "" {
			file, err := os.Open(filepath.Join(dir, filepath.FromSlash(name)))
			if err == nil {
				defer file.Close()
				if info, err := file.Stat(); err == nil && info.Mode().IsRegular() {
					http.ServeContent(w, r, name, info.ModTime(), file)
					return
				}
			}
		}
		file, err := publicfs.Assets.Open(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer file.Close()
		setStaticETag(w, asset, name, contentType)
		http.ServeContent(w, r, name, time.Time{}, file.(io.ReadSeeker))
	})
}

func hasStaticExtension(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".mjs", ".css", ".html", ".wasm", ".map",
		".woff2", ".woff", ".ttf", ".otf",
		".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico",
		".json", ".webmanifest", ".mem", ".txt":
		return true
	default:
		return false
	}
}

// webCrossOriginIsolation sets the headers that let the WASM player use
// SharedArrayBuffer, which its decoders need for multi-threaded operation.
//
// Both headers have to be present together: COEP: require-corp on its own
// would block the cross-origin resources the client loads, and COOP alone does
// not enable crossOriginIsolated. They are scoped to /web/ so the Emby API
// surface keeps answering clients that know nothing about isolation — a
// credential-less CORP header on every API response would be wrong for the
// header-based auth this proxy uses.
func webCrossOriginIsolation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		w.Header().Set("Cross-Origin-Embedder-Policy", "require-corp")
		next.ServeHTTP(w, r)
	})
}

// detectWebDir finds the on-disk public root that carries the web client,
// mirroring detectPublicDir for the admin panel. It returns the public root
// (not public/web) because the client also loads the shared vendor/ tree from
// there; the probe file is web/web.html.
func detectWebDir() string {
	for _, candidate := range []string{"public", filepath.Join("..", "public")} {
		if _, err := os.Stat(filepath.Join(candidate, "web", "web.html")); err == nil {
			return candidate
		}
	}
	return ""
}
