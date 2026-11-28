package backend

import (
	"net/http"
	"testing"
)

// G1 验收：名称详情/图片/同名歧义必须由「已授权且当前可见」的作品证明。
// 这些用例造两台假上游：同一台服务器上的可见作品、隐藏库作品和受限级作品，
// 再分别以管理员和受限用户访问 /Persons/{name}、图片与 /Persons/{name}/Credits，
// 要求四个入口给出同一个可见性结论。

// taxonomyVisibilityUpstream 造一台按库组织的分类实体上游：person 有 open 与
// hidden 两个库，作品由 addWork 登记（库视图 + 递归根视图各一份）。
func taxonomyVisibilityUpstream(serverName, userID, personID, name, provider, imageTag string) *taxonomyTestUpstream {
	u := newTaxonomyTestUpstream(serverName, userID)
	u.addPerson(taxonomyPersonDTO(personID, name, imageTag, map[string]any{"Tmdb": provider}))
	if imageTag != "" {
		u.addImage(personID, "IMG-"+imageTag)
	}
	u.views = []map[string]any{
		{"Id": "lib-open", "Name": "Open", "Type": "CollectionFolder"},
		{"Id": "lib-hidden", "Name": "Hidden", "Type": "CollectionFolder"},
	}
	u.libraryItems = map[string][]map[string]any{"lib-open": {}, "lib-hidden": {}}
	return u
}

// addWork 把一条作品登记到指定库；空库名表示只出现在递归根视图里。递归扫描
// 看到的内容与库视图保持一致，隐藏库场景由代理按可见库逐库查询排除。
func (u *taxonomyTestUpstream) addWork(libraryID string, item map[string]any) {
	if libraryID != "" {
		u.libraryItems[libraryID] = append(u.libraryItems[libraryID], item)
	}
	u.rootItems = append(u.rootItems, item)
}

// taxonomyVisibilityExpect 请求一个入口并断言状态码与（可选）错误 kind。
func taxonomyVisibilityExpect(t *testing.T, handler http.Handler, path, token string, wantStatus int, wantKind string) []byte {
	t.Helper()
	rr := doJSONRequest(t, handler, http.MethodGet, path, nil, token)
	if rr.Code != wantStatus {
		t.Fatalf("%s status = %d, want %d; body=%s", path, rr.Code, wantStatus, rr.Body.String())
	}
	if wantKind != "" {
		payload := compatDecode(t, rr.Body.Bytes())
		if payload["kind"] != wantKind {
			t.Fatalf("%s kind = %v, want %q; body=%s", path, payload["kind"], wantKind, rr.Body.String())
		}
	}
	return rr.Body.Bytes()
}

// TestTaxonomyDetailRequiresVisibleWorkProof 是 G1 的主验收：只在隐藏库、只在
// 受限作品、两者都不可见、一可见一不可见四种组合下，详情/图片/歧义/作品列表
// 结论一致，并且不可见实体不会制造 409。
func TestTaxonomyDetailRequiresVisibleWorkProof(t *testing.T) {
	t.Run("only a hidden library work makes the entity invisible", func(t *testing.T) {
		a := taxonomyVisibilityUpstream("a", "user-a", "person-a", "Alice", "100", "tag-a")
		a.addWork("lib-hidden", taxonomyWorkItem("hidden-work", "Hidden Work", "person-a", "PG", 2020))
		serverA := a.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverAID := app.Upstream.Clients()[0].ID
			if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverAID, []string{"lib-hidden"}); err != nil {
				t.Fatalf("SetServerHidden: %v", err)
			}
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice"), token, http.StatusNotFound, "taxonomy-detail-not-found")
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice")+"/Images/Primary", token, http.StatusNotFound, "")
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice")+"/Credits", token, http.StatusNotFound, "taxonomy-detail-not-found")
		})
	})

	t.Run("only parental-restricted works makes the entity invisible", func(t *testing.T) {
		a := taxonomyVisibilityUpstream("a", "user-a", "person-a", "Alice", "200", "tag-a")
		a.addWork("lib-open", taxonomyWorkItem("restricted-work", "Restricted Work", "person-a", "R", 2020))
		serverA := a.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL), func(app *App, handler http.Handler) {
			_, token := review23User(t, app)
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice"), token, http.StatusNotFound, "taxonomy-detail-not-found")
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice")+"/Images/Primary", token, http.StatusNotFound, "")
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice")+"/Credits", token, http.StatusNotFound, "taxonomy-detail-not-found")
			// 同一实体的上游账号（管理员身份）不受本地家长策略限制，仍能看到它；
			// 可见性结论取决于请求身份，而不是实体是否存在。
			adminToken := loginTokenAs(t, handler, "admin", "secret")
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice"), adminToken, http.StatusOK, "")
			adminCredits := compatDecode(t, taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice")+"/Credits", adminToken, http.StatusOK, ""))
			compatRequireCount(t, adminCredits, "TotalRecordCount", 1)
		})
	})

	t.Run("two invisible copies stay invisible and do not become ambiguity", func(t *testing.T) {
		a := taxonomyVisibilityUpstream("a", "user-a", "person-a", "Alice", "300", "tag-a")
		a.addWork("lib-hidden", taxonomyWorkItem("hidden-a", "Hidden A", "person-a", "PG", 2020))
		b := taxonomyVisibilityUpstream("b", "user-b", "person-b", "Alice", "300", "tag-b")
		b.addWork("lib-open", taxonomyWorkItem("restricted-b", "Restricted B", "person-b", "R", 2020))
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			user, token := review23User(t, app)
			serverAID := app.Upstream.Clients()[0].ID
			if err := app.HiddenLibraries.SetServerHidden(user.ID, serverAID, []string{"lib-hidden"}); err != nil {
				t.Fatalf("SetServerHidden: %v", err)
			}
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice"), token, http.StatusNotFound, "taxonomy-detail-not-found")
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice")+"/Images/Primary", token, http.StatusNotFound, "")
			taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice")+"/Credits", token, http.StatusNotFound, "taxonomy-detail-not-found")
		})
	})

	t.Run("one visible copy answers without the hidden one", func(t *testing.T) {
		a := taxonomyVisibilityUpstream("a", "user-a", "person-a", "Alice", "400", "tag-a")
		a.addWork("lib-open", taxonomyWorkItem("visible-a", "Visible A", "person-a", "PG", 2020))
		b := taxonomyVisibilityUpstream("b", "user-b", "person-b", "Alice", "401", "tag-b")
		b.addWork("lib-hidden", taxonomyWorkItem("hidden-b", "Hidden B", "person-b", "PG", 2021))
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverBID := app.Upstream.Clients()[1].ID
			if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverBID, []string{"lib-hidden"}); err != nil {
				t.Fatalf("SetServerHidden: %v", err)
			}
			body := taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice"), token, http.StatusOK, "")
			detail := compatDecode(t, body)
			virtualID, _ := detail["Id"].(string)
			if virtualID == "" || virtualID == "person-a" || virtualID == "person-b" {
				t.Fatalf("detail did not carry a virtual ID: %s", body)
			}
			// 图片必须来自可见副本，隐藏库副本不参与图片回退。
			image := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice")+"/Images/Primary", nil, token)
			if image.Code != http.StatusOK || image.Body.String() != "IMG-tag-a" {
				t.Fatalf("visible image = %d %q, want IMG-tag-a", image.Code, image.Body.String())
			}
			credits := compatDecode(t, taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice")+"/Credits", token, http.StatusOK, ""))
			names := compatNames(credits)
			if len(names) != 1 || names[0] != "Visible A" {
				t.Fatalf("credits names = %v, want only the visible work", names)
			}
			compatRequireCount(t, credits, "TotalRecordCount", 1)
			// 不可见副本不参与实体合并：虚拟 ID 只证明一条可见副本。
			if instances := app.IDStore.PhysicalInstances(virtualID); len(instances) != 1 {
				t.Fatalf("proven instances = %#v, want only the visible copy", instances)
			}
		})
	})

	t.Run("one visible copy of one merged entity is enough", func(t *testing.T) {
		a := taxonomyVisibilityUpstream("a", "user-a", "person-a", "Alice", "402", "tag-a")
		a.addWork("lib-open", taxonomyWorkItem("visible-a", "Visible A", "person-a", "PG", 2020))
		b := taxonomyVisibilityUpstream("b", "user-b", "person-b", "Alice", "402", "tag-b")
		b.addWork("lib-hidden", taxonomyWorkItem("hidden-b", "Hidden B", "person-b", "PG", 2021))
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			serverBID := app.Upstream.Clients()[1].ID
			if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverBID, []string{"lib-hidden"}); err != nil {
				t.Fatalf("SetServerHidden: %v", err)
			}
			body := taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice"), token, http.StatusOK, "")
			virtualID, _ := compatDecode(t, body)["Id"].(string)
			if virtualID == "" {
				t.Fatalf("detail carried no virtual ID: %s", body)
			}
			credits := compatDecode(t, taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice")+"/Credits", token, http.StatusOK, ""))
			if names := compatNames(credits); len(names) != 1 || names[0] != "Visible A" {
				t.Fatalf("merged credits names = %v, want only the visible work", names)
			}
			// 同一实体（相同 Tmdb）在隐藏库上的副本被丢弃，但可见副本仍证明实体存在。
			if instances := app.IDStore.PhysicalInstances(virtualID); len(instances) != 1 {
				t.Fatalf("proven instances = %#v, want only the visible copy", instances)
			}
		})
	})
}

// TestTaxonomyDetailKnownVirtualIDIsProofedAgain 覆盖虚拟 ID 读取分支：首次解析
// 后用户隐藏了作品所在库，客户端手里的旧虚拟 ID 不能继续换出详情与图片。
func TestTaxonomyDetailKnownVirtualIDIsProofedAgain(t *testing.T) {
	a := taxonomyVisibilityUpstream("a", "user-a", "person-a", "Alice", "500", "tag-a")
	a.addWork("lib-open", taxonomyWorkItem("visible-a", "Visible A", "person-a", "PG", 2020))
	serverA := a.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		serverAID := app.Upstream.Clients()[0].ID
		body := taxonomyVisibilityExpect(t, handler, taxonomyTestEscape("Alice"), token, http.StatusOK, "")
		virtualID, _ := compatDecode(t, body)["Id"].(string)
		if virtualID == "" {
			t.Fatalf("detail carried no virtual ID: %s", body)
		}
		if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, serverAID, []string{"lib-open"}); err != nil {
			t.Fatalf("SetServerHidden: %v", err)
		}
		taxonomyVisibilityExpect(t, handler, taxonomyTestEscape(virtualID), token, http.StatusNotFound, "taxonomy-detail-not-found")
		taxonomyVisibilityExpect(t, handler, taxonomyTestEscape(virtualID)+"/Images/Primary", token, http.StatusNotFound, "")
	})
}

// TestTaxonomyDetailUnprovableVisibilityIsIncomplete 覆盖「做不到证明」的失败
// 方向：上游名称可读但作品扫描失败时，不能回答详情，也不能把候选丢弃成 404，
// 而是按既有 incomplete 合同回答 503。
func TestTaxonomyDetailUnprovableVisibilityIsIncomplete(t *testing.T) {
	a := taxonomyVisibilityUpstream("a", "user-a", "person-a", "Alice", "600", "tag-a")
	a.addWork("lib-open", taxonomyWorkItem("visible-a", "Visible A", "person-a", "PG", 2020))
	a.setItemsFailure(true)
	serverA := a.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		for _, path := range []string{
			taxonomyTestEscape("Alice"),
			taxonomyTestEscape("Alice") + "/Images/Primary",
			taxonomyTestEscape("Alice") + "/Credits",
		} {
			rr := doJSONRequest(t, handler, http.MethodGet, path, nil, token)
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s status = %d, want incomplete 503; body=%s", path, rr.Code, rr.Body.String())
			}
			if rr.Header().Get("X-EIO-Results-Incomplete") != "true" {
				t.Fatalf("%s missing the incomplete header", path)
			}
			payload := compatDecode(t, rr.Body.Bytes())
			if payload["kind"] != "taxonomy-detail-incomplete" || payload["retryable"] != true {
				t.Fatalf("%s incomplete shape = %#v", path, payload)
			}
		}
	})
}
