package backend

import (
	"errors"
	"net/http"
	"net/url"
)

// errUpstreamProxyUnavailable is the fixed, credential-free reason an upstream
// with an unusable proxy stays offline.
var errUpstreamProxyUnavailable = errors.New("网络代理无效或已被删除，已停止连接该上游，请重新选择代理")

// blockedProxyTransport refuses every request. An upstream that names a proxy
// must never be reached any other way: a direct connection would show the
// upstream the server's own address, which the proxy was configured to hide.
type blockedProxyTransport struct{}

func (blockedProxyTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		_ = request.Body.Close()
	}
	return nil, errUpstreamProxyUnavailable
}

// upstreamTransport picks the transport for one upstream: the shared one when no
// proxy is selected, the proxy's own when it is usable, and otherwise one that
// refuses every request.
func upstreamTransport(proxies []ProxyConfig, upstream UpstreamConfig, logger *Logger) http.RoundTripper {
	if upstream.ProxyID == "" {
		return sharedTransport
	}
	proxy := findProxy(proxies, upstream.ProxyID)
	if proxy == nil {
		if logger != nil {
			logger.Errorf("[%s] The selected proxy no longer exists; refusing to connect without it", upstream.Name)
		}
		return blockedProxyTransport{}
	}
	transport, ok := buildProxyTransport(proxy.URL, logger, upstream.Name)
	if ok && logger != nil {
		// Log proxy usage (mask credentials in URL)
		masked := proxy.URL
		if p, err := url.Parse(proxy.URL); err == nil && p.User != nil {
			p.User = url.UserPassword("***", "***")
			masked = p.String()
		}
		logger.Infof("[%s] Using proxy: %s (%s)", upstream.Name, proxy.Name, masked)
	}
	return transport
}

// upstreamsUsingProxy names the upstreams that select the given proxy.
func upstreamsUsingProxy(upstreams []UpstreamConfig, proxyID string) []string {
	var names []string
	for _, upstream := range upstreams {
		if proxyID != "" && upstream.ProxyID == proxyID {
			names = append(names, upstream.Name)
		}
	}
	return names
}
