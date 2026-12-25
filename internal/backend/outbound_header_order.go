package backend

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/http2/hpack"
)

// net/http writes headers alphabetically, which no real client does, and offers
// no way to change that. These connections put the request head into the client's
// order on its way out; everything else passes through byte for byte.

type orderedConn struct {
	net.Conn
	head headWriter
}

type headWriter interface{ write(net.Conn, []byte) error }

func newOrderedConn(conn net.Conn) net.Conn {
	return &orderedConn{Conn: conn, head: &http1HeadWriter{}}
}

func (c *orderedConn) Write(p []byte) (int, error) {
	if err := c.head.write(c.Conn, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// orderedTLSConn exposes the negotiated state, from which net/http picks HTTP/2.
type orderedTLSConn struct {
	orderedConn
	state tls.ConnectionState
}

func (c *orderedTLSConn) ConnectionState() tls.ConnectionState { return c.state }

func newOrderedTLSConn(conn net.Conn, state tls.ConnectionState) net.Conn {
	ordered := &orderedTLSConn{orderedConn: orderedConn{Conn: conn, head: &http1HeadWriter{}}, state: state}
	if state.NegotiatedProtocol == "h2" {
		ordered.head = newHTTP2HeadWriter()
	}
	return ordered
}

var separateIdentityHeaders = []string{"x-emby-client", "x-emby-device-name", "x-emby-device-id", "x-emby-client-version", "x-emby-language"}

var (
	apiHeaderOrder    = []string{"host", "range", "user-agent", "x-emby-authorization", "x-emby-token", "content-type", "content-length", "", "accept", "accept-encoding"}
	videoHeaderOrder  = slices.Concat([]string{"host", "range", "user-agent", "", "accept", "accept-encoding", "x-emby-authorization"}, separateIdentityHeaders, []string{"x-emby-token", "icy-metadata"})
	reportHeaderOrder = slices.Concat([]string{"host", "x-emby-authorization"}, separateIdentityHeaders, []string{"x-emby-token", "user-agent", "content-type", "content-length", "", "accept-encoding"})
)

// outboundHeaderOrder ranks lower-case header names. The category follows from
// the headers styleOutboundRequest chose, so no request state has to reach the
// connection. "" ranks everything unlisted, such as conditional headers.
func outboundHeaderOrder(names []string) func(string) int {
	order, swap := apiHeaderOrder, false
	switch {
	case !slices.Contains(names, "accept"):
		order = reportHeaderOrder
	case slices.ContainsFunc(names, func(name string) bool {
		return name == "icy-metadata" || slices.Contains(separateIdentityHeaders, name)
	}):
		order = videoHeaderOrder
	default:
		swap = rand.IntN(2) == 0
	}
	return func(name string) int {
		if swap {
			switch name {
			case "content-type":
				name = "content-length"
			case "content-length":
				name = "content-type"
			}
		}
		if rank := slices.Index(order, name); rank >= 0 {
			return rank
		}
		return slices.Index(order, "")
	}
}

// http1HeadWriter collects each request head and forwards the body. Requests on
// one connection never overlap, so Content-Length tells where the next begins.
type http1HeadWriter struct {
	head []byte
	body int64
	raw  bool
}

func (w *http1HeadWriter) write(conn net.Conn, p []byte) error {
	var out []byte
	for len(p) > 0 {
		if w.raw || w.body > 0 {
			n := len(p)
			if !w.raw && int64(n) > w.body {
				n = int(w.body)
			}
			w.body -= int64(n)
			if out == nil {
				out = p[:n:n]
			} else {
				out = append(out, p[:n]...)
			}
			p = p[n:]
			continue
		}
		// net/http negotiates SOCKS on this same connection before the first
		// request. That is not HTTP and starts with a control byte.
		if len(w.head) == 0 && (p[0] < 'A' || p[0] > 'Z') {
			_, err := conn.Write(append(out, p...))
			return err
		}
		from := max(len(w.head)-3, 0)
		w.head = append(w.head, p...)
		end := bytes.Index(w.head[from:], []byte("\r\n\r\n"))
		if end < 0 {
			break
		}
		end += from + 4
		p = p[len(p)-(len(w.head)-end):]
		out = append(out, w.reorder(string(w.head[:end-4]))...)
		w.head = w.head[:0]
	}
	if len(out) == 0 {
		return nil
	}
	_, err := conn.Write(out)
	return err
}

func (w *http1HeadWriter) reorder(head string) string {
	lines := strings.Split(head, "\r\n")
	fields := lines[1:]
	name := func(line string) string {
		key, _, _ := strings.Cut(line, ":")
		return strings.ToLower(key)
	}
	names := make([]string, len(fields))
	w.body = 0
	for i, line := range fields {
		names[i] = name(line)
		_, value, _ := strings.Cut(line, ":")
		switch names[i] {
		case "content-length":
			w.body, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		case "transfer-encoding":
			// RoundTrip marks such a request Close, so nothing follows it.
			w.raw = true
		}
	}
	rank := outboundHeaderOrder(names)
	slices.SortStableFunc(fields, func(a, b string) int { return rank(name(a)) - rank(name(b)) })
	return strings.Join(lines, "\r\n") + "\r\n\r\n"
}

const (
	http2FrameHeaders      = 0x1
	http2FrameSettings     = 0x4
	http2FrameContinuation = 0x9
	http2FlagEndStream     = 0x1
	http2FlagEndHeaders    = 0x4
	http2MaxFrame          = 16384 // every peer must accept this size
	http2HeaderListSetting = 0x6
	http2PrefaceLength     = 24
)

var http2PseudoOrder = []string{":method", ":scheme", ":authority", ":path"}

// http2HeadWriter re-encodes HEADERS with its own HPACK state. The peer only
// ever sees this encoder, and the decoder mirrors net/http's.
type http2HeadWriter struct {
	raw     int // bytes to forward untouched: the preface or a frame payload
	frame   []byte
	block   []byte
	flags   byte
	decoder *hpack.Decoder
	encoder *hpack.Encoder
	encoded bytes.Buffer
}

func newHTTP2HeadWriter() *http2HeadWriter {
	w := &http2HeadWriter{raw: http2PrefaceLength, decoder: hpack.NewDecoder(4096, nil)}
	w.encoder = hpack.NewEncoder(&w.encoded)
	return w
}

func (w *http2HeadWriter) write(conn net.Conn, p []byte) error {
	out := make([]byte, 0, len(p)+64)
	for len(p) > 0 {
		if w.raw > 0 {
			n := min(w.raw, len(p))
			out = append(out, p[:n]...)
			w.raw -= n
			p = p[n:]
			continue
		}
		size := 9
		if len(w.frame) >= 9 {
			size += http2FrameLength(w.frame)
		}
		n := min(size-len(w.frame), len(p))
		w.frame = append(w.frame, p[:n]...)
		p = p[n:]
		if len(w.frame) < 9 {
			break
		}
		length := http2FrameLength(w.frame)
		kind := w.frame[3]
		if kind != http2FrameHeaders && kind != http2FrameContinuation && kind != http2FrameSettings {
			out = append(out, w.frame...)
			w.raw = length
			w.frame = w.frame[:0]
			continue
		}
		if len(w.frame) < 9+length {
			continue
		}
		var err error
		if out, err = w.finish(out, kind); err != nil {
			return err
		}
		w.frame = w.frame[:0]
	}
	if len(out) == 0 {
		return nil
	}
	_, err := conn.Write(out)
	return err
}

func http2FrameLength(frame []byte) int {
	return int(frame[0])<<16 | int(frame[1])<<8 | int(frame[2])
}

func (w *http2HeadWriter) finish(out []byte, kind byte) ([]byte, error) {
	payload := w.frame[9:]
	if kind == http2FrameSettings {
		// Advertise the client's limit but keep accepting larger heads: refusing
		// an upstream over its response headers would help nobody.
		for i := 0; i+6 <= len(payload); i += 6 {
			if binary.BigEndian.Uint16(payload[i:]) == http2HeaderListSetting {
				binary.BigEndian.PutUint32(payload[i+2:], 16384)
			}
		}
		return append(out, w.frame...), nil
	}
	if kind == http2FrameHeaders {
		w.block, w.flags = w.block[:0], w.frame[4]
		if w.flags&^(http2FlagEndStream|http2FlagEndHeaders) != 0 {
			return nil, errors.New("unexpected HTTP/2 header flags")
		}
	}
	w.block = append(w.block, payload...)
	if w.frame[4]&http2FlagEndHeaders == 0 {
		return out, nil
	}
	// The peer may have lowered the table size; net/http announces that at the
	// start of a block and our own encoder has to follow.
	for _, size := range hpackTableSizes(w.block) {
		w.encoder.SetMaxDynamicTableSize(size)
	}
	fields, err := w.decoder.DecodeFull(w.block)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(fields))
	for i, field := range fields {
		names[i] = field.Name
	}
	rank := outboundHeaderOrder(names)
	position := func(name string) int {
		if at := slices.Index(http2PseudoOrder, name); at >= 0 {
			return at - len(http2PseudoOrder)
		}
		return rank(name)
	}
	slices.SortStableFunc(fields, func(a, b hpack.HeaderField) int { return position(a.Name) - position(b.Name) })
	w.encoded.Reset()
	for _, field := range fields {
		if err := w.encoder.WriteField(field); err != nil {
			return nil, err
		}
	}
	frameType, flags := byte(http2FrameHeaders), w.flags&http2FlagEndStream
	for first := true; first || w.encoded.Len() > 0; first = false {
		part := w.encoded.Next(http2MaxFrame)
		if w.encoded.Len() == 0 {
			flags |= http2FlagEndHeaders
		}
		out = append(out, byte(len(part)>>16), byte(len(part)>>8), byte(len(part)), frameType, flags)
		out = append(out, w.frame[5:9]...)
		out = append(out, part...)
		frameType, flags = http2FrameContinuation, 0
	}
	return out, nil
}

// hpackTableSizes reads the dynamic table size updates (RFC 7541, 6.3) that may
// open a header block.
func hpackTableSizes(block []byte) []uint32 {
	var sizes []uint32
	for len(block) > 0 && block[0]&0xe0 == 0x20 {
		size, used := uint32(block[0]&0x1f), 1
		if size == 0x1f {
			for shift := 0; used < len(block) && shift < 28; shift += 7 {
				b := block[used]
				used++
				size += uint32(b&0x7f) << shift
				if b&0x80 == 0 {
					break
				}
			}
		}
		sizes = append(sizes, size)
		block = block[used:]
	}
	return sizes
}
