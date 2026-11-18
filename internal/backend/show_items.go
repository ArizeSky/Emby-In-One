package backend

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

func (a *App) fetchShowPages(ctx context.Context, reqCtx *RequestContext, inst seriesInstance, path string, query url.Values, budget *catalogRequestBudget, page func([]map[string]any)) ([]map[string]any, error) {
	query = cloneValues(query)
	// The browse round id is local paging state and must never reach an upstream.
	// It also means this page already belongs to a frozen round: re-reading the
	// series here would move nothing, it would only duplicate a scan the round
	// owns, so the listing handler answers from the round instead.
	if takeCatalogBrowseID(query) != "" {
		return []map[string]any{}, errShowBrowseRoundPresent
	}
	setQueryValue(query, "Limit", "200")
	setQueryValue(query, "EnableTotalRecordCount", "true")
	query.Del("StartIndex")
	items := []map[string]any{}
	seen := map[string]bool{}
	for offset := 0; ; {
		if err := ctx.Err(); err != nil {
			return items, err
		}
		setQueryValue(query, "StartIndex", strconv.Itoa(offset))
		if !budget.tryAcquire() {
			return items, errParentalBudgetExhausted
		}
		payload, err := inst.Client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, query, nil)
		if err != nil {
			return items, err
		}
		batch := asItems(payload)
		if len(batch) == 0 {
			if block, ok := payload.(map[string]any); ok {
				if total, ok := numericInt(block["TotalRecordCount"]); ok && offset < total {
					return items, fmt.Errorf("upstream show page is incomplete")
				}
			}
			return items, nil
		}
		added := 0
		accepted := []map[string]any{}
		for _, item := range batch {
			id, _ := item["Id"].(string)
			if id == "" {
				return items, fmt.Errorf("upstream show item has no id")
			}
			if id != "" && seen[id] {
				continue
			}
			seen[id] = true
			items = append(items, item)
			accepted = append(accepted, item)
			added++
		}
		if page != nil && len(accepted) > 0 {
			page(accepted)
		}
		offset += len(batch)
		if block, ok := payload.(map[string]any); ok {
			if total, ok := numericInt(block["TotalRecordCount"]); ok && offset >= total {
				return items, nil
			}
		}
		if len(batch) < 200 {
			if block, ok := payload.(map[string]any); !ok || block["TotalRecordCount"] == nil {
				return items, nil
			}
		}
		if added == 0 {
			return items, fmt.Errorf("upstream show pagination did not advance")
		}
	}
}

type showListAvailability struct {
	confirmed  bool
	incomplete bool
	// episodeSources records, per physical series scanned for episodes, whether
	// this request's unfiltered whole-series scan published a complete shared
	// episode inventory. A scan that could not prove completeness keeps its
	// bounded reason instead of being treated as complete (design 6.2).
	episodeSources []showEpisodeSourceAvailability
}

// showEpisodeSourceAvailability is the per-source outcome of one episode scan.
// Published is true only for a whole-series, unfiltered scan that reached an
// upstream end signal and was stored; Reason then is empty.
type showEpisodeSourceAvailability struct {
	ServerID         string
	SeriesOriginalID string
	Published        bool
	Reason           string
}

// writeAvailableShowItems serves one season or episode page.
//
// A show list is a bounded container, so the page is cut from a frozen browse
// round: a request that presents our round id is answered from that round or
// refused (409), never from a live page, and a round-less request freezes the
// round its continuations will use. The round holds the merged, parental-filtered
// members, so a later upstream scan cannot add, drop or reorder an entry.
func (a *App) writeAvailableShowItems(w http.ResponseWriter, r *http.Request, items []map[string]any, state showListAvailability) {
	query := cloneValues(r.URL.Query())
	// The round id is our own paging state: it never travels upstream and it
	// decides the response below.
	roundID := takeCatalogBrowseID(query)
	if roundID == "" && state.incomplete && !state.confirmed {
		writeJSON(w, http.StatusBadGateway, map[string]any{"kind": "show-list-unavailable", "message": "No upstream could confirm the show list; please retry"})
		return
	}
	// Sparse list DTOs may omit the rating fields entirely; the unified filter
	// confirms missing ratings (with parent inheritance) instead of reading
	// "absent" as "unrated" (plan §8.3/§8.4).
	if !a.parentalResponseReady(w, r, nil) {
		return
	}
	incomplete := state.incomplete
	if roundID == "" && incompleteResultsMarked(w) {
		incomplete = true
	}
	start, limit := catalogBrowseWindow(query)
	reqCtx := requestContextFrom(r.Context())
	resolved, _ := a.resolveRouteForRequest(reqCtx, r.PathValue("seriesId"))
	a.serveItemsListing(w, r, catalogBrowseListing{
		Path:        showBrowsePath(r.URL.Path),
		Query:       query,
		RoundID:     roundID,
		Start:       start,
		Limit:       limit,
		ViewServers: a.browseRouteViewServers(reqCtx, resolved),
		Build: func() ([]map[string]any, bool, bool) {
			return items, incomplete, true
		},
		BuildOnMiss: true,
	})
}
