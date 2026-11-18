package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// seriesIdentityUpstream is a synthetic Emby upstream for the series identity
// resolver. It serves the two content endpoints the resolver depends on and
// records every request path and query, so a test can assert that the batched
// parent-series query and the provider discovery query actually happened.
type seriesIdentityUpstream struct {
	userID string

	mu       sync.Mutex
	paths    []string
	queries  []url.Values
	series   map[string]map[string]any
	episodes map[string][]map[string]any
	list     []map[string]any
	// discovered is what an AnyProviderIdEquals query returns.
	discovered []map[string]any
	// extraRows are appended to every metadata response regardless of Ids,
	// modelling an upstream that ignores Ids and returns unrelated rows.
	extraRows []map[string]any
	// failMetadata makes the batched parent-series query fail.
	failMetadata bool
}

func newSeriesIdentityUpstream(userID string) *seriesIdentityUpstream {
	return &seriesIdentityUpstream{
		userID:   userID,
		series:   map[string]map[string]any{},
		episodes: map[string][]map[string]any{},
	}
}

func (u *seriesIdentityUpstream) start(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.record(r)
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			writeJSON(w, http.StatusOK, map[string]any{
				"AccessToken": "tok-" + u.userID,
				"User":        map[string]any{"Id": u.userID, "Name": u.userID},
			})
		case strings.HasSuffix(r.URL.Path, "/System/Info/Public"):
			writeJSON(w, http.StatusOK, map[string]any{"Id": "srv-" + u.userID, "ServerName": u.userID})
		case r.URL.Path == "/Items":
			u.serveMetadata(w, r)
		case strings.HasSuffix(r.URL.Path, "/Users/"+u.userID+"/Items"):
			if r.URL.Query().Get("AnyProviderIdEquals") != "" {
				u.mu.Lock()
				discovered := append([]map[string]any(nil), u.discovered...)
				u.mu.Unlock()
				writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(discovered), "TotalRecordCount": len(discovered)})
				return
			}
			u.mu.Lock()
			list := append([]map[string]any(nil), u.list...)
			u.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(list), "TotalRecordCount": len(list), "StartIndex": 0})
		case strings.HasPrefix(r.URL.Path, "/Shows/") && strings.HasSuffix(r.URL.Path, "/Episodes"):
			trimmed := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/Shows/"), "/Episodes")
			seriesID, _ := url.PathUnescape(trimmed)
			u.mu.Lock()
			episodes := append([]map[string]any(nil), u.episodes[seriesID]...)
			u.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(episodes), "TotalRecordCount": len(episodes)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (u *seriesIdentityUpstream) record(r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.paths = append(u.paths, r.URL.Path)
	u.queries = append(u.queries, cloneValues(r.URL.Query()))
}

func (u *seriesIdentityUpstream) serveMetadata(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	fail := u.failMetadata
	extra := append([]map[string]any(nil), u.extraRows...)
	series := map[string]map[string]any{}
	for id, item := range u.series {
		series[id] = item
	}
	u.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	items := []map[string]any{}
	for _, id := range strings.Split(r.URL.Query().Get("Ids"), ",") {
		id = strings.TrimSpace(id)
		if item, ok := series[id]; ok {
			items = append(items, item)
		}
	}
	items = append(items, extra...)
	writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(items), "TotalRecordCount": len(items), "StartIndex": 0})
}

// metadataQueries returns the batched parent-series queries (GET /Items).
func (u *seriesIdentityUpstream) metadataQueries() []url.Values {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]url.Values, 0)
	for i, path := range u.paths {
		if path == "/Items" {
			out = append(out, cloneValues(u.queries[i]))
		}
	}
	return out
}

// discoveryQueries returns the provider-id discovery queries.
func (u *seriesIdentityUpstream) discoveryQueries() []url.Values {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]url.Values, 0)
	for i, path := range u.paths {
		if path != "/Items" && strings.HasSuffix(path, "/Items") && u.queries[i].Get("AnyProviderIdEquals") != "" {
			out = append(out, cloneValues(u.queries[i]))
		}
	}
	return out
}

// showPaths returns the recorded /Shows/{id}/... paths.
func (u *seriesIdentityUpstream) showPaths() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]string, 0)
	for _, path := range u.paths {
		if strings.HasPrefix(path, "/Shows/") {
			out = append(out, path)
		}
	}
	return out
}

// seriesIdentityEpisodes keeps only Episode rows. The resolver also consumes
// Series rows, which the merge loop may merge as well, so counting by type keeps
// the assertions about episode copies unambiguous.
func seriesIdentityEpisodes(items []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if typ, _ := item["Type"].(string); typ == "Episode" {
			out = append(out, item)
		}
	}
	return out
}

func seriesIdentityEpisodesPayload(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal items payload: %v", err)
	}
	return seriesIdentityEpisodes(asItems(payload))
}

func seriesIdentityServerID(t *testing.T, app *App, upstreamUserID string) string {
	t.Helper()
	for _, client := range app.Upstream.Clients() {
		if client.authSnapshot().UserID == upstreamUserID {
			return client.ID
		}
	}
	t.Fatalf("no upstream client for user %q", upstreamUserID)
	return ""
}

func seriesIdentityContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func seriesIdentityAdminContext() *RequestContext {
	return &RequestContext{ProxyUser: &tokenInfo{UserID: "admin-user", Role: "admin"}}
}

// seriesIdentityCaseResults builds one server's result: one Episode plus the
// Series DTO the same response already carries. The resolver reuses the Series
// row, so a judgement test needs no upstream at all.
func seriesIdentityCaseResults(prefix string, inputs ...seriesIdentityFactsInput) []upstreamItemsResult {
	results := make([]upstreamItemsResult, 0, len(inputs))
	for i, input := range inputs {
		series := input.series
		seriesID, _ := series["Id"].(string)
		seriesName, _ := series["Name"].(string)
		episode := s7Episode(fmt.Sprintf("%s-ep-%d", prefix, i), seriesID, seriesName, 1, 1)
		results = append(results, upstreamItemsResult{
			ServerID: input.serverID,
			Items:    []map[string]any{episode, series},
			Complete: true,
		})
	}
	return results
}

type seriesIdentityFactsInput struct {
	serverID string
	series   map[string]any
}

func TestSeriesIdentityMergesEpisodeCopiesAcrossServers(t *testing.T) {
	first := newSeriesIdentityUpstream("user-a")
	second := newSeriesIdentityUpstream("user-b")
	first.list = []map[string]any{s7Episode("ep-a", "series-a", "The Show", 1, 1)}
	second.list = []map[string]any{s7Episode("ep-b", "series-b", "The Show", 1, 1)}
	first.series["series-a"] = s7Movie("series-a", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})
	second.series["series-b"] = s7Movie("series-b", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})
	firstServer, secondServer := first.start(t), second.start(t)

	withTempAppConfig(t, twoUpstreamConfig(firstServer.URL, secondServer.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodGet, "/Users/"+app.Auth.ProxyUserID()+"/Items?Limit=100", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("items status = %d, body=%s", rr.Code, rr.Body.String())
		}
		episodes := seriesIdentityEpisodesPayload(t, rr.Body.Bytes())
		if len(episodes) != 1 {
			t.Fatalf("merged episodes = %d, want 1; body=%s", len(episodes), rr.Body.String())
		}

		episodeVirtualID, _ := episodes[0]["Id"].(string)
		resolved := app.IDStore.ResolveVirtualID(episodeVirtualID)
		if resolved == nil {
			t.Fatalf("merged episode id %q is not a virtual id", episodeVirtualID)
		}
		secondServerID := seriesIdentityServerID(t, app, "user-b")
		if len(resolved.OtherInstances) != 1 || resolved.OtherInstances[0].ServerID != secondServerID || resolved.OtherInstances[0].OriginalID != "ep-b" {
			t.Fatalf("episode instances = %#v, want the second server's copy", resolved.OtherInstances)
		}

		firstServerID := seriesIdentityServerID(t, app, "user-a")
		seriesA := app.IDStore.GetOrCreateVirtualID("series-a", firstServerID)
		seriesB := app.IDStore.GetOrCreateVirtualID("series-b", secondServerID)
		if seriesA == seriesB {
			t.Fatalf("series aliases collapsed into one virtual id %q; each physical copy keeps its own public id", seriesA)
		}
		aliasesA := app.IDStore.AliasVirtualIDs(seriesA)
		aliasesB := app.IDStore.AliasVirtualIDs(seriesB)
		// AliasVirtualIDs returns the whole family including the queried ID.
		if !seriesIdentityContains(aliasesA, seriesB) || !seriesIdentityContains(aliasesB, seriesA) {
			t.Fatalf("series alias families do not link both copies: A=%v B=%v", aliasesA, aliasesB)
		}
		if len(aliasesA) != 2 || len(aliasesB) != 2 {
			t.Fatalf("series family sizes = %d/%d, want 2 from either member", len(aliasesA), len(aliasesB))
		}
		additionalRows := len(app.IDStore.ResolveVirtualID(seriesA).OtherInstances) + len(app.IDStore.ResolveVirtualID(seriesB).OtherInstances)
		if additionalRows != 2 {
			t.Fatalf("series additional-instance rows = %d, want 2 (one per direction)", additionalRows)
		}

		queries := first.metadataQueries()
		if len(queries) != 1 {
			t.Fatalf("first upstream parent-series queries = %d, want 1", len(queries))
		}
		if got := queries[0].Get("Ids"); got != "series-a" {
			t.Fatalf("first upstream Ids query = %q, want series-a", got)
		}
		if got := queries[0].Get("EnableTotalRecordCount"); got != "false" {
			t.Fatalf("first upstream EnableTotalRecordCount = %q, want false", got)
		}
		fields := queries[0].Get("Fields")
		for _, want := range []string{"ProviderIds", "ProductionYear", "Name", "Type"} {
			if !strings.Contains(fields, want) {
				t.Fatalf("first upstream Fields = %q, want %s", fields, want)
			}
		}
		secondQueries := second.metadataQueries()
		if len(secondQueries) != 1 || secondQueries[0].Get("Ids") != "series-b" {
			t.Fatalf("second upstream parent-series queries = %#v, want one Ids=series-b query", secondQueries)
		}
	})
}

func TestSeriesIdentityJudgementTable(t *testing.T) {
	withTempAppConfig(t, "server:\n  port: 8096\n  name: TestServer\nadmin:\n  username: admin\n  password: secret\nupstream: []\n", func(app *App, _ http.Handler) {
		cases := []struct {
			name  string
			left  map[string]any
			right map[string]any
			third map[string]any // nil unless the case needs a third server
			want  int
		}{
			{
				name:  "same tmdb id joins the two copies",
				left:  s7Movie("x", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"}),
				right: s7Movie("y", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"}),
				want:  1,
			},
			{
				name:  "same provider id wins over a different display name",
				left:  s7Movie("x", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"}),
				right: s7Movie("y", "Series", "Localised Title", 2020, map[string]any{"Tmdb": "42"}),
				want:  1,
			},
			{
				name:  "conflicting tmdb ids stay separate",
				left:  s7Movie("x", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"}),
				right: s7Movie("y", "Series", "The Show", 2020, map[string]any{"Tmdb": "43"}),
				want:  2,
			},
			{
				name:  "same name and year without providers joins on the title fallback",
				left:  s7Movie("x", "Series", "The Show", 2020, nil),
				right: s7Movie("y", "Series", "The Show", 2020, nil),
				want:  1,
			},
			{
				name:  "same name with different years stays separate",
				left:  s7Movie("x", "Series", "The Show", 2020, nil),
				right: s7Movie("y", "Series", "The Show", 2021, nil),
				want:  2,
			},
			{
				name:  "same numeric id in different provider namespaces stays separate",
				left:  s7Movie("x", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"}),
				right: s7Movie("y", "Series", "The Show", 2020, map[string]any{"Tvdb": "42"}),
				want:  2,
			},
			{
				name:  "one-sided providers still use the existing title fallback",
				left:  s7Movie("x", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"}),
				right: s7Movie("y", "Series", "The Show", 2020, nil),
				want:  1,
			},
			{
				name:  "different provider namespaces can be joined by a verified middle copy",
				left:  s7Movie("x", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"}),
				right: s7Movie("y", "Series", "The Show", 2020, map[string]any{"Tmdb": "42", "Imdb": "tt111"}),
				third: s7Movie("z", "Series", "The Show", 2020, map[string]any{"Imdb": "tt111"}),
				want:  1,
			},
			{
				name:  "strong evidence conflict is not bridged by a middle copy",
				left:  s7Movie("x", "Series", "The Show", 2020, map[string]any{"Tmdb": "42", "Tvdb": "10"}),
				right: s7Movie("y", "Series", "The Show", 2020, map[string]any{"Tmdb": "42", "Imdb": "tt111"}),
				third: s7Movie("z", "Series", "The Show", 2020, map[string]any{"Imdb": "tt111", "Tvdb": "11"}),
				want:  2,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				prefix := strings.NewReplacer(" ", "-", ",", "").Replace(tc.name)
				for _, item := range []map[string]any{tc.left, tc.right, tc.third} {
					if item == nil {
						continue
					}
					originalID, _ := item["Id"].(string)
					item["Id"] = prefix + "-" + originalID
				}
				inputs := []seriesIdentityFactsInput{
					{serverID: "srv-left", series: tc.left},
					{serverID: "srv-right", series: tc.right},
				}
				if tc.third != nil {
					inputs = append(inputs, seriesIdentityFactsInput{serverID: "srv-third", series: tc.third})
				}
				results := seriesIdentityCaseResults(prefix, inputs...)
				resolution := app.ensureEpisodeSeriesIdentities(context.Background(), seriesIdentityAdminContext(), results, newCatalogRequestBudget())
				if !resolution.ParentFactsComplete {
					t.Fatalf("parent facts incomplete although every Series row was in the response: %#v", resolution)
				}
				merged := app.mergeRoundRobinItems(results, app.Auth.ProxyUserID())
				if got := len(seriesIdentityEpisodes(merged)); got != tc.want {
					t.Fatalf("merged episodes = %d, want %d (merged=%#v)", got, tc.want, merged)
				}
			})
		}
	})
}

func TestSeriesIdentitySkipsMetadataWithoutEpisodeCandidates(t *testing.T) {
	first := newSeriesIdentityUpstream("user-a")
	second := newSeriesIdentityUpstream("user-b")
	first.list = []map[string]any{{"Id": "movie-a", "Type": "Movie", "Name": "Film A", "ProductionYear": 2020}}
	second.list = []map[string]any{{"Id": "movie-b", "Type": "Movie", "Name": "Film B", "ProductionYear": 2021}}
	firstServer, secondServer := first.start(t), second.start(t)

	withTempAppConfig(t, twoUpstreamConfig(firstServer.URL, secondServer.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodGet, "/Users/"+app.Auth.ProxyUserID()+"/Items?Limit=100", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("items status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if got := len(asItems(mustUnmarshalItems(t, rr.Body.Bytes()))); got != 2 {
			t.Fatalf("merged movies = %d, want 2", got)
		}
		if queries := first.metadataQueries(); len(queries) != 0 {
			t.Fatalf("first upstream parent-series queries = %d, want 0 without Episode candidates", len(queries))
		}
		if queries := second.metadataQueries(); len(queries) != 0 {
			t.Fatalf("second upstream parent-series queries = %d, want 0 without Episode candidates", len(queries))
		}
	})
}

func mustUnmarshalItems(t *testing.T, body []byte) any {
	t.Helper()
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return payload
}

func TestSeriesIdentityIgnoresUnrequestedAndWrongTypeRows(t *testing.T) {
	first := newSeriesIdentityUpstream("user-a")
	second := newSeriesIdentityUpstream("user-b")
	first.list = []map[string]any{s7Episode("ep-a", "series-a", "The Show", 1, 1)}
	second.list = []map[string]any{s7Episode("ep-b", "series-b", "The Show", 1, 1)}
	// The requested id comes back with the wrong type: it must not become a fact.
	first.series["series-a"] = s7Movie("series-a", "Movie", "The Show", 2020, map[string]any{"Tmdb": "42"})
	// An unrequested Series row carries the matching provider id: if it were
	// accepted the episodes would merge, so a separate result proves it is not.
	first.extraRows = []map[string]any{s7Movie("ghost-series", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})}
	second.series["series-b"] = s7Movie("series-b", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})
	firstServer, secondServer := first.start(t), second.start(t)

	withTempAppConfig(t, twoUpstreamConfig(firstServer.URL, secondServer.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodGet, "/Users/"+app.Auth.ProxyUserID()+"/Items?Limit=100", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("items status = %d, body=%s", rr.Code, rr.Body.String())
		}
		episodes := seriesIdentityEpisodesPayload(t, rr.Body.Bytes())
		if len(episodes) != 2 {
			t.Fatalf("merged episodes = %d, want 2; body=%s", len(episodes), rr.Body.String())
		}
		if rr.Header().Get("X-EIO-Results-Incomplete") != "true" {
			t.Fatalf("missing incomplete marker for unconfirmed parent facts; header=%q", rr.Header().Get("X-EIO-Results-Incomplete"))
		}
		if app.IDStore.ContainsOriginalID("ghost-series") {
			t.Fatal("an unrequested Series row was registered as an identity")
		}
		firstServerID := seriesIdentityServerID(t, app, "user-a")
		seriesA := app.IDStore.GetOrCreateVirtualID("series-a", firstServerID)
		// AliasVirtualIDs includes the queried ID itself, so an unlinked series
		// resolves to exactly one member.
		if aliases := app.IDStore.AliasVirtualIDs(seriesA); len(aliases) != 1 {
			t.Fatalf("wrong-type parent row produced aliases: %v", aliases)
		}
	})
}

func TestSeriesIdentityMetadataFailureKeepsEpisodesSeparateAndMarksPartial(t *testing.T) {
	first := newSeriesIdentityUpstream("user-a")
	second := newSeriesIdentityUpstream("user-b")
	first.list = []map[string]any{s7Episode("ep-a", "series-a", "The Show", 1, 1)}
	second.list = []map[string]any{s7Episode("ep-b", "series-b", "The Show", 1, 1)}
	first.failMetadata = true
	second.failMetadata = true
	firstServer, secondServer := first.start(t), second.start(t)

	withTempAppConfig(t, twoUpstreamConfig(firstServer.URL, secondServer.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodGet, "/Users/"+app.Auth.ProxyUserID()+"/Items?Limit=100", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("items status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if episodes := seriesIdentityEpisodesPayload(t, rr.Body.Bytes()); len(episodes) != 2 {
			t.Fatalf("merged episodes = %d, want 2 when parent facts are unavailable; body=%s", len(episodes), rr.Body.String())
		}
		if rr.Header().Get("X-EIO-Results-Incomplete") != "true" {
			t.Fatalf("missing incomplete header; got %q", rr.Header().Get("X-EIO-Results-Incomplete"))
		}
		var payload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if payload["EioIncompleteResults"] != true {
			t.Fatalf("missing body-level incomplete marker: %#v", payload["EioIncompleteResults"])
		}
	})
}

func TestSeriesIdentityBudgetExhaustionMarksResolutionIncomplete(t *testing.T) {
	first := newSeriesIdentityUpstream("user-a")
	second := newSeriesIdentityUpstream("user-b")
	firstServer, secondServer := first.start(t), second.start(t)

	withTempAppConfig(t, twoUpstreamConfig(firstServer.URL, secondServer.URL), func(app *App, _ http.Handler) {
		firstServerID := seriesIdentityServerID(t, app, "user-a")
		secondServerID := seriesIdentityServerID(t, app, "user-b")
		results := []upstreamItemsResult{
			{ServerID: firstServerID, Items: []map[string]any{s7Episode("ep-a", "series-a", "The Show", 1, 1)}, Complete: true},
			{ServerID: secondServerID, Items: []map[string]any{s7Episode("ep-b", "series-b", "The Show", 1, 1)}, Complete: true},
		}
		exhausted := &catalogRequestBudget{}
		resolution := app.ensureEpisodeSeriesIdentities(context.Background(), seriesIdentityAdminContext(), results, exhausted)
		if resolution.ParentFactsComplete {
			t.Fatalf("parent facts reported complete with an exhausted budget: %#v", resolution)
		}
		if resolution.Reason != "budget" {
			t.Fatalf("reason = %q, want budget", resolution.Reason)
		}
		if queries := first.metadataQueries(); len(queries) != 0 {
			t.Fatalf("first upstream queried %d times without budget", len(queries))
		}
		if queries := second.metadataQueries(); len(queries) != 0 {
			t.Fatalf("second upstream queried %d times without budget", len(queries))
		}
		if got := len(seriesIdentityEpisodes(app.mergeRoundRobinItems(results, app.Auth.ProxyUserID()))); got != 2 {
			t.Fatalf("merged episodes = %d, want 2 without confirmed parent facts", got)
		}
	})
}

func TestSeriesIdentityRouteDiscoveryIncludesProviderCopy(t *testing.T) {
	first := newSeriesIdentityUpstream("user-a")
	second := newSeriesIdentityUpstream("user-b")
	first.series["series-a"] = s7Movie("series-a", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})
	first.episodes["series-a"] = []map[string]any{s7Episode("ep-a", "series-a", "The Show", 1, 1)}
	second.discovered = []map[string]any{s7Movie("series-b", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})}
	second.episodes["series-b"] = []map[string]any{s7Episode("ep-b", "series-b", "The Show", 1, 2)}
	firstServer, secondServer := first.start(t), second.start(t)

	withTempAppConfig(t, twoUpstreamConfig(firstServer.URL, secondServer.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		firstServerID := seriesIdentityServerID(t, app, "user-a")
		virtualSeries := app.IDStore.GetOrCreateVirtualID("series-a", firstServerID)
		rr := doJSONRequest(t, handler, http.MethodGet, "/Shows/"+virtualSeries+"/Episodes?Limit=100", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("episodes status = %d, body=%s", rr.Code, rr.Body.String())
		}
		episodes := seriesIdentityEpisodesPayload(t, rr.Body.Bytes())
		if len(episodes) != 2 {
			t.Fatalf("episodes = %d, want one from each server; body=%s", len(episodes), rr.Body.String())
		}
		coordinates := map[string]bool{}
		for _, episode := range episodes {
			season, _ := numericInt(episode["ParentIndexNumber"])
			number, _ := numericInt(episode["IndexNumber"])
			coordinates[fmt.Sprintf("%d:%d", season, number)] = true
		}
		if !coordinates["1:1"] || !coordinates["1:2"] {
			t.Fatalf("episode coordinates = %v, want both servers' episodes", coordinates)
		}

		discovery := second.discoveryQueries()
		if len(discovery) != 1 {
			t.Fatalf("discovery queries = %d, want 1 on the second server", len(discovery))
		}
		if got := discovery[0].Get("AnyProviderIdEquals"); got != "tmdb.42" {
			t.Fatalf("discovery AnyProviderIdEquals = %q, want tmdb.42", got)
		}
		if got := discovery[0].Get("IncludeItemTypes"); got != "Series" {
			t.Fatalf("discovery IncludeItemTypes = %q, want Series", got)
		}
		if got := discovery[0].Get("Recursive"); got != "true" {
			t.Fatalf("discovery Recursive = %q, want true", got)
		}
		if got := discovery[0].Get("Limit"); got != "100" {
			t.Fatalf("discovery Limit = %q, want 100", got)
		}
		found := false
		for _, path := range second.showPaths() {
			if strings.HasSuffix(path, "/Shows/series-b/Episodes") {
				found = true
			}
		}
		if !found {
			t.Fatalf("second server episodes were never requested: %v", second.showPaths())
		}
		secondServerID := seriesIdentityServerID(t, app, "user-b")
		seriesA := app.IDStore.GetOrCreateVirtualID("series-a", firstServerID)
		seriesB := app.IDStore.GetOrCreateVirtualID("series-b", secondServerID)
		if !seriesIdentityContains(app.IDStore.AliasVirtualIDs(seriesA), seriesB) {
			t.Fatalf("discovered copy was not registered: A=%v B=%v", app.IDStore.AliasVirtualIDs(seriesA), app.IDStore.AliasVirtualIDs(seriesB))
		}
	})
}

func TestReviewSixDiscoveryDoesNotStopAtTwoKnownCopies(t *testing.T) {
	left, middle, right := newSeriesIdentityUpstream("user-a"), newSeriesIdentityUpstream("user-b"), newSeriesIdentityUpstream("user-c")
	seriesA := map[string]any{"Id": "series-a", "Type": "Series", "Name": "Same", "ProductionYear": 2020, "ProviderIds": map[string]any{"Tvdb": "42"}}
	seriesB := map[string]any{"Id": "series-b", "Type": "Series", "Name": "Same", "ProductionYear": 2020, "ProviderIds": map[string]any{"Tvdb": "42"}}
	seriesC := map[string]any{"Id": "series-c", "Type": "Series", "Name": "Same", "ProductionYear": 2020, "ProviderIds": map[string]any{"Tvdb": "42"}}
	left.series["series-a"] = seriesA
	middle.series["series-b"] = seriesB
	right.discovered = []map[string]any{seriesC}
	s1, s2, s3 := left.start(t), middle.start(t), right.start(t)
	config := dualUpstreamConfig(s1.URL, s2.URL) + fmt.Sprintf("  - name: C\n    url: %q\n    username: u3\n    password: p3\n", s3.URL)
	withTempAppConfig(t, config, func(a *App, _ http.Handler) {
		first := seriesIdentityServerID(t, a, "user-a")
		second := seriesIdentityServerID(t, a, "user-b")
		peer := seriesIdentityServerID(t, a, "user-c")
		v := a.IDStore.GetOrCreateVirtualID("series-a", first)
		a.IDStore.AssociateAdditionalInstance(v, "series-b", second)
		result := a.ensureSeriesRouteIdentity(context.Background(), seriesIdentityAdminContext(), v, newCatalogRequestBudget())
		found := false
		for _, instance := range a.IDStore.PhysicalInstances(v) {
			if instance.ServerID == peer && instance.OriginalID == "series-c" {
				found = true
			}
		}
		if !found {
			t.Fatalf("third copy was never discovered despite complete=true: %+v", result)
		}
	})
}

func TestSeriesDiscoveryEvidenceSkipsRepeatedPeerScan(t *testing.T) {
	first := newSeriesIdentityUpstream("user-a")
	second := newSeriesIdentityUpstream("user-b")
	first.series["series-a"] = s7Movie("series-a", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})
	firstServer, secondServer := first.start(t), second.start(t)

	withTempAppConfig(t, twoUpstreamConfig(firstServer.URL, secondServer.URL), func(app *App, _ http.Handler) {
		firstServerID := seriesIdentityServerID(t, app, "user-a")
		virtualSeries := app.IDStore.GetOrCreateVirtualID("series-a", firstServerID)
		firstResolution := app.ensureSeriesRouteIdentity(context.Background(), seriesIdentityAdminContext(), virtualSeries, newCatalogRequestBudget())
		if !firstResolution.ParentFactsComplete || !firstResolution.DiscoveryComplete {
			t.Fatalf("first resolution = %#v, want a conclusive search with no copy on the peer", firstResolution)
		}
		if queries := second.discoveryQueries(); len(queries) != 1 {
			t.Fatalf("peer discovery queries = %d, want 1", len(queries))
		}
		// The same family and content view must reuse the stored negative
		// evidence instead of asking the peer again (review R6).
		secondResolution := app.ensureSeriesRouteIdentity(context.Background(), seriesIdentityAdminContext(), virtualSeries, newCatalogRequestBudget())
		if !secondResolution.DiscoveryComplete || secondResolution.Reason != "ok" {
			t.Fatalf("second resolution = %#v, want the cached conclusive search", secondResolution)
		}
		if queries := second.discoveryQueries(); len(queries) != 1 {
			t.Fatalf("peer discovery queries = %d after a cached resolution, want still 1", len(queries))
		}
	})
}

func TestSeriesIdentityLinksSeriesRowsAlreadyInResponse(t *testing.T) {
	withTempAppConfig(t, "server:\n  port: 8096\n  name: TestServer\nadmin:\n  username: admin\n  password: secret\nupstream: []\n", func(app *App, _ http.Handler) {
		results := []upstreamItemsResult{
			{ServerID: "srv-left", Items: []map[string]any{s7Movie("series-a", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})}, Complete: true},
			{ServerID: "srv-right", Items: []map[string]any{s7Movie("series-b", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})}, Complete: true},
		}
		resolution := app.ensureEpisodeSeriesIdentities(context.Background(), seriesIdentityAdminContext(), results, newCatalogRequestBudget())
		if !resolution.ParentFactsComplete || !resolution.DiscoveryComplete {
			t.Fatalf("resolution = %#v, want a complete result from the Series rows already in the response", resolution)
		}
		seriesA := app.IDStore.GetOrCreateVirtualID("series-a", "srv-left")
		seriesB := app.IDStore.GetOrCreateVirtualID("series-b", "srv-right")
		if seriesA == seriesB {
			t.Fatalf("series rows collapsed into one virtual id %q", seriesA)
		}
		if !seriesIdentityContains(app.IDStore.AliasVirtualIDs(seriesA), seriesB) {
			t.Fatalf("Series rows already in the response were not linked: %v", app.IDStore.AliasVirtualIDs(seriesA))
		}
	})
}

func TestSeriesIdentityDiscoveryFullPageLeavesDiscoveryIncomplete(t *testing.T) {
	first := newSeriesIdentityUpstream("user-a")
	second := newSeriesIdentityUpstream("user-b")
	first.series["series-a"] = s7Movie("series-a", "Series", "The Show", 2020, map[string]any{"Tmdb": "42"})
	// A full discovery page is a truncated view, never proof that no other copy
	// exists, so the completion flag must stay false.
	rows := make([]map[string]any, 0, seriesIdentityDiscoveryPageSize)
	for i := 0; i < seriesIdentityDiscoveryPageSize; i++ {
		rows = append(rows, s7Movie(fmt.Sprintf("other-%d", i), "Series", fmt.Sprintf("Other %d", i), 2020, map[string]any{"Tmdb": fmt.Sprintf("%d", 1000+i)}))
	}
	second.discovered = rows
	firstServer, secondServer := first.start(t), second.start(t)

	withTempAppConfig(t, twoUpstreamConfig(firstServer.URL, secondServer.URL), func(app *App, _ http.Handler) {
		firstServerID := seriesIdentityServerID(t, app, "user-a")
		virtualSeries := app.IDStore.GetOrCreateVirtualID("series-a", firstServerID)
		resolution := app.ensureSeriesRouteIdentity(context.Background(), seriesIdentityAdminContext(), virtualSeries, newCatalogRequestBudget())
		if !resolution.ParentFactsComplete {
			t.Fatalf("parent facts incomplete although the series row was returned: %#v", resolution)
		}
		if resolution.DiscoveryComplete {
			t.Fatalf("a full discovery page was reported as a complete search: %#v", resolution)
		}
		if resolution.Reason != "truncated" {
			t.Fatalf("reason = %q, want truncated", resolution.Reason)
		}
		if queries := second.discoveryQueries(); len(queries) != 1 {
			t.Fatalf("second server discovery queries = %d, want 1", len(queries))
		}
	})
}

func TestSeriesMetadataCacheNegativeTTLAndBounds(t *testing.T) {
	var cache seriesMetadataCache
	now := time.Now()
	cache.store("positive", dedupFacts{typ: "Series", name: "the show"}, seriesMetadataCachePositive, now)
	if entry, ok := cache.lookup("positive", now.Add(9*time.Minute)); !ok || entry.status != seriesMetadataCachePositive {
		t.Fatalf("positive entry missing inside its TTL: ok=%v entry=%#v", ok, entry)
	}
	if _, ok := cache.lookup("positive", now.Add(11*time.Minute)); ok {
		t.Fatal("positive entry outlived the ten minute TTL")
	}
	cache.store("negative", dedupFacts{}, seriesMetadataCacheNegative, now)
	if _, ok := cache.lookup("negative", now.Add(16*time.Second)); ok {
		t.Fatal("negative entry outlived the fifteen second TTL")
	}

	var bounded seriesMetadataCache
	large := strings.Repeat("x", 8192)
	for i := 0; i < 2000; i++ {
		bounded.store(fmt.Sprintf("large-%d", i), dedupFacts{typ: "Series", name: large}, seriesMetadataCachePositive, now)
	}
	bounded.mu.Lock()
	entries, size := len(bounded.entries), bounded.bytes
	bounded.mu.Unlock()
	if size > seriesMetadataCacheMaxBytes {
		t.Fatalf("cache bytes = %d, want <= %d", size, seriesMetadataCacheMaxBytes)
	}
	if entries >= 2000 {
		t.Fatalf("cache kept all %d large entries; the byte budget did not evict", entries)
	}

	var capped seriesMetadataCache
	for i := 0; i < seriesMetadataCacheMaxEntries+50; i++ {
		capped.store(fmt.Sprintf("small-%d", i), dedupFacts{typ: "Series", name: "n"}, seriesMetadataCachePositive, now)
	}
	capped.mu.Lock()
	count := len(capped.entries)
	capped.mu.Unlock()
	if count > seriesMetadataCacheMaxEntries {
		t.Fatalf("cache entries = %d, want <= %d", count, seriesMetadataCacheMaxEntries)
	}
}
