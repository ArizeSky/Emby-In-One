package backend

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Each library on the native home page is a separate request. A common
// downstream 502 must not erase which status the upstream actually sent.
func TestLatestLibraryFailureDiagnostics(t *testing.T) {
	var attempts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.URL.Path != "/Users/fixture/Items/Latest" || !strings.HasPrefix(r.URL.Query().Get("ParentId"), "library-") {
			t.Error("incorrect upstream latest request")
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "mock-private-error-text")
	}))
	defer upstream.Close()
	ids, err := NewIDStore(t.TempDir(), nil, "catalog")
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Close()
	client := &UpstreamClient{ID: "catalog", UserID: "fixture", Online: true, AccessToken: "fixture-upstream", BaseURL: upstream.URL, transport: http.DefaultTransport, httpClient: upstream.Client()}
	app := &App{Logger: newPlaybackHandoffTestLogger(), IDStore: ids, ConfigStore: &ConfigStore{config: &Config{Upstream: []UpstreamConfig{{ID: "catalog"}}}}, Upstream: &UpstreamPool{clients: []*UpstreamClient{client}}}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		id := ids.GetOrCreateVirtualID(fmt.Sprintf("library-%d", i), client.ID)
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", "/Users/viewer/Items/Latest?Limit=8&ParentId="+id, nil)
			ctx := context.WithValue(withOutboundTrace(req.Context()), requestContextKey{}, &RequestContext{ProxyUser: &tokenInfo{UserID: "viewer", Role: "user"}, ProxyToken: "fixture-local"})
			w := httptest.NewRecorder()
			app.handleUserItemsLatest(w, req.WithContext(ctx))
			if w.Code != 502 || !strings.Contains(w.Body.String(), "upstream-unavailable") || strings.Contains(w.Body.String(), "mock-private-error-text") {
				t.Error("unexpected failure response")
			}
		}()
	}
	wg.Wait()
	traces := map[string]bool{}
	for _, entry := range app.Logger.Entries(100) {
		if strings.Contains(entry.Message, "fixture-upstream") || strings.Contains(entry.Message, "fixture-local") || strings.Contains(entry.Message, "mock-private-error-text") || strings.Contains(entry.Message, upstream.URL) {
			t.Fatal("sensitive upstream data in log")
		}
		if strings.HasPrefix(entry.Message, "items_latest trace=") && strings.Contains(entry.Message, "status=429 reason=upstream-status") {
			traces[strings.Fields(entry.Message)[1]] = true
		}
	}
	if len(traces) != 32 || attempts.Load() != 32 {
		t.Fatalf("requests=%d correlated failures=%d", attempts.Load(), len(traces))
	}
}
