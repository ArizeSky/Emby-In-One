package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestParentalSessionPartialAndDeniedLists(t *testing.T) {
	up := thirdReviewUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Items" || strings.HasSuffix(r.URL.Path, "/Items/missing") {
			w.WriteHeader(500)
			return
		}
		items := []any{map[string]any{"Id": "good", "Type": "Movie", "OfficialRating": "PG"}, map[string]any{"Id": "missing", "Type": "Movie"}}
		if r.URL.Query().Get("SearchTerm") == "denied" {
			items = []any{map[string]any{"Id": "adult", "Type": "Movie", "OfficialRating": "R"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(items)})
	})
	withTempAppConfig(t, upstreamsConfigYAML(upstreamEntryYAML("A", up.URL, false)), func(a *App, h http.Handler) {
		u, token := review23User(t, a)
		rr := doJSONRequest(t, h, "GET", "/Users/"+u.ID+"/Items", nil, token)
		payload := thirdReviewPayload(t, rr)
		if rr.Code != 200 || len(asItems(payload)) != 1 || payload["EioIncompleteResults"] != true || rr.Header().Get("X-EIO-Results-Incomplete") != "true" {
			t.Fatalf("unsafe partial response: %d %s", rr.Code, rr.Body.String())
		}
		rr = doJSONRequest(t, h, "GET", "/Users/"+u.ID+"/Items?SearchTerm=denied", nil, token)
		if rr.Code != 200 || len(asItems(thirdReviewPayload(t, rr))) != 0 || rr.Header().Get("X-EIO-Results-Incomplete") != "" {
			t.Fatalf("confirmed denies must produce a complete empty response: %d %s", rr.Code, rr.Body.String())
		}
	})
}

// TestParentalRestrictedSimilarKeepsUpstreamTotal covers review C-3: a
// restricted user's Similar answer used to report the number of items kept from
// one page as the exact TotalRecordCount, turning a partial candidate set into
// an exact total. The upstream's own total is kept instead and the shared
// incomplete-results mark says the answer is partial; a page that carried the
// whole candidate set still reports the exact confirmed count.
func TestParentalRestrictedSimilarKeepsUpstreamTotal(t *testing.T) {
	page := []any{
		map[string]any{"Id": "safe-1", "Type": "Movie", "OfficialRating": "PG"},
		map[string]any{"Id": "adult", "Type": "Movie", "OfficialRating": "R"},
		map[string]any{"Id": "safe-2", "Type": "Movie", "OfficialRating": "PG"},
	}
	whole := []any{
		map[string]any{"Id": "safe-1", "Type": "Movie", "OfficialRating": "PG"},
		map[string]any{"Id": "adult", "Type": "Movie", "OfficialRating": "R"},
	}
	up := thirdReviewUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/Similar") {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "complete-parent") {
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": whole, "TotalRecordCount": len(whole)})
			return
		}
		// One page of a ten-item candidate set.
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": page, "TotalRecordCount": 10})
	})
	withTempAppConfig(t, upstreamsConfigYAML(upstreamEntryYAML("A", up.URL, false)), func(a *App, h http.Handler) {
		_, token := review23User(t, a)
		serverID := a.Upstream.Clients()[0].ID
		parent := a.IDStore.GetOrCreateVirtualID("parent", serverID)

		rr := doJSONRequest(t, h, http.MethodGet, "/Items/"+parent+"/Similar", nil, token)
		payload := thirdReviewPayload(t, rr)
		if rr.Code != http.StatusOK || len(asItems(payload)) != 2 {
			t.Fatalf("restricted Similar status=%d items=%d body=%s", rr.Code, len(asItems(payload)), rr.Body.String())
		}
		total, _ := numericInt(payload["TotalRecordCount"])
		if total == len(asItems(payload)) {
			t.Fatalf("the page length %d was reported as the exact total: %s", total, rr.Body.String())
		}
		if total != 10 {
			t.Fatalf("TotalRecordCount = %d, want the upstream value 10", total)
		}
		if rr.Header().Get("X-EIO-Results-Incomplete") != "true" || payload["EioIncompleteResults"] != true {
			t.Fatalf("a partial total was not marked incomplete: header=%q body=%s",
				rr.Header().Get("X-EIO-Results-Incomplete"), rr.Body.String())
		}

		// A page that carried every candidate still reports the exact count.
		complete := a.IDStore.GetOrCreateVirtualID("complete-parent", serverID)
		rr = doJSONRequest(t, h, http.MethodGet, "/Items/"+complete+"/Similar", nil, token)
		payload = thirdReviewPayload(t, rr)
		total, _ = numericInt(payload["TotalRecordCount"])
		if rr.Code != http.StatusOK || len(asItems(payload)) != 1 || total != 1 {
			t.Fatalf("complete page status=%d items=%d total=%d body=%s",
				rr.Code, len(asItems(payload)), total, rr.Body.String())
		}
		if rr.Header().Get("X-EIO-Results-Incomplete") != "" || payload["EioIncompleteResults"] == true {
			t.Fatalf("a complete candidate set was marked incomplete: %s", rr.Body.String())
		}
	})
}

func TestParentalSessionConcurrentMemoBudgetAndOwnership(t *testing.T) {
	var calls atomic.Int32
	up := thirdReviewUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/Items/") {
			calls.Add(1)
		}
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Type": "Series", "OfficialRating": "PG"})
	})
	withTempAppConfig(t, dualUpstreamConfig(up.URL, up.URL), func(a *App, _ http.Handler) {
		clients := a.Upstream.Clients()
		s := newParentalReadSession(7, true)
		r := httptest.NewRequest("GET", "/", nil)
		r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, &RequestContext{Parental: s, Headers: http.Header{}}))
		var wg sync.WaitGroup
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := a.loadParentalMetadata(r, s, clients[0], "parent"); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if calls.Load() != 1 {
			t.Fatalf("concurrent parent lookups = %d, want 1", calls.Load())
		}
		if _, err := a.loadParentalMetadata(r, s, clients[1], "parent"); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 2 {
			t.Fatal("metadata shared across concrete upstream clients")
		}
		for i := 0; i < parentalConfirmRequestBudget+5; i++ {
			_, _ = a.loadParentalMetadata(r, s, clients[0], fmt.Sprint("item", i))
		}
		if calls.Load() != parentalConfirmRequestBudget {
			t.Fatalf("request budget escaped: %d calls", calls.Load())
		}
		if _, err := a.loadParentalMetadata(r, newParentalReadSession(7, true), clients[0], "parent"); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != parentalConfirmRequestBudget+1 {
			t.Fatal("metadata leaked into another HTTP session")
		}
	})
}

func TestParentalSessionNavigationAndUnknownOverride(t *testing.T) {
	s := newParentalReadSession(7, true)
	a := &App{}
	r := httptest.NewRequest("GET", "/", nil)
	if got := a.parentalTargetDecision(r, s, parentalTarget{item: map[string]any{"Type": "CollectionFolder"}}); got != parentalAllow {
		t.Fatalf("navigation hidden: %v", got)
	}
	if got := a.parentalTargetDecision(r, s, parentalTarget{item: map[string]any{"Type": "Episode", "CustomRating": "UNKNOWN", "OfficialRating": "PG", "SeriesId": "parent"}}); got != parentalDeny {
		t.Fatalf("unknown override ignored: %v", got)
	}
}

func TestParentalSessionNestedListsShareBudget(t *testing.T) {
	var calls atomic.Int32
	up := thirdReviewUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/ThemeMedia") {
			payload := map[string]any{}
			for group, key := range []string{"ThemeVideosResult", "ThemeSongsResult", "SoundtrackSongsResult"} {
				items := []any{}
				if group == 0 {
					items = append(items, map[string]any{"Id": "safe", "Type": "Movie", "OfficialRating": "PG"})
				}
				for i := 0; i < 20; i++ {
					items = append(items, map[string]any{"Id": fmt.Sprintf("g%d-item%d", group, i), "Type": "Movie"})
				}
				payload[key] = map[string]any{"Items": items, "TotalRecordCount": len(items)}
			}
			_ = json.NewEncoder(w).Encode(payload)
			return
		}
		if r.URL.Path == "/Items" || strings.Contains(r.URL.Path, "/Items/") {
			calls.Add(1)
		}
		w.WriteHeader(500)
	})
	withTempAppConfig(t, upstreamsConfigYAML(upstreamEntryYAML("A", up.URL, false)), func(a *App, h http.Handler) {
		_, token := review23User(t, a)
		id := a.IDStore.GetOrCreateVirtualID("parent", a.Upstream.Clients()[0].ID)
		rr := doJSONRequest(t, h, "GET", "/Items/"+id+"/ThemeMedia", nil, token)
		if rr.Code != 200 || thirdReviewPayload(t, rr)["EioIncompleteResults"] != true {
			t.Fatalf("nested partial response: %d %s", rr.Code, rr.Body.String())
		}
		if got := calls.Load(); got != parentalConfirmRequestBudget {
			t.Fatalf("nested lists made %d metadata requests, want shared budget %d", got, parentalConfirmRequestBudget)
		}
	})
}
