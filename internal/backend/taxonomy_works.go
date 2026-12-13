package backend

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// handleTaxonomyPersonCredits serves the person works chain behind the real
// Emby route: GET /Persons/{Name}/Credits. It resolves the person first, then
// lists the credited items through the ordinary catalog candidate seam so
// authorization, hidden libraries, parental filtering, deduplication and the
// frozen paging round all come from the existing implementation.
//
// 名称解析包含作品级可见性证明（可能触发目录扫描）；已经冻结的轮次续页不需要
// 重新证明：轮次存储自己校验 owner/查询身份/policy/content view，续页直接复用
// 建轮次时记录的实体映射，避免每一页都重扫上游。
func (a *App) handleTaxonomyPersonCredits(w http.ResponseWriter, r *http.Request) {
	kind := taxonomyDetailPersonKind
	query := cloneValues(r.URL.Query())
	roundID := takeCatalogBrowseID(query)
	start, limit := catalogBrowseWindow(query)
	if err := validateCatalogSort(query); err != nil {
		writeCatalogSortError(w, err)
		return
	}
	ensureCatalogSortFields(query)
	reqCtx := requestContextFrom(r.Context())
	requestedName := r.PathValue("name")
	var target taxonomyWorksTarget
	if roundID != "" || start > 0 {
		// 续页（显式轮次 id 或隐式偏移）复用建轮次时的实体映射；没有记录时退回
		// 完整解析，再由轮次存储按既有 409 合同裁决。
		target = a.taxonomyWorksRoundContinuationTarget(reqCtx, kind, requestedName)
	}
	if target.VirtualID == "" {
		entity, ok := a.resolveTaxonomyDetail(w, r, kind)
		if !ok {
			return
		}
		target = taxonomyWorksTarget{VirtualID: entity.VirtualID, Instances: entity.Instances}
		if roundID == "" && start == 0 {
			a.rememberTaxonomyWorksTarget(reqCtx, kind, requestedName, target)
		}
	}
	listing := catalogBrowseListing{
		Path:    taxonomyWorksPath(kind, target.VirtualID),
		Query:   query,
		RoundID: roundID,
		Start:   start,
		Limit:   limit,
		// The content view names every authorized owner, online or not, so a
		// page continuation still matches the round frozen while they were up.
		ViewServers: a.taxonomyWorksViewServers(reqCtx, target),
		RelatedIDs:  []string{target.VirtualID},
	}
	if roundID == "" && start == 0 {
		build, ok := a.taxonomyWorksBuild(w, r, kind, target, query)
		if !ok {
			return
		}
		listing.Build = build
	}
	a.serveItemsListing(w, r, listing)
}

// taxonomyWorksTarget is the minimal proof a works listing needs: the entity's
// virtual ID and the physical instances that provably own it. The ordinary
// Items taxonomy-filter path can build the same target from a resolved filter
// ID, so it reuses this listing seam instead of collecting a second catalog.
type taxonomyWorksTarget struct {
	VirtualID string
	Instances []AdditionalInstance
}

// taxonomyWorksRoundTarget 是某个已冻结作品轮次对应的实体映射。轮次存储仍是
// 唯一的数据来源：owner、查询身份、policy 与 content view 都在 Lookup 里重新
// 校验，所以复用它不会把不属于该轮次的数据交给调用方；它只是省掉续页上重复的
// 名称解析与作品级可见性扫描。
type taxonomyWorksRoundTarget struct {
	VirtualID string
	Instances []AdditionalInstance
	expiresAt time.Time
}

// taxonomyWorksRoundTargets 是 App 作用域的有界缓存，零值可用、无后台 goroutine。
// 条目只在建轮次时写入，并按与浏览轮次相同的 TTL 过期。
type taxonomyWorksRoundTargets struct {
	mu      sync.Mutex
	entries map[string]taxonomyWorksRoundTarget
	order   []string
}

const (
	taxonomyWorksRoundTargetLimit = 512
	taxonomyWorksRoundTargetTTL   = 5 * time.Minute
)

func (s *taxonomyWorksRoundTargets) put(key string, target taxonomyWorksTarget, now time.Time) {
	if key == "" || target.VirtualID == "" {
		return
	}
	entry := taxonomyWorksRoundTarget{
		VirtualID: target.VirtualID,
		Instances: append([]AdditionalInstance(nil), target.Instances...),
		expiresAt: now.Add(taxonomyWorksRoundTargetTTL),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = map[string]taxonomyWorksRoundTarget{}
	}
	if _, exists := s.entries[key]; !exists {
		s.order = append(s.order, key)
	}
	s.entries[key] = entry
	for len(s.entries) > taxonomyWorksRoundTargetLimit && len(s.order) > 0 {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.entries, oldest)
	}
}

func (s *taxonomyWorksRoundTargets) get(key string, now time.Time) (taxonomyWorksTarget, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return taxonomyWorksTarget{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(s.entries, key)
		return taxonomyWorksTarget{}, false
	}
	return taxonomyWorksTarget{
		VirtualID: entry.VirtualID,
		Instances: append([]AdditionalInstance(nil), entry.Instances...),
	}, true
}

// taxonomyWorksRoundTargetKey 绑定名称、路由与当前可见性策略：隐藏库、家长策略
// 或授权范围变化都会改变 policy digest，续页随之退回完整解析（旧轮次通常会被
// 轮次存储以 changed 拒绝）。实体 ID 不是凭据：轮次 id 匹配不上时仍由轮次存储
// 返回 409。
func (a *App) taxonomyWorksRoundTargetKey(reqCtx *RequestContext, kind taxonomyDetailKind, name string) string {
	if reqCtx == nil || name == "" {
		return ""
	}
	return kind.route + "\x00" + name + "\x00" + a.browsePolicyDigest(reqCtx)
}

func (a *App) rememberTaxonomyWorksTarget(reqCtx *RequestContext, kind taxonomyDetailKind, name string, target taxonomyWorksTarget) {
	key := a.taxonomyWorksRoundTargetKey(reqCtx, kind, name)
	if key == "" {
		return
	}
	a.taxonomyWorksRounds.put(key, target, time.Now())
}

func (a *App) taxonomyWorksRoundContinuationTarget(reqCtx *RequestContext, kind taxonomyDetailKind, name string) taxonomyWorksTarget {
	key := a.taxonomyWorksRoundTargetKey(reqCtx, kind, name)
	if key == "" {
		return taxonomyWorksTarget{}
	}
	target, ok := a.taxonomyWorksRounds.get(key, time.Now())
	if !ok {
		return taxonomyWorksTarget{}
	}
	return target
}

func taxonomyWorksPath(kind taxonomyDetailKind, virtualID string) string {
	return "/" + kind.route + "/" + virtualID + "/Credits"
}

// taxonomyWorksViewServers names the authorized servers that provably own one
// entity, in configuration order. The temporary online flag is deliberately
// excluded: a server that drops for a moment must not invalidate the frozen
// round that was built while it was readable.
func (a *App) taxonomyWorksViewServers(reqCtx *RequestContext, target taxonomyWorksTarget) []string {
	owned := map[string]bool{}
	for _, instance := range target.Instances {
		if instance.ServerID != "" {
			owned[instance.ServerID] = true
		}
	}
	cfg := a.ConfigStore.Snapshot()
	servers := make([]string, 0, len(owned))
	for _, upstream := range cfg.Upstream {
		if owned[upstream.ID] && a.canUseAggregatedServer(reqCtx, upstream.ID) {
			servers = append(servers, upstream.ID)
		}
	}
	return servers
}

// taxonomyWorksScope resolves the readable copies of one entity in configuration
// order. Only servers that provably own the entity are queried; an in-scope
// owner that is offline makes the listing incomplete instead of exact.
func (a *App) taxonomyWorksScope(reqCtx *RequestContext, target taxonomyWorksTarget) (clients []*UpstreamClient, missing int) {
	owned := map[string]bool{}
	for _, instance := range target.Instances {
		if instance.ServerID != "" {
			owned[instance.ServerID] = true
		}
	}
	cfg := a.ConfigStore.Snapshot()
	for _, upstream := range cfg.Upstream {
		if !owned[upstream.ID] || !a.canUseAggregatedServer(reqCtx, upstream.ID) {
			continue
		}
		client := a.Upstream.ClientByID(upstream.ID)
		if client == nil || !client.IsOnline() {
			missing++
			continue
		}
		clients = append(clients, client)
	}
	return clients, missing
}

// taxonomyWorksBuild prepares the fresh-round collector for one entity's works.
// The virtual filter ID goes to the shared scanner, which translates it per
// server and turns a server that does not own the entity into a complete empty
// result. query carries the client's own filters and sort.
//
// Only the person credits chain is wired here; the other taxonomy works filters
// belong to the ordinary Items path, which owns their per-server translation
// (translateTaxonomyFilterQuery is that shared seam).
func (a *App) taxonomyWorksBuild(w http.ResponseWriter, r *http.Request, kind taxonomyDetailKind, target taxonomyWorksTarget, query url.Values) (catalogBrowseBuild, bool) {
	reqCtx := requestContextFrom(r.Context())
	if kind.worksFilter != "PersonIds" {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"kind":      "taxonomy-works-unsupported",
			"message":   "该类型暂不支持作品列表",
			"retryable": false,
		})
		return nil, false
	}
	// Local per-user state filters cannot be answered from the shared upstream
	// account: its watched/played flags belong to another user. The ordinary
	// catalog path replaces them with the local filter; this works listing has
	// no such filter yet, so it refuses explicitly instead of returning someone
	// else's rows.
	if isUserRestricted(r) && fallbackCarriesLocalStateFilters(query) {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"kind":      "taxonomy-works-local-state-unsupported",
			"message":   "作品列表暂不支持本地观看状态筛选",
			"retryable": false,
		})
		return nil, false
	}
	clients, missing := a.taxonomyWorksScope(reqCtx, target)
	if len(clients) == 0 {
		if missing > 0 {
			writeTaxonomyDetailIncomplete(w, "works-upstream-offline")
		} else {
			a.writeRouteAccessError(w, http.StatusForbidden)
		}
		return nil, false
	}
	// Paging belongs to the proxy: the frozen round cuts the page after
	// authorization and deduplication. A virtual ParentId means nothing to a
	// works filter, so it is not forwarded as an upstream container.
	scanQuery := cloneValues(query)
	deleteQueryValues(scanQuery, "StartIndex", "Limit", catalogBrowseParam, "ParentId", "parentId", "parentid")
	setQueryValue(scanQuery, "Recursive", "true")
	setQueryValue(scanQuery, kind.worksFilter, target.VirtualID)
	appendTaxonomyWorksFields(scanQuery)
	build := func() ([]map[string]any, bool, bool) {
		results, incomplete := a.fetchCatalogCountCandidates(r.Context(), reqCtx, clients, scanQuery)
		merged, items, incompleteOut, ok := a.finalizeCatalogRootCandidates(r, results, incomplete, false)
		if !ok || !a.parentalResponseReady(w, r, merged) {
			return nil, false, false
		}
		incompleteOut = incompleteOut || missing > 0 || incompleteResultsMarked(w) || payloadMarksIncomplete(merged)
		if _, unconfirmed := a.parentalReadCounts(r); unconfirmed > 0 {
			incompleteOut = true
		}
		if err := sortCatalogItems(items, query); err != nil {
			writeCatalogSortError(w, err)
			return nil, false, false
		}
		if incompleteOut {
			a.warnTruncatedMerge(len(items))
		}
		return items, incompleteOut, true
	}
	return build, true
}

// appendTaxonomyWorksFields asks the upstream for the fields parental filtering,
// episode identity and deduplication read, without dropping what the client
// already requested.
func appendTaxonomyWorksFields(query url.Values) {
	wanted := []string{"OfficialRating", "CustomRating", "Type", "ParentId", "SeriesId", "SeasonId", "ProviderIds", "ProductionYear"}
	key := queryKey(query, "Fields")
	if key == "" {
		key = "Fields"
	}
	existing := splitQueryList(strings.Join(query[key], ","))
	seen := make(map[string]bool, len(existing))
	fields := make([]string, 0, len(existing)+len(wanted))
	for _, field := range existing {
		lower := strings.ToLower(field)
		if seen[lower] {
			continue
		}
		seen[lower] = true
		fields = append(fields, field)
	}
	for _, field := range wanted {
		lower := strings.ToLower(field)
		if seen[lower] {
			continue
		}
		seen[lower] = true
		fields = append(fields, field)
	}
	setQueryValue(query, key, strings.Join(fields, ","))
}

// deleteQueryValues removes every case variant of the given parameters.
func deleteQueryValues(values url.Values, names ...string) {
	for key := range values {
		for _, name := range names {
			if strings.EqualFold(key, name) {
				delete(values, key)
				break
			}
		}
	}
}

// taxonomyFilterQueryKeys are the Items filters that carry virtual taxonomy IDs.
// They are translated per server by the shared catalog scan and must not be
// treated as opaque item anchors by the ordinary /Items classifier.
var taxonomyFilterQueryKeys = []string{"GenreIds", "StudioIds", "ArtistIds", "AlbumArtistIds", "MusicGenreIds", "PersonIds"}

// isTaxonomyFilterQueryKey reports whether name is one of the per-server
// translatable taxonomy filters. Case-insensitive, like every Emby parameter.
func isTaxonomyFilterQueryKey(name string) bool {
	for _, key := range taxonomyFilterQueryKeys {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

// taxonomyFilterUnknownID reports whether a taxonomy filter value names a virtual
// ID this proxy has no mapping for. 未知虚拟 ID 无法翻译到任何一台服务器：把它
// 当成「已确认没有任何作品」会把一个无法确认的候选集伪装成完整答案，因此调用
// 方必须按既有 incomplete 合同回答下界；而「已知实体但该服务器没有副本」仍然
// 是该服务器的 complete-empty，不是缺行。
func (a *App) taxonomyFilterUnknownID(values url.Values) bool {
	if a == nil || a.IDStore == nil {
		return false
	}
	for _, key := range taxonomyFilterQueryKeys {
		raw := queryValue(values, key)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		for _, part := range strings.Split(raw, ",") {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if a.IDStore.ResolveVirtualID(id) == nil {
				return true
			}
		}
	}
	return false
}

// taxonomyFilterMissingOwners counts the in-scope servers that provably own a
// taxonomy entity named by the query filter but are currently offline. 返回 -1
// 表示查询不带分类过滤条件，调用方沿用整 scope 的既有不可用统计。
//
// 过滤之后的候选集只可能来自「拥有该分类实体」的服务器；一台不拥有该实体的
// 上游即使掉线也不会让这一轮少行，不能因此把结果标成不完整。反过来，拥有实体
// 的副本掉线时这一轮确实只拿到下界，必须走既有 incomplete 合同。
func (a *App) taxonomyFilterMissingOwners(reqCtx *RequestContext, query url.Values) int {
	owners := map[string]struct{}{}
	found := false
	for _, key := range taxonomyFilterQueryKeys {
		raw := queryValue(query, key)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		found = true
		for _, part := range strings.Split(raw, ",") {
			id := strings.TrimSpace(part)
			if id == "" || a.IDStore == nil {
				continue
			}
			resolved := a.IDStore.ResolveVirtualID(id)
			if resolved == nil {
				continue
			}
			owners[resolved.ServerID] = struct{}{}
			for _, other := range resolved.OtherInstances {
				owners[other.ServerID] = struct{}{}
			}
		}
	}
	if !found {
		return -1
	}
	online := make(map[string]struct{})
	for _, client := range a.allowedClients(reqCtx) {
		online[client.ID] = struct{}{}
	}
	missing := 0
	for serverID := range owners {
		if !a.canUseAggregatedServer(reqCtx, serverID) {
			continue
		}
		if _, ok := online[serverID]; !ok {
			missing++
		}
	}
	return missing
}

// translateTaxonomyFilterQuery rewrites every virtual taxonomy filter in query
// to the ids of one upstream. It reports false when a filter names an entity
// that server does not own: querying it without the filter would return that
// server's whole library, so the caller must skip the server instead.
//
// 普通 Items 查询（PersonIds/StudioIds/ArtistIds 等）和有界目录扫描共用这一
// 个接线：每个服务器只看到自己副本的原始 ID，跨服按虚拟实体合并。已知实体但
// 该服务器没有副本时按「该服务器没有这个实体」的 complete-empty 处理，不把
// 过滤条件删掉去扫整库；完全未知的虚拟 ID 由调用方先经 taxonomyFilterUnknownID
// 判成 incomplete 下界，不会被误当成确定的空集。
func (a *App) translateTaxonomyFilterQuery(values url.Values, serverID string) (url.Values, bool) {
	translated := cloneValues(values)
	for _, key := range taxonomyFilterQueryKeys {
		raw := queryValue(translated, key)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		ids, ok := a.translateTaxonomyIDs(raw, serverID)
		if !ok {
			return nil, false
		}
		setQueryValue(translated, key, ids)
	}
	return translated, true
}
