package backend

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	socks "golang.org/x/net/proxy"
)

const (
	outboundHandshakeTimeout = 10 * time.Second
	outboundConnectTimeout   = time.Minute
)

// outboundTransport is the only network exit towards an upstream. Every upstream
// and identity mode uses one client style, Hills', because per-client imitation
// would need a verified capture of each client and a half-right one stands out.
// Styling here, below http.Client, means a new caller cannot forget it, while
// redirect policies, errors and logs keep the URL without the added credentials.
//
// net/http still owns pooling, HTTP/2, cancellation and retries. It cannot use a
// custom TLS dialer behind a proxy, so dialTLS opens the CONNECT tunnel itself.
type outboundTransport struct {
	proxy          func(*http.Request) (*url.URL, error)
	dial           func(context.Context, string, string) (net.Conn, error)
	roots          *x509.CertPool // nil uses the system roots
	serverName     string         // replaces the dialled host in SNI and verification
	maxIdle        int
	maxIdlePerHost int
	singleUse      bool

	api, video, plain *http.Transport
}

func newOutboundTransport(proxy func(*http.Request) (*url.URL, error), maxIdle, maxIdlePerHost int) *outboundTransport {
	t := &outboundTransport{proxy: proxy, dial: upstreamTransportDialer(), maxIdle: maxIdle, maxIdlePerHost: maxIdlePerHost}
	t.build()
	return t
}

// derive returns an independent transport with its own connection pool.
func (t *outboundTransport) derive(change func(*outboundTransport)) *outboundTransport {
	next := *t
	change(&next)
	next.build()
	return &next
}

func (t *outboundTransport) build() {
	t.api = t.base()
	t.api.Protocols = new(http.Protocols)
	t.api.Protocols.SetHTTP1(true)
	t.api.Protocols.SetHTTP2(true)
	// These become SETTINGS and the connection WINDOW_UPDATE. net/http really
	// buffers this much, so the advertised window is never a false promise.
	t.api.HTTP2 = &http.HTTP2Config{
		MaxReceiveBufferPerStream:     2097152,
		MaxReceiveBufferPerConnection: 5177345,
		MaxReadFrameSize:              16384,
	}
	t.api.DialTLSContext = t.dialTLS(apiHello)

	t.video = t.base()
	t.video.Protocols = new(http.Protocols)
	t.video.Protocols.SetHTTP1(true)
	t.video.DialTLSContext = t.dialTLS(videoHello)

	t.plain = t.base()
	t.plain.Proxy = t.proxy
	t.plain.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := t.dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return newOrderedConn(conn), nil
	}
	// Only an https:// forward proxy reaches this hook: plain carries http targets.
	t.plain.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := t.dialProxyTLS(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return newOrderedConn(conn), nil
	}
}

func (t *outboundTransport) base() *http.Transport {
	return &http.Transport{
		MaxIdleConns:          t.maxIdle,
		MaxIdleConnsPerHost:   t.maxIdlePerHost,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: upstreamHeaderTimeout,
		DisableKeepAlives:     t.singleUse,
		// Decoding is ours (outbound_encoding.go), so byte ranges stay exact.
		DisableCompression: true,
	}
}

func (t *outboundTransport) CloseIdleConnections() {
	t.api.CloseIdleConnections()
	t.video.CloseIdleConnections()
	t.plain.CloseIdleConnections()
}

func (t *outboundTransport) proxyFor(target *url.URL) (*url.URL, error) {
	if t.proxy == nil {
		return nil, nil
	}
	return t.proxy(&http.Request{URL: target})
}

func (t *outboundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	wire, kind := styleOutboundRequest(req)
	stack := t.plain
	if wire.URL.Scheme == "https" {
		stack = t.api
		if kind == outboundVideo {
			stack = t.video
		}
	}
	resp, err := stack.RoundTrip(wire)
	if err != nil {
		return nil, err
	}
	// Callers resolve redirects and rewrite manifests against this request. They
	// must see the prepared URL, never the credentials added for the wire.
	resp.Request = req
	if kind != outboundVideo {
		decodeOutboundResponse(resp)
	}
	return resp, nil
}

func (t *outboundTransport) dialTLS(hello outboundHello) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if t.serverName != "" {
			host = t.serverName
		}
		conn, err := t.dialTunnel(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		// No fallback on failure: retrying with Go's own handshake would reveal
		// exactly what this transport hides.
		return hello.handshake(ctx, conn, host, t.roots)
	}
}

// dialTunnel returns a byte stream to addr. A proxy failure is final: a direct
// connection would show the upstream this server's own address.
func (t *outboundTransport) dialTunnel(ctx context.Context, network, addr string) (net.Conn, error) {
	proxyURL, err := t.proxyFor(&url.URL{Scheme: "https", Host: addr})
	if err != nil {
		return nil, err
	}
	if proxyURL == nil {
		return t.dial(ctx, network, addr)
	}
	switch proxyURL.Scheme {
	case "http", "https":
	case "socks5", "socks5h": // only from the environment
		return t.dialSOCKS(ctx, network, addr, proxyURL)
	default:
		return nil, errors.New("unsupported proxy scheme")
	}
	dial := t.dial
	if proxyURL.Scheme == "https" {
		dial = t.dialProxyTLS
	}
	conn, err := dial(ctx, network, proxyAddress(proxyURL))
	if err != nil {
		return nil, &net.OpError{Op: "proxyconnect", Net: "tcp", Err: err}
	}
	if err := connectThroughProxy(ctx, conn, addr, proxyURL.User); err != nil {
		conn.Close()
		return nil, &net.OpError{Op: "proxyconnect", Net: "tcp", Err: err}
	}
	return conn, nil
}

func proxyAddress(proxyURL *url.URL) string {
	port := proxyURL.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[proxyURL.Scheme]
		if port == "" {
			port = "1080"
		}
	}
	return net.JoinHostPort(proxyURL.Hostname(), port)
}

// dialProxyTLS secures the hop to an https:// proxy. The proxy belongs to the
// administrator and is not an upstream, so it gets an ordinary handshake.
func (t *outboundTransport) dialProxyTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	conn, err := t.dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, outboundHandshakeTimeout)
	defer cancel()
	secure := tls.Client(conn, &tls.Config{ServerName: host, RootCAs: t.roots})
	if err := secure.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return secure, nil
}

func connectThroughProxy(ctx context.Context, conn net.Conn, addr string, user *url.Userinfo) error {
	ctx, cancel := context.WithTimeout(ctx, outboundConnectTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	headers := http.Header{"User-Agent": {""}}
	if user != nil {
		pass, _ := user.Password()
		headers.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+pass)))
	}
	request := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: headers}
	err := request.Write(conn)
	var response *http.Response
	if err == nil {
		// Nothing after the header can be lost: a TLS server never speaks first.
		response, err = http.ReadResponse(bufio.NewReader(conn), request)
	}
	if !stop() {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		_, text, _ := strings.Cut(response.Status, " ")
		if text == "" {
			text = response.Status
		}
		return errors.New(text)
	}
	return nil
}

type contextDialer func(context.Context, string, string) (net.Conn, error)

func (d contextDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d(ctx, network, addr)
}

func (d contextDialer) Dial(network, addr string) (net.Conn, error) {
	return d(context.Background(), network, addr)
}

func (t *outboundTransport) dialSOCKS(ctx context.Context, network, addr string, proxyURL *url.URL) (net.Conn, error) {
	var auth *socks.Auth
	if user := proxyURL.User; user != nil {
		pass, _ := user.Password()
		auth = &socks.Auth{User: user.Username(), Password: pass}
	}
	dialer, err := socks.SOCKS5(network, proxyAddress(proxyURL), auth, contextDialer(t.dial))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, outboundConnectTimeout)
	defer cancel()
	return dialer.(socks.ContextDialer).DialContext(ctx, network, addr)
}
