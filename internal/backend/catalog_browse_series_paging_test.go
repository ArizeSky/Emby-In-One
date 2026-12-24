package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
)

// Both servers know the same series. Only A is mapped before the first page.
type seriesPagingTransport struct {
	server  string
	parent  string
	episode int
	calls   *atomic.Int32
}

func (tr *seriesPagingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	tr.calls.Add(1)
	q := r.URL.Query()
	series := "series" + tr.server
	parent := tr.parent
	if parent == "" {
		parent = series
	}
	var row map[string]any
	switch {
	case q.Get("Ids") == series || q.Get("IncludeItemTypes") == "Series":
		row = map[string]any{"Id": series, "Type": "Series", "ProviderIds": map[string]string{"Tmdb": "785"}}
	case q.Get("IncludeItemTypes") == "Episode" && q.Get("ParentId") == parent:
		row = map[string]any{
			"Id": "ep" + tr.server, "Type": "Episode", "SeriesId": series,
			"ParentIndexNumber": 1, "IndexNumber": tr.episode, "SortName": strconv.Itoa(tr.episode),
		}
	default:
		return nil, fmt.Errorf("unexpected %s lookup on %s", r.URL.Path, tr.server)
	}
	body, err := json.Marshal(map[string]any{"TotalRecordCount": 1, "Items": []any{row}})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func TestEpisodeContainerUsesEachUpstreamSeasonID(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "A", "B")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ids.Close() })
	parent := ids.GetOrCreateVirtualID("season-A", "A")
	ids.AssociateAdditionalInstance(parent, "season-B", "B")
	cfg := &Config{Server: ServerConfig{ID: "local"}}
	a := &App{ConfigStore: &ConfigStore{config: cfg}, IDStore: ids, Upstream: &UpstreamPool{}}
	var calls atomic.Int32
	for i, server := range []string{"A", "B"} {
		u := UpstreamConfig{ID: server}
		cfg.Upstream = append(cfg.Upstream, u)
		tr := &seriesPagingTransport{server: server, parent: "season-" + server, episode: 2 - i, calls: &calls}
		a.Upstream.clients = append(a.Upstream.clients, &UpstreamClient{
			ID: server, Config: u, BaseURL: "http://" + server + ".invalid", Online: true,
			UserID: "remote", AccessToken: "fixture", transport: tr, httpClient: &http.Client{Transport: tr},
		})
	}
	for _, path := range []string{"/Items", "/Users/viewer/Items"} {
		t.Run(path, func(t *testing.T) {
			q := url.Values{"ParentId": {parent}, "IncludeItemTypes": {"Episode"}, "Recursive": {"true"},
				"SearchTerm": {"test"}, "SortBy": {"ParentIndexNumber,IndexNumber"}}
			r := httptest.NewRequest(http.MethodGet, path+"?"+q.Encode(), nil)
			r.SetPathValue("userId", "viewer")
			rc := &RequestContext{ProxyUser: &tokenInfo{UserID: "viewer", Role: "admin"}}
			r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, rc))
			w := httptest.NewRecorder()
			if path == "/Items" {
				a.handleItemsCollection(w, r)
			} else {
				a.handleUserItems(w, r)
			}
			var page struct {
				Items                []struct{ IndexNumber int }
				TotalRecordCount     int
				EioIncompleteResults bool
			}
			if err := json.Unmarshal(w.Body.Bytes(), &page); w.Code != http.StatusOK || err != nil ||
				page.EioIncompleteResults || page.TotalRecordCount != 2 || len(page.Items) != 2 ||
				page.Items[0].IndexNumber != 1 || page.Items[1].IndexNumber != 2 {
				t.Fatalf("expected both episodes sorted by number, got HTTP %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestCatalogBrowseSeriesDiscoveryPaging(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "A", "B")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ids.Close() })
	parent := ids.GetOrCreateVirtualID("seriesA", "A")
	cfg := &Config{Server: ServerConfig{ID: "local"}}
	a := &App{ConfigStore: &ConfigStore{config: cfg}, IDStore: ids, Upstream: &UpstreamPool{}}
	var calls atomic.Int32
	for i, server := range []string{"A", "B"} {
		u := UpstreamConfig{ID: server}
		cfg.Upstream = append(cfg.Upstream, u)
		tr := &seriesPagingTransport{server: server, episode: i + 1, calls: &calls}
		a.Upstream.clients = append(a.Upstream.clients, &UpstreamClient{
			ID: server, Config: u, BaseURL: "http://" + server + ".invalid", Online: true,
			UserID: "remote", AccessToken: "fixture", transport: tr, httpClient: &http.Client{Transport: tr},
		})
	}

	type page struct {
		BrowseID                     string `json:"EioBrowseId"`
		TotalRecordCount, StartIndex int
		Items                        []struct{ IndexNumber int }
		Kind                         string
	}
	get := func(t *testing.T, start int, round string, wantStatus int) page {
		t.Helper()
		q := url.Values{"ParentId": {parent}, "IncludeItemTypes": {"Episode"}, "Recursive": {"true"},
			"SortBy": {"SortName"}, "Limit": {"1"}, "StartIndex": {strconv.Itoa(start)}}
		if round != "" {
			q.Set("EioBrowseId", round)
		}
		r := httptest.NewRequest(http.MethodGet, "/Items?"+q.Encode(), nil)
		rc := &RequestContext{ProxyUser: &tokenInfo{UserID: "viewer", Role: "admin"}}
		r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, rc))
		w := httptest.NewRecorder()
		a.handleItemsCollection(w, r)
		var p page
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || w.Code != wantStatus {
			t.Fatalf("offset %d, explicit %t: HTTP %d, body %s", start, round != "", w.Code, w.Body.String())
		}
		return p
	}

	first := get(t, 0, "", http.StatusOK)
	if first.BrowseID == "" || first.TotalRecordCount != 2 || len(first.Items) != 1 || first.Items[0].IndexNumber != 1 {
		t.Fatalf("expected both copies in the first round, got %+v", first)
	}
	calls.Store(0)
	for name, round := range map[string]string{"implicit": "", "explicit": first.BrowseID} {
		t.Run(name, func(t *testing.T) {
			p := get(t, 1, round, http.StatusOK)
			if p.BrowseID != first.BrowseID || p.TotalRecordCount != 2 || p.StartIndex != 1 || len(p.Items) != 1 || p.Items[0].IndexNumber != 2 {
				t.Errorf("expected episode 2 from the same round, got %+v", p)
			}
		})
	}

	// A real change to the newly discovered account must still invalidate the round.
	b := a.Upstream.ClientByID("B")
	b.mu.Lock()
	b.UserID = "different"
	b.mu.Unlock()
	if p := get(t, 1, first.BrowseID, http.StatusConflict); p.Kind != "catalog-browse-changed" {
		t.Errorf("unexpected conflict: %+v", p)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("continuations issued %d upstream calls", n)
	}
}
