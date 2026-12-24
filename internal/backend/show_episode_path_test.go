package backend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

func newShowPathTestApp(t *testing.T, handler http.HandlerFunc) *App {
	t.Helper()
	origin := httptest.NewServer(handler)
	t.Cleanup(origin.Close)
	ids, err := NewIDStore(t.TempDir(), nil, "catalog")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ids.Close() })
	client := &UpstreamClient{ID: "catalog", UserID: "up", Online: true, AccessToken: "fixture",
		BaseURL: origin.URL, httpClient: origin.Client(), transport: http.DefaultTransport}
	return &App{IDStore: ids, Upstream: &UpstreamPool{clients: []*UpstreamClient{client}},
		ConfigStore: &ConfigStore{config: &Config{Upstream: []UpstreamConfig{{ID: client.ID}}}}}
}

func showPathRequest(path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	ctx := &RequestContext{ProxyUser: &tokenInfo{Role: "admin"}}
	return r.WithContext(context.WithValue(r.Context(), requestContextKey{}, ctx))
}

func TestEpisodesSeasonInSeriesPath(t *testing.T) {
	var lookups atomic.Int32
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/Users/up/Items/s2":
			lookups.Add(1)
			_, _ = io.WriteString(w, `{"Id":"s2","Type":"Season","SeriesId":"series"}`)
		case "/Items":
			if q.Get("Ids") != "series" {
				t.Error("unexpected series lookup")
			}
			_, _ = io.WriteString(w, `{"Items":[{"Id":"series","Type":"Series","Name":"Show"}]}`)
		case "/Shows/series/Episodes":
			if q.Get("SeasonId") != "s2" || q.Has("seasonId") || q.Get("UserId") != "up" {
				t.Errorf("wrong upstream filter: %v", q)
			}
			_, _ = io.WriteString(w, `{"Items":[{"Id":"ep","ParentIndexNumber":2,"IndexNumber":1}],"TotalRecordCount":1}`)
		default:
			t.Errorf("unexpected lookup: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	series := app.IDStore.GetOrCreateVirtualID("series", "catalog")
	season := app.IDStore.GetOrCreateVirtualID("s2", "catalog")
	for _, tc := range []struct{ path, query string }{
		{season, "?SeasonId=" + season},
		{season, ""},
		{season, "?seasonId=" + season},
		{season, "?SeasonId=" + series},
		{series, "?SeasonId=" + season},
	} {
		r := showPathRequest("/Shows/" + tc.path + "/Episodes" + tc.query)
		r.SetPathValue("seriesId", tc.path)
		w := httptest.NewRecorder()
		app.handleShowsEpisodes(w, r)
		var got struct {
			Items            []struct{ Type, SeriesId, SeasonId string }
			TotalRecordCount int
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.TotalRecordCount != 1 || len(got.Items) != 1 || got.Items[0].Type != "Episode" || got.Items[0].SeriesId != series || got.Items[0].SeasonId != season {
			t.Fatalf("incorrect episode list %d: %s", w.Code, w.Body)
		}
	}
	if lookups.Load() != 1 {
		t.Fatalf("season metadata lookups=%d want 1", lookups.Load())
	}
}

func TestUniqueSeasonCandidateStillConfirmsSeriesParent(t *testing.T) {
	var lookups atomic.Int32
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/up/Items/s2" {
			t.Errorf("unexpected lookup: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		lookups.Add(1)
		_, _ = io.WriteString(w, `{"Id":"s2","Type":"Season","SeriesId":"different-series"}`)
	})
	season := app.IDStore.GetOrCreateVirtualID("s2", "catalog")
	inst := seriesInstance{ServerID: "catalog", OriginalID: "series", Client: app.Upstream.ClientByID("catalog")}
	_, skip, err := app.showInstanceQuery(context.Background(), nil, inst, []seriesInstance{inst}, url.Values{"SeasonId": {season}}, newCatalogRequestBudget())
	if err != nil || !skip {
		t.Fatalf("unconfirmed season owner must be skipped: skip=%v error=%v", skip, err)
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("season parent lookup count=%d want 1", got)
	}
}

func TestShowSeasonIdentityUsesPageInstance(t *testing.T) {
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Items":
			_, _ = io.WriteString(w, `{"Items":[{"Id":"series","Type":"Series","Name":"Show"}]}`)
		case "/Shows/series/Seasons":
			_, _ = io.WriteString(w, `{"Items":[{"Id":"s2","IndexNumber":2}],"TotalRecordCount":1}`)
		default:
			t.Errorf("unexpected lookup: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	series := app.IDStore.GetOrCreateVirtualID("series", "catalog")
	r := showPathRequest("/Shows/" + series + "/Seasons")
	r.SetPathValue("seriesId", series)
	w := httptest.NewRecorder()
	app.handleShowsSeasons(w, r)
	var got struct {
		Items []struct {
			Type     string
			SeriesId string
		}
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got.Items) != 1 || got.Items[0].Type != "Season" || got.Items[0].SeriesId != series {
		t.Fatalf("season identity was not normalized to its page instance: %d %s", w.Code, w.Body)
	}
	if matches, known := app.IDStore.resourceParentMatches("season", "catalog", "s2", "series"); !matches || !known {
		t.Fatalf("season parent relation not registered from the page instance: match=%v known=%v", matches, known)
	}
}

func TestCollectShowPagesFiltersMismatchedEpisodeIdentity(t *testing.T) {
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Shows/series/Episodes" || r.URL.Query().Get("SeasonId") != "season-physical" {
			t.Errorf("unexpected episode request: %s?%s", r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"Items":[
			{"Id":"wrong-series","Type":"Episode","SeriesId":"other-series","SeasonId":"season-physical","ParentIndexNumber":1,"IndexNumber":1},
			{"Id":"wrong-type","Type":"Season","SeriesId":"series","SeasonId":"season-physical","ParentIndexNumber":1,"IndexNumber":2},
			{"Id":"wrong-season","Type":"Episode","SeriesId":"series","SeasonId":"other-season","ParentIndexNumber":1,"IndexNumber":3},
			{"Id":"missing-identity","ParentIndexNumber":1,"IndexNumber":4}
		],"TotalRecordCount":4}`)
	})
	series := app.IDStore.GetOrCreateVirtualID("series", "catalog")
	season := app.IDStore.GetOrCreateVirtualID("season-physical", "catalog")
	app.IDStore.RegisterResourceParent("season", "catalog", "season-physical", "series")
	inst := seriesInstance{ServerID: "catalog", OriginalID: "series", Client: app.Upstream.ClientByID("catalog")}
	r := showPathRequest("/Shows/" + series + "/Episodes?SeasonId=" + url.QueryEscape(season))
	pages, _ := app.collectShowPages(r, []seriesInstance{inst}, "Episodes", r.URL.Query())
	if len(pages) != 1 || len(pages[0].rows) != 1 {
		t.Fatalf("filtered page rows=%d, want one kept row: %#v", len(pages), pages)
	}
	kept := pages[0].rows[0]
	if itemText(kept, "Id") != "missing-identity" || itemText(kept, "Type") != "Episode" || itemText(kept, "SeriesId") != "series" || itemText(kept, "SeasonId") != "season-physical" {
		t.Fatalf("missing identity fields were not filled from the page query: %#v", kept)
	}
	batch := app.IDStore.beginWriteBatch()
	app.registerShowIdentities(pages[0].rows, inst.ServerID, true, map[string]string{}, batch)
	batch.commit()
	for _, id := range []string{"wrong-series", "wrong-type", "wrong-season"} {
		if got := app.IDStore.existingVirtualID(id, "catalog"); got != "" {
			t.Errorf("filtered episode %q was mapped to %q", id, got)
		}
	}
	if got := app.IDStore.existingVirtualID("missing-identity", "catalog"); got == "" {
		t.Fatal("valid row with missing identity fields did not reach identity registration")
	}
}

func TestEpisodesIgnoreUnmappedCopy(t *testing.T) {
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected lookup"); w.WriteHeader(404) })
	season := app.IDStore.GetOrCreateVirtualID("s2", "catalog")
	inst := seriesInstance{ServerID: "second", OriginalID: "other", Client: &UpstreamClient{ID: "second"}}
	_, skip, err := app.showInstanceQuery(context.Background(), nil, inst, []seriesInstance{inst}, url.Values{"SeasonId": {season}}, newCatalogRequestBudget())
	if err != nil || !skip {
		t.Fatalf("unmapped copy must not return all seasons: skip=%v error=%v", skip, err)
	}
}

func TestUserEpisodeContainerReadFailure(t *testing.T) {
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	parent := app.IDStore.GetOrCreateVirtualID("s2", "catalog")
	r := showPathRequest("/Users/viewer/Items?IncludeItemTypes=Episode&ParentId=" + parent)
	r.SetPathValue("userId", "viewer")
	w := httptest.NewRecorder()
	app.handleUserItems(w, r)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("unconfirmed episode list must be retryable, got %d: %s", w.Code, w.Body)
	}
}

func TestGenericItemFallsBackOnlyForUnsupportedRoute(t *testing.T) {
	var scoped atomic.Int32
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("UserId") != "up" {
			t.Error("wrong viewer")
		}
		switch r.URL.Path {
		case "/Items/s2":
			w.WriteHeader(404)
		case "/Items/denied":
			w.WriteHeader(403)
		case "/Users/up/Items/s2":
			scoped.Add(1)
			_, _ = io.WriteString(w, `{"Id":"s2","Type":"Season","SeriesId":"series"}`)
		default:
			t.Errorf("unexpected lookup: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	for _, id := range []string{"s2", "denied"} {
		vid := app.IDStore.GetOrCreateVirtualID(id, "catalog")
		r := showPathRequest("/Items/" + vid + "?userId=viewer")
		r.SetPathValue("itemId", vid)
		w := httptest.NewRecorder()
		app.handleItemByID(w, r)
		if (w.Code == 200) != (id == "s2") {
			t.Fatalf("detail %s: %d %s", id, w.Code, w.Body)
		}
	}
	if scoped.Load() != 1 {
		t.Fatalf("expected one user-scoped retry, got %d", scoped.Load())
	}
}
