package backend

// Handler regressions for the item auxiliary entries (execution package A step
// 5): SpecialFeatures and LocalTrailers are bare arrays, Intros is a QueryResult
// and AdditionalParts is a bare array. Each entry is locked to the instance that
// owns the item (or the explicitly selected version), children that provenance
// proves belong to another upstream copy are dropped, IDs are rewritten to
// virtual IDs, empty/not-found/upstream-failure/unsupported-capability are
// distinct answers, and none of it crosses accounts.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestItemAuxiliaryShapeAndSource(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		movieVirtual := f.app.IDStore.GetOrCreateVirtualID("movie-a", f.serverA)
		f.upstreamA.addItem("movie-a", map[string]any{"Name": "Movie A", "Type": "Movie"})
		// A child whose parent provably lives on the other upstream cannot be
		// an attachment of this copy.
		f.app.IDStore.GetOrCreateVirtualID("cross-item", f.serverB)
		f.upstreamA.setAux("SpecialFeatures", "movie-a", []map[string]any{
			{"Id": "sf-1", "Name": "Feature One", "Type": "Video", "ParentId": "movie-a"},
			{"Id": "sf-2", "Name": "Foreign Feature", "Type": "Video", "ParentId": "cross-item"},
		})

		otherUserPath := "/Users/" + f.other.ID + "/Items/" + movieVirtual + "/SpecialFeatures"
		crossUser := doClientCompatRequest(t, f.handler, http.MethodGet, otherUserPath, f.userToken, nil)
		if crossUser.Code != http.StatusForbidden {
			t.Fatalf("auxiliary cross-user path status = %d, want 403", crossUser.Code)
		}

		hitsA := f.upstreamA.hitCount()
		hitsB := f.upstreamB.hitCount()
		specialURL := "/Users/" + f.user.ID + "/Items/" + movieVirtual + "/SpecialFeatures"
		specialRR := doClientCompatRequest(t, f.handler, http.MethodGet, specialURL, f.userToken, nil)
		if specialRR.Code != http.StatusOK {
			t.Fatalf("SpecialFeatures status = %d, body=%s", specialRR.Code, specialRR.Body.String())
		}
		var specials []any
		if err := json.Unmarshal(specialRR.Body.Bytes(), &specials); err != nil {
			t.Fatalf("SpecialFeatures is not a bare array: %v (%s)", err, specialRR.Body.String())
		}
		if len(specials) != 1 {
			t.Fatalf("SpecialFeatures = %#v, want only the same-upstream child", specials)
		}
		entry, _ := specials[0].(map[string]any)
		virtualChild, _ := entry["Id"].(string)
		if virtualChild == "" || virtualChild == "sf-1" {
			t.Fatalf("child Id was not rewritten to a virtual ID: %#v", entry["Id"])
		}
		resolved := f.app.IDStore.ResolveVirtualID(virtualChild)
		if resolved == nil || resolved.OriginalID != "sf-1" || resolved.ServerID != f.serverA {
			t.Fatalf("child virtual ID resolves to %#v, want sf-1 on the fixed instance", resolved)
		}
		// The request went to the item's owning upstream only, with the
		// upstream user identity of that same instance.
		if f.upstreamA.hitCount() != hitsA+1 {
			t.Fatalf("upstream A hits = %d, want %d", f.upstreamA.hitCount(), hitsA+1)
		}
		if f.upstreamB.hitCount() != hitsB {
			t.Fatalf("upstream B was contacted for an item it does not own")
		}
		lastA := f.upstreamA.snapshot()
		lastRequest := lastA[len(lastA)-1]
		if lastRequest.path != "/Users/upstream-a/Items/movie-a/SpecialFeatures" {
			t.Fatalf("upstream path = %q", lastRequest.path)
		}
		if lastRequest.query.Get("UserId") != "upstream-a" {
			t.Fatalf("upstream UserId = %q", lastRequest.query.Get("UserId"))
		}

		// AdditionalParts uses the video path and a bare array.
		f.upstreamA.setAux("AdditionalParts", "movie-a", []map[string]any{{"Id": "part-1", "Name": "Part One"}})
		partsRR := doClientCompatRequest(t, f.handler, http.MethodGet, "/Videos/"+movieVirtual+"/AdditionalParts", f.userToken, nil)
		if partsRR.Code != http.StatusOK {
			t.Fatalf("AdditionalParts status = %d, body=%s", partsRR.Code, partsRR.Body.String())
		}
		var parts []any
		if err := json.Unmarshal(partsRR.Body.Bytes(), &parts); err != nil || len(parts) != 1 {
			t.Fatalf("AdditionalParts = %s, err=%v", partsRR.Body.String(), err)
		}

		// Intros is a QueryResult and applies paging after filtering.
		f.upstreamA.setAux("Intros", "movie-a", []map[string]any{{"Id": "intro-1"}, {"Id": "intro-2"}})
		introsRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/Intros?Limit=1", f.userToken, nil)
		if introsRR.Code != http.StatusOK {
			t.Fatalf("Intros status = %d, body=%s", introsRR.Code, introsRR.Body.String())
		}
		intros := compatDecode(t, introsRR.Body.Bytes())
		introItems, _ := intros["Items"].([]any)
		if len(introItems) != 1 {
			t.Fatalf("Intros page = %#v, want 1 item", intros["Items"])
		}
		if total, ok := numericInt(intros["TotalRecordCount"]); !ok || total != 2 {
			t.Fatalf("Intros TotalRecordCount = %#v, want 2", intros["TotalRecordCount"])
		}

		// A provably empty list is a successful empty array, not an error.
		emptyRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/LocalTrailers", f.userToken, nil)
		if emptyRR.Code != http.StatusOK {
			t.Fatalf("empty LocalTrailers status = %d, body=%s", emptyRR.Code, emptyRR.Body.String())
		}
		if body := strings.TrimSpace(emptyRR.Body.String()); body != "[]" {
			t.Fatalf("empty LocalTrailers body = %q, want []", body)
		}

		// An unknown item is 404 before any upstream call.
		unknownVirtual := strings.Repeat("0", 32)
		unknownHits := f.upstreamA.hitCount() + f.upstreamB.hitCount()
		unknownRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+unknownVirtual+"/SpecialFeatures", f.userToken, nil)
		if unknownRR.Code != http.StatusNotFound {
			t.Fatalf("unknown auxiliary item status = %d, want 404", unknownRR.Code)
		}
		if f.upstreamA.hitCount()+f.upstreamB.hitCount() != unknownHits {
			t.Fatalf("unknown item caused an upstream request")
		}

		// An upstream 5xx is a proxy failure; an upstream that does not
		// implement the entry is an explicit unsupported capability.
		f.upstreamA.setAuxStatus("LocalTrailers", "movie-a", http.StatusInternalServerError)
		failingRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/LocalTrailers", f.userToken, nil)
		if failingRR.Code != http.StatusBadGateway {
			t.Fatalf("upstream 5xx auxiliary status = %d, want 502", failingRR.Code)
		}
		f.upstreamA.setAuxStatus("LocalTrailers", "movie-a", http.StatusNotImplemented)
		unsupportedRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/LocalTrailers", f.userToken, nil)
		if unsupportedRR.Code != http.StatusNotImplemented {
			t.Fatalf("unsupported auxiliary capability status = %d, want 501", unsupportedRR.Code)
		}

		// An explicitly selected version must belong to this item.
		foreignVirtual := f.app.IDStore.GetOrCreateVirtualID("other-item", f.serverB)
		mismatchRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/SpecialFeatures?MediaSourceId="+foreignVirtual, f.userToken, nil)
		if mismatchRR.Code != http.StatusBadRequest {
			t.Fatalf("foreign MediaSourceId status = %d, want 400 (body=%s)", mismatchRR.Code, mismatchRR.Body.String())
		}
		unknownSourceRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/SpecialFeatures?MediaSourceId="+unknownVirtual, f.userToken, nil)
		if unknownSourceRR.Code != http.StatusBadRequest {
			t.Fatalf("unknown MediaSourceId status = %d, want 400", unknownSourceRR.Code)
		}

		// A selected version that does belong to the item locks the request to
		// its upstream resource.
		f.app.IDStore.RegisterResourceParent("source", f.serverA, "src-a", "movie-a")
		sourceVirtual := f.app.IDStore.GetOrCreateVirtualID("src-a", f.serverA)
		lockedRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/SpecialFeatures?MediaSourceId="+sourceVirtual, f.userToken, nil)
		if lockedRR.Code != http.StatusOK {
			t.Fatalf("selected-version auxiliary status = %d, body=%s", lockedRR.Code, lockedRR.Body.String())
		}
		lockedRequests := f.upstreamA.snapshot()
		lockedLast := lockedRequests[len(lockedRequests)-1]
		if lockedLast.query.Get("MediaSourceId") != "src-a" {
			t.Fatalf("selected MediaSourceId was not translated for the upstream: %q", lockedLast.query.Get("MediaSourceId"))
		}

		// Two upstreams can carry a same-named item. A virtual ID always
		// selects its own copy, so the other upstream must not be asked and the
		// children keep the instance that answered.
		sameNameB := f.app.IDStore.GetOrCreateVirtualID("movie-a-b", f.serverB)
		f.upstreamB.addItem("movie-a-b", map[string]any{"Name": "Movie A", "Type": "Movie"})
		f.upstreamB.setAux("SpecialFeatures", "movie-a-b", []map[string]any{{"Id": "sf-b1", "Name": "B Feature"}})
		hitsA = f.upstreamA.hitCount()
		sameRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+sameNameB+"/SpecialFeatures", f.userToken, nil)
		if sameRR.Code != http.StatusOK {
			t.Fatalf("same-name sibling SpecialFeatures status = %d, body=%s", sameRR.Code, sameRR.Body.String())
		}
		var sameItems []any
		if err := json.Unmarshal(sameRR.Body.Bytes(), &sameItems); err != nil || len(sameItems) != 1 {
			t.Fatalf("same-name sibling SpecialFeatures = %s err=%v", sameRR.Body.String(), err)
		}
		sameEntry, _ := sameItems[0].(map[string]any)
		sameChild, _ := sameEntry["Id"].(string)
		sameResolved := f.app.IDStore.ResolveVirtualID(sameChild)
		if sameResolved == nil || sameResolved.OriginalID != "sf-b1" || sameResolved.ServerID != f.serverB {
			t.Fatalf("same-name child resolved to %#v, want sf-b1 on the other upstream", sameResolved)
		}
		if f.upstreamA.hitCount() != hitsA {
			t.Fatalf("the same-named sibling asked the wrong upstream")
		}
	})
}

func TestItemAuxiliaryRespectsParentalPolicy(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		restricted, restrictedToken := compatCreateRestrictedUser(t, f.app, f.handler, f.adminToken, "restricted-user", 5)

		// A restricted parent answers a parental refusal before its attachments
		// are described.
		restrictedMovie := f.app.IDStore.GetOrCreateVirtualID("movie-restricted", f.serverA)
		f.upstreamA.addItem("movie-restricted", map[string]any{
			"Name": "Restricted Movie", "Type": "Movie", "OfficialRating": "R",
		})
		f.upstreamA.setAux("SpecialFeatures", "movie-restricted", []map[string]any{{"Id": "sf-restricted"}})
		denied := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+restricted.ID+"/Items/"+restrictedMovie+"/SpecialFeatures", restrictedToken, nil)
		if denied.Code != http.StatusForbidden {
			t.Fatalf("restricted parent auxiliary status = %d, want 403 (body=%s)", denied.Code, denied.Body.String())
		}

		// An allowed parent can still carry a restricted child; the child is
		// filtered out of the list instead of leaking its metadata.
		allowedParent := f.app.IDStore.GetOrCreateVirtualID("movie-pg", f.serverA)
		f.upstreamA.addItem("movie-pg", map[string]any{
			"Name": "Family Movie", "Type": "Movie", "OfficialRating": "PG",
		})
		f.upstreamA.setAux("SpecialFeatures", "movie-pg", []map[string]any{
			{"Id": "child-restricted", "Name": "Too Mature", "OfficialRating": "R"},
			{"Id": "child-allowed", "Name": "Family Feature", "OfficialRating": "G"},
		})
		filtered := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+restricted.ID+"/Items/"+allowedParent+"/SpecialFeatures", restrictedToken, nil)
		if filtered.Code != http.StatusOK {
			t.Fatalf("allowed parent auxiliary status = %d, body=%s", filtered.Code, filtered.Body.String())
		}
		var items []any
		if err := json.Unmarshal(filtered.Body.Bytes(), &items); err != nil {
			t.Fatalf("decode filtered special features: %v", err)
		}
		if len(items) != 1 {
			t.Fatalf("filtered special features = %#v, want the allowed child only", items)
		}
		kept, _ := items[0].(map[string]any)
		keptID, _ := kept["Id"].(string)
		keptResolved := f.app.IDStore.ResolveVirtualID(keptID)
		if keptResolved == nil || keptResolved.OriginalID != "child-allowed" {
			t.Fatalf("kept child resolves to %#v, want child-allowed", keptResolved)
		}
	})
}

func TestItemAuxiliaryUpstreamTimeout(t *testing.T) {
	// A tight global operation budget makes a slow auxiliary upstream a timeout
	// rather than a gateway failure.
	withClientCompatFixture(t, 100, func(f *compatClientFixture) {
		movieVirtual := f.app.IDStore.GetOrCreateVirtualID("movie-slow", f.serverA)
		f.upstreamA.addItem("movie-slow", map[string]any{"Name": "Slow Movie", "Type": "Movie"})
		f.upstreamA.setAux("SpecialFeatures", "movie-slow", []map[string]any{{"Id": "sf-slow"}})
		f.upstreamA.setAuxDelay("SpecialFeatures", "movie-slow", 2*time.Second)
		rr := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/SpecialFeatures", f.userToken, nil)
		if rr.Code != http.StatusGatewayTimeout {
			t.Fatalf("slow auxiliary upstream status = %d, want 504 (body=%s)", rr.Code, rr.Body.String())
		}
	})
}

// TestItemAuxiliaryRelationServerScope 固定附件关系校验的服务器作用域：同一个原始
// ID 可能先被另一服映射，全局最早的映射不等于“本副本的关系”。本测试先在另一服
// 建同名物理 ID，再让当前服也拥有它，并让子项引用它——修复后子项保留；只有完全
// 不被当前服认识、且已存在于别服的关系才被丢弃。
func TestItemAuxiliaryRelationServerScope(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		movieVirtual := f.app.IDStore.GetOrCreateVirtualID("scope-movie", f.serverA)
		f.upstreamA.addItem("scope-movie", map[string]any{"Name": "Scope Movie", "Type": "Movie"})
		// 先写 serverB 的映射（全局 ResolveByOriginalID 会返回 B），再写当前服的映射。
		f.app.IDStore.GetOrCreateVirtualID("shared-parent", f.serverB)
		f.app.IDStore.GetOrCreateVirtualID("shared-parent", f.serverA)
		f.app.IDStore.GetOrCreateVirtualID("only-on-b", f.serverB)
		f.upstreamA.setAux("SpecialFeatures", "scope-movie", []map[string]any{
			{"Id": "scope-child-kept", "Name": "Current Copy Feature", "Type": "Video", "ParentId": "shared-parent"},
			{"Id": "scope-child-foreign", "Name": "Foreign Feature", "Type": "Video", "ParentId": "only-on-b"},
		})
		// 先证明测试前提：全局解析确实会先看到另一服的那条映射。
		if resolved := f.app.IDStore.ResolveByOriginalID("shared-parent"); resolved == nil || resolved.ServerID != f.serverB {
			t.Fatalf("global original-ID lookup = %#v, want the server-B mapping first", resolved)
		}
		hitsA := f.upstreamA.hitCount()
		hitsB := f.upstreamB.hitCount()
		rr := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/SpecialFeatures", f.userToken, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("SpecialFeatures status = %d, body=%s", rr.Code, rr.Body.String())
		}
		var items []any
		if err := json.Unmarshal(rr.Body.Bytes(), &items); err != nil {
			t.Fatalf("decode special features: %v body=%s", err, rr.Body.String())
		}
		if len(items) != 1 {
			t.Fatalf("SpecialFeatures = %#v, want only the current-copy child", items)
		}
		entry, _ := items[0].(map[string]any)
		childID, _ := entry["Id"].(string)
		resolvedChild := f.app.IDStore.ResolveVirtualID(childID)
		if resolvedChild == nil || resolvedChild.OriginalID != "scope-child-kept" || resolvedChild.ServerID != f.serverA {
			t.Fatalf("kept child resolves to %#v, want scope-child-kept on the fixed instance", resolvedChild)
		}
		if f.upstreamB.hitCount() != hitsB {
			t.Fatalf("relation audit contacted the other upstream")
		}
		if f.upstreamA.hitCount() != hitsA+1 {
			t.Fatalf("upstream A hits = %d, want %d", f.upstreamA.hitCount(), hitsA+1)
		}
	})
}

// TestItemAuxiliaryMediaFieldsUseControlledExit 固定附件 DTO 媒体字段的受控出口：
// 完成 ID/UserData 清理后不能直接输出上游 Path/DirectStreamUrl/TranscodingUrl/
// DeliveryUrl，每个字段都走 client_resource_response.go 的单一裁决（当前策略下
// 无法证明的地址一律删除），Id/Container/MediaStreams 元数据保留，上游凭据不得
// 出现在响应里。客户端播放仍通过 PlaybackInfo 重新协商受控路由。
func TestItemAuxiliaryMediaFieldsUseControlledExit(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		movieVirtual := f.app.IDStore.GetOrCreateVirtualID("media-movie", f.serverA)
		f.upstreamA.addItem("media-movie", map[string]any{"Name": "Media Movie", "Type": "Movie"})
		const childOriginal = "media-child-1"
		f.upstreamA.setAux("SpecialFeatures", "media-movie", []map[string]any{
			{
				"Id":   childOriginal,
				"Name": "Trailer One",
				"Type": "Video",
				// 本机文件路径：不是可证明的客户端媒体地址，必须删除。
				"Path": "/mnt/upstream/library/secret-file.mkv",
				"MediaSources": []map[string]any{
					{
						"Id":              "media-child-source",
						"Container":       "mkv",
						"Path":            "/Videos/" + childOriginal + "/stream.mkv?api_key=upstream-secret",
						"DirectStreamUrl": "/Videos/" + childOriginal + "/stream.mkv?api_key=upstream-secret",
						"MediaStreams": []map[string]any{
							{"Type": "Subtitle", "DeliveryUrl": "/Videos/" + childOriginal + "/media-child-source/Subtitles/0/Stream.srt?api_key=upstream-secret"},
						},
					},
				},
			},
		})
		rr := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/"+f.user.ID+"/Items/"+movieVirtual+"/SpecialFeatures", f.userToken, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("SpecialFeatures status = %d, body=%s", rr.Code, rr.Body.String())
		}
		body := rr.Body.String()
		if strings.Contains(body, "upstream-secret") {
			t.Fatalf("upstream credential leaked into the auxiliary DTO: %s", body)
		}
		if strings.Contains(body, "/mnt/upstream") {
			t.Fatalf("upstream file path leaked into the auxiliary DTO: %s", body)
		}
		var items []any
		if err := json.Unmarshal(rr.Body.Bytes(), &items); err != nil || len(items) != 1 {
			t.Fatalf("SpecialFeatures = %s err=%v", body, err)
		}
		entry, _ := items[0].(map[string]any)
		if _, present := entry["Path"]; present {
			t.Fatalf("unproven item Path survived: %#v", entry["Path"])
		}
		virtualChild, _ := entry["Id"].(string)
		if virtualChild == "" || virtualChild == childOriginal {
			t.Fatalf("child Id was not rewritten: %#v", entry["Id"])
		}
		sources, _ := entry["MediaSources"].([]any)
		if len(sources) != 1 {
			t.Fatalf("MediaSources = %#v, want the source metadata to survive", entry["MediaSources"])
		}
		source, _ := sources[0].(map[string]any)
		if source["Container"] != "mkv" {
			t.Fatalf("MediaSource metadata was lost: %#v", source)
		}
		if sourceID, _ := source["Id"].(string); sourceID == "" || sourceID == "media-child-source" {
			t.Fatalf("MediaSource Id was not rewritten: %#v", source["Id"])
		}
		for _, key := range []string{"Path", "DirectStreamUrl", "TranscodingUrl"} {
			if _, present := source[key]; present {
				t.Fatalf("unproven MediaSource %s survived: %#v", key, source[key])
			}
		}
		streams, _ := source["MediaStreams"].([]any)
		if len(streams) != 1 {
			t.Fatalf("MediaStreams = %#v, want the stream metadata to survive", source["MediaStreams"])
		}
		stream, _ := streams[0].(map[string]any)
		if stream["Type"] != "Subtitle" {
			t.Fatalf("MediaStream metadata was lost: %#v", stream)
		}
		if _, present := stream["DeliveryUrl"]; present {
			t.Fatalf("unproven MediaStreams DeliveryUrl survived: %#v", stream["DeliveryUrl"])
		}
	})
}
