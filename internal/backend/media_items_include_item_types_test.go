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
	"strings"
	"testing"
)

func TestIsEpisodeListingParsesAllIncludeItemTypesValues(t *testing.T) {
	tests := []struct {
		name   string
		values []string
		want   bool
	}{
		{name: "episode", values: []string{"Episode"}, want: true},
		{name: "episode then movie", values: []string{"Episode,Movie"}, want: true},
		{name: "movie then episode", values: []string{"Movie,Episode"}, want: true},
		{name: "repeated parameters", values: []string{"Movie", "Episode"}, want: true},
		{name: "other type", values: []string{"Movie"}, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			query := url.Values{"IncludeItemTypes": test.values}
			if got := isEpisodeListing(query); got != test.want {
				t.Fatalf("isEpisodeListing(%v) = %t, want %t", test.values, got, test.want)
			}
		})
	}
}

type mixedEpisodeParentTransport struct {
	server  string
	parent  string
	episode int
}

func (tr *mixedEpisodeParentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	query := r.URL.Query()
	series := "series" + tr.server
	if query.Get("Ids") == series || query.Get("IncludeItemTypes") == "Series" {
		return mixedEpisodeResponse(map[string]any{
			"Id": "series" + tr.server, "Type": "Series",
			"ProviderIds": map[string]string{"Tmdb": "785"},
		})
	}
	if query.Get("ParentId") != tr.parent || !mixedEpisodeQuery(query) {
		return nil, fmt.Errorf("unexpected query for %s: %s", tr.server, query.Encode())
	}
	return mixedEpisodeResponse(map[string]any{
		"Id": "ep" + tr.server, "Type": "Episode", "SeriesId": series,
		"ParentIndexNumber": 1, "IndexNumber": tr.episode, "SortName": strconv.Itoa(tr.episode),
	})
}

func mixedEpisodeResponse(item map[string]any) (*http.Response, error) {
	body, err := json.Marshal(map[string]any{"TotalRecordCount": 1, "Items": []any{item}})
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}, nil
}

func mixedEpisodeQuery(query url.Values) bool {
	for _, raw := range query["IncludeItemTypes"] {
		for _, itemType := range strings.Split(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(itemType), "Episode") {
				return true
			}
		}
	}
	return false
}

func newMixedEpisodeParentApp(t *testing.T) (*App, string) {
	t.Helper()
	ids, err := NewIDStore(t.TempDir(), nil, "A", "B")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ids.Close() })

	parent := ids.GetOrCreateVirtualID("season-A", "A")
	ids.AssociateAdditionalInstance(parent, "season-B", "B")
	cfg := &Config{Server: ServerConfig{ID: "local"}}
	app := &App{ConfigStore: &ConfigStore{config: cfg}, IDStore: ids, Upstream: &UpstreamPool{}}
	for i, server := range []string{"A", "B"} {
		upstreamConfig := UpstreamConfig{ID: server}
		cfg.Upstream = append(cfg.Upstream, upstreamConfig)
		transport := &mixedEpisodeParentTransport{server: server, parent: "season-" + server, episode: i + 1}
		app.Upstream.clients = append(app.Upstream.clients, &UpstreamClient{
			ID: server, Config: upstreamConfig, BaseURL: "http://" + server + ".invalid", Online: true,
			UserID: "remote", AccessToken: "fixture", transport: transport, httpClient: &http.Client{Transport: transport},
		})
	}
	return app, parent
}

func TestMixedEpisodeIncludeItemTypesTranslateEachPhysicalParent(t *testing.T) {
	for _, path := range []string{"/Items", "/Users/viewer/Items"} {
		for _, includeItemTypes := range [][]string{
			{"Episode,Movie"},
			{"Movie,Episode"},
			{"Movie", "Episode"},
		} {
			name := path + "?IncludeItemTypes=" + strings.Join(includeItemTypes, "&IncludeItemTypes=")
			t.Run(name, func(t *testing.T) {
				app, parent := newMixedEpisodeParentApp(t)
				query := url.Values{
					"ParentId":         {parent},
					"IncludeItemTypes": includeItemTypes,
					"Recursive":        {"true"},
					"SearchTerm":       {"episode-regression"},
					"SortBy":           {"ParentIndexNumber,IndexNumber"},
				}
				request := httptest.NewRequest(http.MethodGet, path+"?"+query.Encode(), nil)
				request.SetPathValue("userId", "viewer")
				request = request.WithContext(context.WithValue(request.Context(), requestContextKey{}, &RequestContext{
					ProxyUser: &tokenInfo{UserID: "viewer", Role: "admin"},
				}))
				response := httptest.NewRecorder()
				if path == "/Items" {
					app.handleItemsCollection(response, request)
				} else {
					app.handleUserItems(response, request)
				}

				var page struct {
					Items                []map[string]any
					TotalRecordCount     int
					EioIncompleteResults bool
				}
				if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || response.Code != http.StatusOK ||
					page.EioIncompleteResults || page.TotalRecordCount != 2 || len(page.Items) != 2 {
					t.Fatalf("expected two episodes from physical parents, got HTTP %d: %s", response.Code, response.Body.String())
				}
			})
		}
	}
}
