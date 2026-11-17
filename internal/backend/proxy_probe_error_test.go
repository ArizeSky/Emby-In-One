package backend

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The proxy test answers the panel with a failure class, not the transport error:
// a proxied probe dials the proxy's endpoint, and quoting the raw error would
// publish that internal address to every admin session and every log reader of the
// response body.
func TestProbeErrorSummaryNamesTheFailureWithoutLeakingAddresses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"deadline", context.DeadlineExceeded, "请求超时或已取消（10 秒）"},
		{"canceled", context.Canceled, "请求超时或已取消（10 秒）"},
		{"net timeout", &netTimeoutError{}, "请求超时或已取消（10 秒）"},
		{
			"connection refused",
			fmt.Errorf("Get %q: dial tcp 10.1.2.3:8096: connect: connection refused", "http://inner.example/x"),
			"连接被拒绝（目标端口未监听）",
		},
		{
			"dns",
			errors.New("dial tcp: lookup inner.example on 10.0.0.1:53: no such host"),
			"域名解析失败",
		},
		{"tls", errors.New("x509: certificate signed by unknown authority"), "TLS 握手失败"},
		{"other", errors.New("read tcp 192.168.9.9:41000: connection reset by peer"), "请求失败（详见服务端日志）"},
	}
	for _, tc := range cases {
		got := probeErrorSummary(tc.err)
		if got != tc.want {
			t.Errorf("%s: probeErrorSummary = %q, want %q", tc.name, got, tc.want)
		}
		for _, leak := range []string{"10.1.2.3", "10.0.0.1", "192.168", "inner.example", "8096"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s: summary %q leaks %q", tc.name, got, leak)
			}
		}
	}
	if got := probeErrorSummary(nil); got != "" {
		t.Errorf("nil error must stay empty, got %q", got)
	}
}

// netTimeoutError reports Timeout() without being a *net.OpError, which is what the
// client surfaces for a request that outlived its deadline.
type netTimeoutError struct{}

func (e *netTimeoutError) Error() string { return "i/o timeout" }
func (e *netTimeoutError) Timeout() bool { return true }
