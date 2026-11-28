package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
)

// TestCatalogSnapshotTailReachable is the end-to-end shape of the problem: a
// stock upstream has more candidates than one scan round, so the first client
// request returns a partial prefix. C-5 froze that prefix as one browse round, so
// the tail is no longer reachable by silently continuing the same listing: an
// explicit refresh extends the raw scan prefix into a new round, and the high
// offset is then served from that new round.
func TestCatalogSnapshotTailReachable(t *testing.T) {
	const total = 6001
	movies := make([]map[string]any, total)
	for i := range movies {
		movies[i] = windowMovie(fmt.Sprintf("m%d", i), fmt.Sprintf("%d", i+1), fmt.Sprintf("Movie %d", i), 2020)
	}
	var upstreamItems atomic.Int64
	upstream := (&narrowWindowServer{
		maxWindow: 5000,
		movies:    movies,
		requests:  &upstreamItems,
		mu:        make(chan struct{}, 1),
	}).start(t, "user-a")

	// One real upstream only: a second configured-but-offline server would (by
	// design) make every new root round incomplete, and this test is about the
	// raw scan prefix, not multi-server completeness.
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		itemsPath := "/Users/" + app.Auth.ProxyUserID() + "/Items"

		first := doJSONRequest(t, handler, http.MethodGet, itemsPath+"?Limit=20", nil, token)
		if first.Code != http.StatusOK {
			t.Fatalf("first request status=%d body=%s", first.Code, first.Body.String())
		}
		var firstPayload map[string]any
		if err := json.Unmarshal(first.Body.Bytes(), &firstPayload); err != nil {
			t.Fatalf("decode first response: %v", err)
		}
		firstItems := asItems(firstPayload)
		firstTotal, hasFirstTotal := totalRecordCount(firstPayload)
		if len(firstItems) != 20 {
			t.Fatalf("first request items=%d, want 20", len(firstItems))
		}
		if !hasFirstTotal || firstTotal != 5000 {
			t.Fatalf("first request total=%d hasTotal=%v, want the 5000-candidate lower bound", firstTotal, hasFirstTotal)
		}
		if first.Header().Get("X-EIO-Results-Incomplete") != "true" {
			t.Fatalf("first request not marked incomplete: headers=%v", first.Header())
		}
		if got := upstreamItems.Load(); got != 1 {
			t.Fatalf("upstream item requests after first proxy request=%d, want 1", got)
		}

		// Explicit refresh: a new round whose raw prefix continues the scan.
		refresh := doJSONRequest(t, handler, http.MethodGet, itemsPath+"?Limit=20", nil, token)
		if refresh.Code != http.StatusOK {
			t.Fatalf("refresh status=%d body=%s", refresh.Code, refresh.Body.String())
		}
		var refreshPayload map[string]any
		if err := json.Unmarshal(refresh.Body.Bytes(), &refreshPayload); err != nil {
			t.Fatalf("decode refresh response: %v", err)
		}
		if refreshTotal, ok := totalRecordCount(refreshPayload); !ok || refreshTotal != total {
			t.Fatalf("refresh total=%d ok=%v, want the complete %d", refreshTotal, ok, total)
		}
		if refresh.Header().Get("X-EIO-Results-Incomplete") != "" {
			t.Fatalf("refresh still marked incomplete: headers=%v", refresh.Header())
		}
		if got := upstreamItems.Load(); got != 2 {
			t.Fatalf("upstream item requests after refresh=%d, want 2", got)
		}

		second := doJSONRequest(t, handler, http.MethodGet, itemsPath+"?StartIndex=5000&Limit=20", nil, token)
		if second.Code != http.StatusOK {
			t.Fatalf("second request status=%d body=%s", second.Code, second.Body.String())
		}
		var secondPayload map[string]any
		if err := json.Unmarshal(second.Body.Bytes(), &secondPayload); err != nil {
			t.Fatalf("decode second response: %v", err)
		}
		secondItems := asItems(secondPayload)
		secondTotal, hasSecondTotal := totalRecordCount(secondPayload)
		if len(secondItems) != 20 {
			t.Fatalf("second request items=%d, want 20 tail items", len(secondItems))
		}
		if !hasSecondTotal || secondTotal != total {
			t.Fatalf("second request total=%d hasTotal=%v, want the complete %d", secondTotal, hasSecondTotal, total)
		}
		if second.Header().Get("X-EIO-Results-Incomplete") != "" || secondPayload["EioIncompleteResults"] == true {
			t.Fatalf("second request still marked incomplete: headers=%v payload=%v", second.Header(), secondPayload["EioIncompleteResults"])
		}
		if got := upstreamItems.Load(); got != 2 {
			t.Fatalf("the tail page re-scanned the upstream: requests=%d, want 2", got)
		}

		firstIDs := make(map[string]struct{}, len(firstItems))
		for _, item := range firstItems {
			if id, ok := item["Id"].(string); ok {
				firstIDs[id] = struct{}{}
			}
		}
		for _, item := range secondItems {
			id, _ := item["Id"].(string)
			if _, overlap := firstIDs[id]; overlap {
				t.Fatalf("tail page re-served head item %q; snapshot did not continue", id)
			}
		}
	})
}
