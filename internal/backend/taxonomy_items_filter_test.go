package backend

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// G2 验收：普通 GET /Items 上的分类过滤（PersonIds/StudioIds/ArtistIds 等）
// 必须按服务器翻译后进入有界目录扫描，而不是被当作资源锚点退回双服 400 歧义，
// 也不是被当作闭合媒体 ID 批次而把一页作品标成完整集合。

// taxonomyItemsConfig 生成测试配置。pagedUpstreams 标记哪些上游是窄窗口分页
// 上游（pagedScan），用来验证同一人物的作品跨多批分页被完整收集。
func taxonomyItemsConfig(globalTimeoutMS int, pagedUpstreams map[int]bool, upstreamURLs ...string) string {
	var b strings.Builder
	b.WriteString("server:\n  port: 8096\n")
	b.WriteString("  name: \"Compat Server\"\n  id: \"server-1\"\n\n")
	b.WriteString("admin:\n  username: \"admin\"\n  password: \"secret\"\n\n")
	b.WriteString("playback:\n  mode: \"proxy\"\n\n")
	b.WriteString("timeouts:\n  api: 30000\n")
	fmt.Fprintf(&b, "  global: %d\n", globalTimeoutMS)
	b.WriteString("  login: 10000\n  healthCheck: 10000\n  healthInterval: 60000\n\n")
	b.WriteString("proxies: []\nupstream:\n")
	for index, upstreamURL := range upstreamURLs {
		fmt.Fprintf(&b, "  - name: %q\n    url: %q\n    username: \"u%d\"\n    password: \"p%d\"\n",
			"S"+strconv.Itoa(index), upstreamURL, index+1, index+1)
		if pagedUpstreams[index] {
			b.WriteString("    pagedScan: true\n")
		}
	}
	return b.String()
}

// taxonomyRelationWork 造一条带分类关系字段（fixture 只保留给上游自己按过滤
// 条件筛选）的作品，例如 StudioIds/ArtistIds 的物理实体 ID。
func taxonomyRelationWork(id, name string, relations map[string][]string) map[string]any {
	item := map[string]any{
		"Id":             id,
		"Name":           name,
		"Type":           "Movie",
		"OfficialRating": "PG",
		"ProductionYear": float64(2020),
	}
	for filter, ids := range relations {
		values := make([]any, 0, len(ids))
		for _, id := range ids {
			values = append(values, id)
		}
		item["_"+strings.ToLower(filter)] = values
	}
	return item
}

// taxonomyItemsRequest 请求一个分类过滤的 Items 列表并返回解码后的 payload。
func taxonomyItemsRequest(t *testing.T, handler http.Handler, path, token string) (map[string]any, *httptestResponse) {
	t.Helper()
	rr := doJSONRequest(t, handler, http.MethodGet, path, nil, token)
	return compatDecode(t, rr.Body.Bytes()), &httptestResponse{code: rr.Code, header: rr.Header(), body: rr.Body.String()}
}

// httptestResponse 是测试里要一起断言的响应事实，避免把 recorder 传满各处。
type httptestResponse struct {
	code   int
	header http.Header
	body   string
}

func (r *httptestResponse) requireOK(t *testing.T, context string) {
	t.Helper()
	if r.code != http.StatusOK {
		t.Fatalf("%s status = %d, want 200; body=%s", context, r.code, r.body)
	}
}

func (r *httptestResponse) requireIncomplete(t *testing.T, context string) {
	t.Helper()
	if r.code != http.StatusOK {
		t.Fatalf("%s status = %d, want 200; body=%s", context, r.code, r.body)
	}
	if r.header.Get("X-EIO-Results-Incomplete") != "true" {
		t.Fatalf("%s was not marked incomplete: body=%s", context, r.body)
	}
}

func (r *httptestResponse) requireComplete(t *testing.T, context string) {
	t.Helper()
	if r.header.Get("X-EIO-Results-Incomplete") != "" {
		t.Fatalf("%s carried the incomplete header %q: body=%s", context, r.header.Get("X-EIO-Results-Incomplete"), r.body)
	}
}

func TestOrdinaryItemsTaxonomyFiltersUseBoundedScan(t *testing.T) {
	t.Run("single server returns the person's works", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.rootItems = []map[string]any{
			taxonomyWorkItem("w-1", "Work One", "person-a", "PG", 2020),
			taxonomyWorkItem("w-2", "Work Two", "person-a", "PG", 2021),
			taxonomyWorkItem("w-3", "Work Three", "person-a", "PG", 2022),
		}
		serverA := a.start(t)
		withTempAppConfig(t, taxonomyItemsConfig(15000, nil, serverA.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverAID := app.Upstream.Clients()[0].ID
			personID := app.IDStore.GetOrCreateVirtualID("person-a", serverAID)
			payload, response := taxonomyItemsRequest(t, handler,
				"/Items?PersonIds="+url.QueryEscape(personID)+"&Recursive=true&IncludeItemTypes=Movie&Limit=10&StartIndex=0", token)
			response.requireOK(t, "person works")
			if names := compatNames(payload); len(names) != 3 {
				t.Fatalf("person works names = %v, want the 3 works", names)
			}
			compatRequireCount(t, payload, "TotalRecordCount", 3)
			response.requireComplete(t, "person works")
			if round, _ := payload["EioBrowseId"].(string); round == "" {
				t.Fatalf("person works published no frozen round: %s", response.body)
			}
			// 上游只能看到这台服务器自己的原始人物 ID。
			requests := a.itemRequests()
			if len(requests) == 0 {
				t.Fatal("the upstream was never asked for the person's works")
			}
			if got := firstQueryValue(requests[0].query, "PersonIds"); got != "person-a" {
				t.Fatalf("upstream PersonIds = %q, want person-a (virtual ID must be translated)", got)
			}
		})
	})

	t.Run("two servers merge one person's works instead of 400 ambiguity", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.rootItems = []map[string]any{
			taxonomyWorkItem("w-a1", "Work A1", "person-a", "PG", 2020),
			taxonomyWorkItem("w-a2", "Work A2", "person-a", "PG", 2021),
		}
		b := newTaxonomyTestUpstream("b", "user-b")
		b.rootItems = []map[string]any{taxonomyWorkItem("w-b1", "Work B1", "person-b", "PG", 2022)}
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, taxonomyItemsConfig(15000, nil, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverAID := app.Upstream.Clients()[0].ID
			serverBID := app.Upstream.Clients()[1].ID
			personID := app.IDStore.GetOrCreateVirtualID("person-a", serverAID)
			app.IDStore.AssociateAdditionalInstance(personID, "person-b", serverBID)
			payload, response := taxonomyItemsRequest(t, handler,
				"/Items?PersonIds="+url.QueryEscape(personID)+"&Recursive=true&IncludeItemTypes=Movie&Limit=50", token)
			response.requireOK(t, "dual-server person works")
			if names := compatNames(payload); len(names) != 3 {
				t.Fatalf("dual-server person works names = %v, want the merged 3", names)
			}
			compatRequireCount(t, payload, "TotalRecordCount", 3)
			response.requireComplete(t, "dual-server person works")
			for _, tc := range []struct {
				upstream *taxonomyTestUpstream
				want     string
			}{{a, "person-a"}, {b, "person-b"}} {
				requests := tc.upstream.itemRequests()
				if len(requests) == 0 {
					t.Fatalf("upstream %q was never asked for its copy's works", tc.upstream.serverName)
				}
				if got := firstQueryValue(requests[0].query, "PersonIds"); got != tc.want {
					t.Fatalf("upstream %q PersonIds = %q, want %q", tc.upstream.serverName, got, tc.want)
				}
			}
		})
	})

	t.Run("a server without the mapping contributes nothing", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.rootItems = []map[string]any{
			taxonomyWorkItem("w-1", "Work One", "person-a", "PG", 2020),
			taxonomyWorkItem("w-2", "Work Two", "person-a", "PG", 2021),
		}
		b := newTaxonomyTestUpstream("b", "user-b")
		b.rootItems = []map[string]any{taxonomyWorkItem("w-other", "Unrelated Work", "someone-else", "PG", 2020)}
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, taxonomyItemsConfig(15000, nil, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverAID := app.Upstream.Clients()[0].ID
			personID := app.IDStore.GetOrCreateVirtualID("person-a", serverAID)
			payload, response := taxonomyItemsRequest(t, handler,
				"/Items?PersonIds="+url.QueryEscape(personID)+"&Recursive=true&IncludeItemTypes=Movie&Limit=50", token)
			response.requireOK(t, "person works without a second mapping")
			if names := compatNames(payload); len(names) != 2 {
				t.Fatalf("person works names = %v, want only the owning server's works", names)
			}
			compatRequireCount(t, payload, "TotalRecordCount", 2)
			response.requireComplete(t, "person works without a second mapping")
			// 没有映射的服务器必须按 complete-empty 跳过，绝不能删掉过滤条件去扫整库。
			if requests := b.itemRequests(); len(requests) != 0 {
				t.Fatalf("a server without the mapping was queried %d times", len(requests))
			}
		})
	})

	t.Run("paged upstream collects works across batches", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		for index := 0; index < 450; index++ {
			a.rootItems = append(a.rootItems, taxonomyWorkItem(
				fmt.Sprintf("w-%03d", index), fmt.Sprintf("Work %03d", index), "person-a", "PG", 2020))
		}
		serverA := a.start(t)
		withTempAppConfig(t, taxonomyItemsConfig(15000, map[int]bool{0: true}, serverA.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverAID := app.Upstream.Clients()[0].ID
			personID := app.IDStore.GetOrCreateVirtualID("person-a", serverAID)
			payload, response := taxonomyItemsRequest(t, handler,
				"/Items?PersonIds="+url.QueryEscape(personID)+"&Recursive=true&IncludeItemTypes=Movie&Limit=500", token)
			response.requireOK(t, "paged person works")
			if names := compatNames(payload); len(names) != 450 {
				t.Fatalf("paged person works names = %d, want all 450 across the batches", len(names))
			}
			compatRequireCount(t, payload, "TotalRecordCount", 450)
			response.requireComplete(t, "paged person works")
			offsets := make([]string, 0, 3)
			for _, request := range a.itemRequests() {
				offsets = append(offsets, firstQueryValue(request.query, "StartIndex"))
			}
			if strings.Join(offsets, ",") != "0,200,400" {
				t.Fatalf("paged scan offsets = %v, want 0,200,400", offsets)
			}
		})
	})

	t.Run("exhausted catalog budget is marked incomplete", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		visible := make([]map[string]any, 0, 102)
		for index := 0; index < 101; index++ {
			libraryID := fmt.Sprintf("lib-%03d", index)
			visible = append(visible, map[string]any{"Id": libraryID, "Name": libraryID, "Type": "CollectionFolder"})
			a.libraryItems[libraryID] = []map[string]any{
				taxonomyWorkItem("w-"+libraryID, "Work "+libraryID, "person-a", "PG", 2020),
			}
		}
		visible = append(visible, map[string]any{"Id": "lib-hidden", "Name": "Hidden", "Type": "CollectionFolder"})
		a.views = visible
		serverA := a.start(t)
		withTempAppConfig(t, taxonomyItemsConfig(15000, nil, serverA.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverAID := app.Upstream.Clients()[0].ID
			if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverAID, []string{"lib-hidden"}); err != nil {
				t.Fatalf("SetServerHidden: %v", err)
			}
			personID := app.IDStore.GetOrCreateVirtualID("person-a", serverAID)
			payload, response := taxonomyItemsRequest(t, handler,
				"/Items?PersonIds="+url.QueryEscape(personID)+"&Recursive=true&IncludeItemTypes=Movie&Limit=200", token)
			response.requireIncomplete(t, "budget-exhausted person works")
			// 共享目录预算 100 次请求：100 个库各消耗一次，第 101 个库被预算拒绝，
			// 因此结果只能是最多 100 条已确认前缀，绝不能当成完整集合。
			total := itemsCatalogTotal(t, payload)
			if total != 100 {
				t.Fatalf("budget-exhausted total = %d, want the confirmed 100-row prefix", total)
			}
			if got := len(compatNames(payload)); got != 100 {
				t.Fatalf("budget-exhausted items = %d, want 100", got)
			}
		})
	})

	t.Run("an unknown virtual filter id is a lower bound, not an exact empty list", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		serverA := a.start(t)
		withTempAppConfig(t, taxonomyItemsConfig(15000, nil, serverA.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			// 没有任何映射的虚拟 ID 不能被翻译到任何服务器：空列表只能是下界。
			payload, response := taxonomyItemsRequest(t, handler,
				"/Items?PersonIds=0123456789abcdef0123456789abcdef&Recursive=true&IncludeItemTypes=Movie&Limit=20", token)
			response.requireIncomplete(t, "unknown taxonomy filter id")
			if total := itemsCatalogTotal(t, payload); total != 0 {
				t.Fatalf("unknown filter id total = %d, want the empty lower bound", total)
			}
			if payload["EioIncompleteResults"] != true {
				t.Fatalf("unknown filter id listing carried no body-level incomplete mark: %s", response.body)
			}
		})
	})

	t.Run("studio and artist filters are translated per server", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.rootItems = []map[string]any{
			taxonomyRelationWork("sa-a", "Studio A Work", map[string][]string{"StudioIds": {"studio-a"}, "ArtistIds": {"artist-a"}}),
		}
		b := newTaxonomyTestUpstream("b", "user-b")
		b.rootItems = []map[string]any{
			taxonomyRelationWork("sa-b", "Studio B Work", map[string][]string{"StudioIds": {"studio-b"}, "ArtistIds": {"artist-b"}}),
		}
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, taxonomyItemsConfig(15000, nil, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverAID := app.Upstream.Clients()[0].ID
			serverBID := app.Upstream.Clients()[1].ID
			studioID := app.IDStore.GetOrCreateVirtualID("studio-a", serverAID)
			app.IDStore.AssociateAdditionalInstance(studioID, "studio-b", serverBID)
			artistID := app.IDStore.GetOrCreateVirtualID("artist-a", serverAID)
			app.IDStore.AssociateAdditionalInstance(artistID, "artist-b", serverBID)
			for _, tc := range []struct{ filter, virtualID, wantA, wantB string }{
				{"StudioIds", studioID, "studio-a", "studio-b"},
				{"ArtistIds", artistID, "artist-a", "artist-b"},
			} {
				payload, response := taxonomyItemsRequest(t, handler,
					"/Items?"+tc.filter+"="+url.QueryEscape(tc.virtualID)+"&Recursive=true&IncludeItemTypes=Movie&Limit=50", token)
				response.requireOK(t, tc.filter+" filtered works")
				if names := compatNames(payload); len(names) != 2 {
					t.Fatalf("%s works names = %v, want both servers' works", tc.filter, names)
				}
				compatRequireCount(t, payload, "TotalRecordCount", 2)
				response.requireComplete(t, tc.filter+" filtered works")
				if got := firstQueryValue(a.itemRequests()[len(a.itemRequests())-1].query, tc.filter); got != tc.wantA {
					t.Fatalf("server A %s = %q, want %q", tc.filter, got, tc.wantA)
				}
				if got := firstQueryValue(b.itemRequests()[len(b.itemRequests())-1].query, tc.filter); got != tc.wantB {
					t.Fatalf("server B %s = %q, want %q", tc.filter, got, tc.wantB)
				}
			}
		})
	})
}
