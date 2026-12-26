package backend

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// mergedItemsScanLimit is the initial stock-upstream window and per-fill row
// budget. Snapshot continuation may collect additional rows on later requests.
const mergedItemsScanLimit = 5000

// upstreamPageLimitCeiling is the per-request item window used for an upstream marked
// pagedScan. A modified Emby deployment can answer a wider window with a bare 400
// instead of clamping it, which would make the whole merged query fail on that server
// and leave the client with the other upstreams only. Requests to such a server are
// therefore issued with this window, and the rest of the candidate set is pulled page
// by page.
const upstreamPageLimitCeiling = 200

// fallbackUpstreamPageLimit is the window used for a second attempt after a pagedScan
// upstream refused even the capped window. It is narrow enough for a server with a
// lower ceiling than the default to still answer instead of being dropped from the
// merge.
const fallbackUpstreamPageLimit = 100

// fetchMergedItemsFromUpstream collects one upstream's raw candidate prefix.
//
// The bounded resumable state lives in the App-local catalogSnapshotStore. This
// method only adapts the existing upstream request (query preparation, shared
// budget, HTTP and response decoding) into a page fetcher, then hands the store
// the resulting raw prefix. The first Fill of an equivalent query collects at
// most the configured round; a later equivalent query continues from the
// retained offset. An upstream marked pagedScan is walked in 200-row windows
// (100 after a 400 fallback), and every incomplete prefix stays marked
// incomplete for the caller.
func (a *App) fetchMergedItemsFromUpstream(ctx context.Context, reqCtx *RequestContext, c *UpstreamClient, pathTemplate string, query url.Values, body any, budget *catalogRequestBudget) (items []map[string]any, complete bool, truncated bool, err error) {
	path := strings.Replace(pathTemplate, "%s", c.clientUserID(), 1)
	paged := c.Config.PagedScan

	// The snapshot key must describe the order the upstream is really asked for:
	// a regular user's user-state sort is replaced, an administrator's is not, and
	// their truncated prefixes hold different rows.
	scanQuery := cloneValues(query)
	if reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
		prepareUpstreamCatalogUserStateSort(scanQuery)
	}

	buildQuery := func(startIndex, window int) (url.Values, error) {
		pageQuery := cloneValues(scanQuery)
		prepareUpstreamCatalogRandom(pageQuery)
		setQueryValue(pageQuery, "EnableTotalRecordCount", "true")
		setQueryValue(pageQuery, "UserId", c.clientUserID())
		if hasBatchIDQuery(pageQuery) {
			translated := translateBatchIDQueryForServer(pageQuery, c.ID, a.IDStore)
			if translated.Err != nil {
				return nil, translated.Err
			}
			if translated.Empty {
				return nil, errBatchQueryNoItems
			}
			pageQuery = translated.Query
		}
		// 未知虚拟分类 ID 无法翻译到任何服务器，候选集只能算下界：返回错误让
		// 上层按 incomplete 合同标记，而不是伪装成空的完整列表。
		if a.taxonomyFilterUnknownID(pageQuery) {
			return nil, errTaxonomyFilterIDUnknown
		}
		// 分类过滤（PersonIds/StudioIds/ArtistIds/GenreIds 等）按服务器翻译成
		// 该服务器自己的原始 ID；翻译不了说明这台服务器没有这个实体，按既有
		// complete-empty 合同跳过它，绝不删掉过滤条件去扫整库。
		translatedQuery, translatable := a.translateTaxonomyFilterQuery(pageQuery, c.ID)
		if !translatable {
			return nil, errTaxonomyQueryNotTranslatable
		}
		pageQuery = translatedQuery
		setQueryValue(pageQuery, "StartIndex", strconv.Itoa(startIndex))
		setQueryValue(pageQuery, "Limit", strconv.Itoa(window))
		return pageQuery, nil
	}

	fetchPage := func(pageCtx context.Context, offset, limit int) (catalogSnapshotPage, error) {
		pageQuery, queryErr := buildQuery(offset, limit)
		if errors.Is(queryErr, errBatchQueryNoItems) || errors.Is(queryErr, errTaxonomyQueryNotTranslatable) {
			return catalogSnapshotPage{Items: []map[string]any{}, Total: 0, HasTotal: true}, nil
		}
		if queryErr != nil {
			return catalogSnapshotPage{}, queryErr
		}
		if !budget.tryAcquire() {
			return catalogSnapshotPage{BudgetExhausted: true}, nil
		}
		// Recorded here and not per aggregated task: a snapshot hit or a joined
		// fill says nothing about whether the upstream answers.
		started := time.Now()
		payload, requestErr := c.RequestJSON(pageCtx, reqCtx, a.Identity, http.MethodGet, path, pageQuery, body)
		c.noteListOutcome(pathTemplate, started, requestErr)
		// pageCtx belongs to the shared fill, ctx to the client request.
		notePhase(ctx, fmt.Sprintf("list[%s,start=%d,limit=%d,rows=%d,ok=%t]", c.Name, offset, limit, len(asItems(payload)), requestErr == nil), started)
		if requestErr != nil {
			if paged && isBadRequestError(requestErr) {
				return catalogSnapshotPage{BadRequest: true}, nil
			}
			return catalogSnapshotPage{}, requestErr
		}
		page := asItems(payload)
		total, hasTotal := totalRecordCount(payload)
		invalidTotal := hasTotal && len(page) > 0 && total < offset+len(page)
		// RequestJSON decoded a fresh tree. Neither the envelope nor the
		// nested rows escape this fetcher except through the returned page.
		return catalogSnapshotPage{Items: page, TransferItems: true, Total: total, HasTotal: hasTotal && !invalidTotal, InvalidTotal: invalidTotal}, nil
	}

	key, keyErr := catalogSnapshotKey(a, reqCtx, c, pathTemplate, scanQuery, body)
	if keyErr != nil {
		return nil, false, true, keyErr
	}
	spec := catalogSnapshotSpec{Paged: paged, RoundCandidates: a.limits().scan}
	if !paged {
		spec.InitialWindow = spec.RoundCandidates
	}
	view, fillErr := a.catalogSnapshots.Fill(ctx, key, spec, fetchPage)
	return view.Items, view.Complete, !view.Complete, fillErr
}

// requestMergedCandidateSet asks the upstreams for the candidate set instead of the
// client's page. Paging belongs to the proxy on this path: the answers are merged and
// deduplicated before the page is cut, so a window forwarded upstream would be cut
// twice — once there, once by paginateItems — and the merged total would be the page
// size rather than the library size, telling the client there is no page 2. The value
// is only a default for the shared query: fetchMergedItemsFromUpstream decides the
// per-request window itself, per upstream.
func (a *App) requestMergedCandidateSet(query url.Values) {
	setQueryValue(query, "StartIndex", "0")
	setQueryValue(query, "Limit", strconv.Itoa(a.limits().scan))
}

// warnTruncatedMerge reports a partial candidate set, whose total is a lower
// bound until a later continuation finishes the scan.
func (a *App) warnTruncatedMerge(count int) {
	if a.Logger == nil || !a.noticeThrottle.allow("merged-scan") {
		return
	}
	a.Logger.Warnf("merged item query has %d confirmed candidates: results are incomplete; the total is a lower bound and later equivalent requests may continue the scan", count)
}

func paginateItems(merged []map[string]any, query url.Values) map[string]any {
	totalCount := len(merged)
	startIndex := 0
	if s := queryValue(query, "StartIndex"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			startIndex = v
		}
	}
	if startIndex > len(merged) {
		startIndex = len(merged)
	}
	merged = merged[startIndex:]
	if lim := queryValue(query, "Limit"); lim != "" {
		if v, err := strconv.Atoi(lim); err == nil && v >= 0 && v < len(merged) {
			merged = merged[:v]
		}
	}
	return map[string]any{
		"Items":            toAnySlice(merged),
		"TotalRecordCount": totalCount,
		"StartIndex":       startIndex,
	}
}

func firstQueryValue(values url.Values, keys ...string) string {
	for _, key := range keys {
		if value := queryValue(values, key); value != "" {
			return value
		}
	}
	return ""
}

// translateTaxonomyIDs rewrites a comma-separated list of virtual taxonomy ids
// (genres/studios/persons/artists) into the ids the given upstream understands.
// It reports false when any id is unknown or belongs to another server, so the
// caller can return an empty result instead of an unfiltered library.
//
// 一个虚拟实体可能由多台服务器的副本证明（primary + OtherInstances），所以翻
// 译必须走已证明的别名族：只在 primary 所在的服务器上翻译会让跨服合并的实体在
// 其他副本服务器上被当成不存在，把有作品的服务器错误地标成 complete-empty。
func (a *App) translateTaxonomyIDs(raw, serverID string) (string, bool) {
	if strings.TrimSpace(raw) == "" || a.IDStore == nil {
		return "", false
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		// 未知 ID 不能当原始 ID 透传给上游：那会绕开虚拟 ID 合同，还可能命中
		// 另一台服务器上同名但无关的实体。与既有行为一致，视为不可翻译。
		if a.IDStore.ResolveVirtualID(id) == nil {
			return "", false
		}
		translated, ok := translateVirtualIDForServer(id, serverID, a.IDStore)
		if !ok {
			return "", false
		}
		out = append(out, translated)
	}
	if len(out) == 0 {
		return "", false
	}
	return strings.Join(out, ","), true
}

// Standalone Latest and series NextUp do not go through Fill. Flag truncation
// only when the request used the full scan window, not Latest's normal
// headroom; a known total beyond the returned rows is a lower bound even at the
// standard scan limit.
func (a *App) scanCapped(payload any, rows, window int) bool {
	if window != a.limits().scan {
		return false
	}
	total, known := totalRecordCount(payload)
	return (known && total > rows) || (!known && rows >= window)
}
