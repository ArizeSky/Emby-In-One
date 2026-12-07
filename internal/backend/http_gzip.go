package backend

import (
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const minGzipSize = 1024

var gzipWriters = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return w
}}

func gzipResponse(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			next(w, r)
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Header.Get("Range") != "" || !acceptsGzip(r.Header.Values("Accept-Encoding")) {
			next(w, r)
			return
		}
		gz := &gzipResponseWriter{ResponseWriter: w, head: r.Method == http.MethodHead}
		defer gz.recycle()
		next(gz, r)
		gz.commit(false)
		if gz.encoder != nil {
			_ = gz.encoder.Close()
		}
	}
}

func acceptsGzip(values []string) bool {
	wildcard := false
	for _, value := range values {
		for _, entry := range strings.Split(value, ",") {
			coding, weight, hasWeight := strings.Cut(entry, ";")
			coding = strings.TrimSpace(coding)
			allowed := true
			if hasWeight {
				key, v, _ := strings.Cut(weight, "=")
				q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				allowed = strings.EqualFold(strings.TrimSpace(key), "q") && err == nil && q > 0 && q <= 1
			}
			if strings.EqualFold(coding, "gzip") {
				return allowed
			}
			if coding == "*" {
				wildcard = allowed
			}
		}
	}
	return wildcard
}

func gzipContentType(value string) bool {
	mediaType, _, _ := strings.Cut(value, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	switch mediaType {
	case "text/event-stream":
		return false
	case "application/json", "application/javascript", "application/wasm", "application/xml", "image/svg+xml", "font/ttf", "font/otf":
		return true
	}
	return strings.HasPrefix(mediaType, "text/") ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}

type gzipResponseWriter struct {
	http.ResponseWriter
	encoder     *gzip.Writer
	status      int
	committed   bool
	head        bool
	encodedETag bool // The static handler already selected the gzip validator.
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipResponseWriter) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.status = code
	h := w.Header()
	cache := h.Get("Cache-Control")
	if code != http.StatusOK || h.Get("Content-Encoding") != "" || h.Get("Content-Range") != "" ||
		(h.Get("ETag") != "" && !w.encodedETag) || !gzipContentType(h.Get("Content-Type")) ||
		strings.Contains(cache, "no-transform") || strings.Contains(cache, "no-store") {
		w.commit(false)
		return
	}
	if size, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err == nil {
		w.commit(size >= minGzipSize)
	} else if w.head {
		w.commit(false)
	}
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if !w.committed {
		// Local JSON handlers encode in one write. For an unknown length,
		// use the first write so headers and streaming bodies stay unbuffered.
		w.commit(len(p) >= minGzipSize)
	}
	if w.encoder != nil {
		return w.encoder.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *gzipResponseWriter) commit(compress bool) {
	if w.committed {
		return
	}
	w.committed = true
	h := w.Header()
	if compress {
		h.Set("Content-Encoding", "gzip")
		h.Del("Content-Length")
		h.Del("Accept-Ranges")
		if !w.head {
			w.encoder = gzipWriters.Get().(*gzip.Writer)
			w.encoder.Reset(w.ResponseWriter)
		}
	}
	if w.status != 0 {
		w.ResponseWriter.WriteHeader(w.status)
	}
}

func (w *gzipResponseWriter) Flush() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	w.commit(false)
	if w.encoder != nil {
		_ = w.encoder.Flush()
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *gzipResponseWriter) recycle() {
	if w.encoder != nil {
		w.encoder.Reset(io.Discard)
		gzipWriters.Put(w.encoder)
	}
}
