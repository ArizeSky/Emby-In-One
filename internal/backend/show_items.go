package backend

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// A short page without a total cannot prove completeness for the persistent
// inventory (servers may cap page size below our requested limit), so paging
// keeps requesting from the actual offset until an empty page, an error or the
// request budget runs out. Only an empty end or a consistent count covering
// every distinct row proves that fact; a non-empty short page without a total
// never does on its own.
func (a *App) fetchShowPages(ctx context.Context, reqCtx *RequestContext, inst seriesInstance, path string, query url.Values, budget *catalogRequestBudget, page func([]map[string]any)) ([]map[string]any, bool, error) {
	query = cloneValues(query)
	takeCatalogBrowseID(query)
	setQueryValue(query, "Limit", "200")
	setQueryValue(query, "EnableTotalRecordCount", "true")
	expected := -1
	items := []map[string]any{}
	seen := map[string]bool{}
	for offset := 0; ; {
		if err := ctx.Err(); err != nil {
			return items, false, err
		}
		setQueryValue(query, "StartIndex", strconv.Itoa(offset))
		if !budget.tryAcquire() {
			return items, false, errParentalBudgetExhausted
		}
		payload, err := inst.Client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, query, nil)
		if err != nil {
			return items, false, err
		}
		batch := asItems(payload)
		raw := payload
		block, wrapped := payload.(map[string]any)
		if wrapped {
			raw = block["Items"]
			if raw == nil {
				raw = block["items"]
			}
		}
		rows, valid := raw.([]any)
		accepted := []map[string]any{}
		for _, item := range batch {
			id, _ := item["Id"].(string)
			if id == "" {
				return items, false, fmt.Errorf("upstream show item has no id")
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			items = append(items, item)
			accepted = append(accepted, item)
		}
		if page != nil && len(accepted) > 0 {
			page(accepted)
		}
		// A repeated page can reach the advertised total by raw offset
		// while still missing episodes. Keep the confirmed prefix only.
		if !valid || len(rows) != len(accepted) || payloadMarksIncomplete(block) {
			return items, false, fmt.Errorf("invalid or incomplete upstream show page")
		}
		if block["StartIndex"] != nil {
			if start, ok := numericInt(block["StartIndex"]); !ok || start != offset {
				return items, false, fmt.Errorf("unexpected upstream show page offset")
			}
		}
		if block["TotalRecordCount"] != nil {
			total, ok := numericInt(block["TotalRecordCount"])
			if !ok || total < 0 || expected >= 0 && total != expected {
				return items, false, fmt.Errorf("inconsistent upstream show total")
			}
			expected = total
		}
		offset += len(batch)
		if expected < 0 {
			if len(batch) == 0 {
				return items, true, nil
			}
			continue
		}
		if offset == expected {
			return items, true, nil
		}
		if len(batch) == 0 || offset > expected {
			return items, false, fmt.Errorf("upstream show page is incomplete")
		}
	}
}

type showListAvailability struct {
	completeServers map[string]bool
	persistErr      error
	confirmed       bool
	incomplete      bool
	// routeIsSeries records that the upstream series-identity lookup confirmed
	// the path ID is a Series, so an empty episode list needs no season probe.
	routeIsSeries bool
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
