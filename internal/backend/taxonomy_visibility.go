package backend

import (
	"net/http"
	"net/url"
)

// 名称详情（Persons/Genres/Studios/Artists 等）的候选实体只由服务器授权确定，
// 但「能被按名字读到」并不等于「当前用户可见」：共享上游账号能读到隐藏库和受限级
// 作品的演员/类型/制片厂条目。详情 DTO、同名歧义和图片因此必须在条目级可见性上做
// 证明，判定与普通目录一致：
//
//  1. 在该实体所在服务器上，用该类型的作品过滤条件（PersonIds/GenreIds/...）做一次
//     有界目录候选收集（catalogCompat 的 fetchCatalogScopedCandidatesFromClient）；
//  2. 隐藏库在扫描前就被排除（按可见库逐库扫描），不会因为作品在隐藏库里而把实体
//     当成可见；
//  3. 候选集再走 parentalVisibleResults 的同一套家长过滤；
//  4. 只要还剩至少一条作品，实体就有「已授权且当前可见」的作品证明；一条不剩且扫描
//     完整、家长判定全部确认时，实体确认为不可见。
//
// 证明不了（扫描失败、预算/截断、家长元数据无法确认）时返回 unconfirmed，由调用方
// 按既有 incomplete 合同回答 503，绝不把「无法证明」当成可见。
type taxonomyVisibility int

const (
	// taxonomyVisibilityHidden 表示实体不可见：扫描完整且没有任何可见作品，或该
	// 类型没有作品过滤条件、无法由作品证明（按「做不到证明直接丢弃」处理）。
	taxonomyVisibilityHidden taxonomyVisibility = iota
	// taxonomyVisibilityProven 表示实体由至少一条可见作品证明可见。
	taxonomyVisibilityProven
	// taxonomyVisibilityUnconfirmed 表示可见性无法确认，必须 fail closed。
	taxonomyVisibilityUnconfirmed
)

// proveTaxonomyInstanceVisible 证明某台服务器上的一个物理分类实体是否可见。
// 过滤条件使用实体在该服务器上的虚拟 ID，由共享扫描按服务器翻译回原始 ID，
// 因此跨服合并过的实体也能在它自己的副本上被证明。
func (a *App) proveTaxonomyInstanceVisible(r *http.Request, kind taxonomyDetailKind, instance AdditionalInstance) taxonomyVisibility {
	if kind.worksFilter == "" {
		// 音乐类型等没有已确认的作品过滤条件：无法用作品证明，按不可证明丢弃，
		// 不猜一个未确认的过滤条件去扫上游。
		return taxonomyVisibilityHidden
	}
	if a == nil || a.IDStore == nil || a.Upstream == nil || r == nil ||
		instance.ServerID == "" || instance.OriginalID == "" {
		return taxonomyVisibilityUnconfirmed
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil {
		return taxonomyVisibilityUnconfirmed
	}
	if !a.canUseAggregatedServer(reqCtx, instance.ServerID) {
		// 没有该服务器的授权即没有可见副本；这不是失败。
		return taxonomyVisibilityHidden
	}
	client := a.Upstream.ClientByID(instance.ServerID)
	if client == nil || !client.IsOnline() {
		return taxonomyVisibilityUnconfirmed
	}

	// 虚拟 ID 是共享扫描翻译过滤条件的入口：本请求可能已经证明过跨服别名，也可能
	// 是第一次见到这个物理实体，GetOrCreate 对两种情形都给出该服务器能翻译的 ID。
	virtualID := a.IDStore.GetOrCreateVirtualID(instance.OriginalID, instance.ServerID)
	query := url.Values{}
	setQueryValue(query, "Recursive", "true")
	setQueryValue(query, kind.worksFilter, virtualID)
	appendTaxonomyWorksFields(query)

	hidden := a.hiddenLibrariesFor(reqCtx)[instance.ServerID]
	result := a.fetchCatalogScopedCandidatesFromClient(r.Context(), reqCtx, client, query, hidden, catalogFetchBudget(reqCtx))
	if result.Err != nil {
		return taxonomyVisibilityUnconfirmed
	}
	// 家长过滤与目录一致；只关心「是否还有一条可见作品」，因此不需要完整的
	// 去重/排序尾部流程。
	_, unconfirmedBefore := a.parentalReadCounts(r)
	visible := a.parentalVisibleResults(r, []upstreamItemsResult{result})
	_, unconfirmedAfter := a.parentalReadCounts(r)
	if len(visible) > 0 && len(visible[0].Items) > 0 {
		return taxonomyVisibilityProven
	}
	// 只有完整候选集 + 全部确认的家长判定才能断言「不可见」；否则这一条候选的
	// 可见性仍未知。
	if result.Complete && !result.Truncated && unconfirmedAfter == unconfirmedBefore {
		return taxonomyVisibilityHidden
	}
	return taxonomyVisibilityUnconfirmed
}

// proveTaxonomyCandidatesVisible 过滤按名称解析出的候选集，只保留由可见作品证明
// 的实体。第二个返回值表示是否还有候选的可见性无法确认：此时同名歧义也无法定论，
// 调用方必须给出 incomplete 结果而不是只回答已知可见的那部分。
func (a *App) proveTaxonomyCandidatesVisible(r *http.Request, kind taxonomyDetailKind, candidates []*taxonomyDetailCandidate) ([]*taxonomyDetailCandidate, bool) {
	kept := make([]*taxonomyDetailCandidate, 0, len(candidates))
	unconfirmed := false
	for _, candidate := range candidates {
		switch a.proveTaxonomyInstanceVisible(r, kind, AdditionalInstance{OriginalID: candidate.OriginalID, ServerID: candidate.ServerID}) {
		case taxonomyVisibilityProven:
			kept = append(kept, candidate)
		case taxonomyVisibilityUnconfirmed:
			unconfirmed = true
		}
	}
	return kept, unconfirmed
}

// taxonomyDetailEntityProvable 证明一个已知虚拟 ID 的实体仍然可见。虚拟 ID 只能
// 证明身份，不能证明可见性：隐藏库调整或家长策略收紧后，之前解析过的 ID 必须重新
// 证明。只要有一个已授权在线副本能由可见作品证明即可；副本掉线不影响同一实体在其
// 他副本上的可见性证明，所以离线副本不算 unconfirmed。
func (a *App) taxonomyDetailEntityProvable(r *http.Request, kind taxonomyDetailKind, resolved *routeResolution, instances []AdditionalInstance) (visible, unconfirmed bool) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil {
		return false, true
	}
	ordered := make([]AdditionalInstance, 0, len(instances)+1)
	if resolved != nil {
		ordered = appendIfMissing(ordered, AdditionalInstance{OriginalID: resolved.OriginalID, ServerID: resolved.ServerID})
	}
	for _, instance := range instances {
		ordered = appendIfMissing(ordered, instance)
	}
	for _, instance := range ordered {
		if !a.canUseAggregatedServer(reqCtx, instance.ServerID) {
			continue
		}
		if client := a.Upstream.ClientByID(instance.ServerID); client == nil || !client.IsOnline() {
			continue
		}
		switch a.proveTaxonomyInstanceVisible(r, kind, instance) {
		case taxonomyVisibilityProven:
			return true, false
		case taxonomyVisibilityUnconfirmed:
			unconfirmed = true
		}
	}
	return false, unconfirmed
}
