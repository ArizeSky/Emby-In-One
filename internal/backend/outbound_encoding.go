package backend

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"io"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// The encodings the client announces for API requests; all of them are decoded
// here. Media asks for identity so that byte ranges and lengths stay exact.
const (
	apiAcceptEncoding    = "zstd,gzip,deflate,br"
	reportAcceptEncoding = "gzip"
	mediaAcceptEncoding  = "identity"
)

// zstdMaxWindow is the limit RFC 8878 recommends and browsers enforce. It bounds
// the memory one response can claim.
const zstdMaxWindow = 8 << 20

// decodeOutboundResponse hands callers plain bytes. A part of an encoded body
// cannot be decoded on its own, so 206 answers are left alone.
func decodeOutboundResponse(resp *http.Response) {
	if resp.Request.Method == http.MethodHead || resp.StatusCode == http.StatusPartialContent || resp.Body == nil || resp.Body == http.NoBody {
		return
	}
	// Several header lines mean several layers, like a comma-separated list, and
	// neither is decoded.
	encoding := strings.Join(resp.Header.Values("Content-Encoding"), ",")
	var open func(io.Reader) (io.Reader, func(), error)
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "gzip", "x-gzip":
		open = func(r io.Reader) (io.Reader, func(), error) {
			decoder, err := gzip.NewReader(r)
			return decoder, func() {}, err
		}
	case "deflate":
		open = openDeflate
	case "br":
		open = func(r io.Reader) (io.Reader, func(), error) { return brotli.NewReader(r), func() {}, nil }
	case "zstd":
		open = func(r io.Reader) (io.Reader, func(), error) {
			decoder, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(zstdMaxWindow))
			if err != nil {
				return nil, nil, err
			}
			return decoder, decoder.Close, nil
		}
	default:
		return
	}
	resp.Body = &decodedBody{raw: resp.Body, open: open}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
}

// openDeflate accepts both forms in use: the zlib wrapper the standard requires
// and the bare stream some servers send.
func openDeflate(r io.Reader) (io.Reader, func(), error) {
	buffered := bufio.NewReader(r)
	if head, err := buffered.Peek(2); err == nil && head[0]&0x0f == 8 && (int(head[0])<<8|int(head[1]))%31 == 0 {
		decoder, err := zlib.NewReader(buffered)
		return decoder, func() {}, err
	}
	return flate.NewReader(buffered), func() {}, nil
}

// decodedBody opens its decoder on the first read, so an encoded answer without
// a body (a 304 or an empty error) reads as empty instead of failing.
type decodedBody struct {
	raw     io.ReadCloser
	open    func(io.Reader) (io.Reader, func(), error)
	decoder io.Reader
	release func()
	err     error
}

func (b *decodedBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if b.decoder == nil {
		buffered := bufio.NewReader(b.raw)
		if _, err := buffered.Peek(1); err != nil {
			b.err = err
			return 0, err
		}
		if b.decoder, b.release, b.err = b.open(buffered); b.err != nil {
			return 0, b.err
		}
	}
	n, err := b.decoder.Read(p)
	b.err = err
	return n, err
}

// Close must not run beside Read, as with every net/http client body here.
func (b *decodedBody) Close() error {
	err := b.raw.Close()
	if b.release != nil {
		b.release()
		b.release = nil
	}
	return err
}
