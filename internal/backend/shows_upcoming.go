package backend

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// handleShowsUpcoming aggregates every upstream's upcoming episodes. The full
// merged candidate set is ordered and paged locally; a partial answer keeps the
// incomplete marker and a lower-bound total.
func (a *App) handleShowsUpcoming(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	defer a.retryForbiddenOnActivity(reqCtx)
	query := cloneValues(r.URL.Query())
	addCatalogSortFields(query, url.Values{"SortBy": {"PremiereDate"}})

	clients := a.allowedClients(reqCtx)
	budget := catalogFetchBudget(reqCtx)
	incomplete := false
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	var parent *routeResolution
	if parentID != "" {
		resolved, status := a.resolveRouteForRequest(reqCtx, parentID)
		if status != 0 {
			incomplete = true
		} else {
			parent = resolved
		}
	}
	parentInstances := upcomingParentInstances(parent)

	active := make([]*UpstreamClient, 0, len(clients))
	tasks := make([]upstreamTask, 0, len(clients))
	for _, client := range clients {
		clientQuery := cloneValues(query)
		setQueryValue(clientQuery, "UserId", client.clientUserID())
		if parentID != "" {
			original, ok := parentInstances[client.ID]
			if !ok {
				continue
			}
			setQueryValue(clientQuery, "ParentId", original)
		}
		c := client
		q := clientQuery
		index := len(active)
		active = append(active, c)
		tasks = append(tasks, upstreamTask{
			index:  index,
			client: c,
			kind:   "/Shows/Upcoming",
			fn: func(ctx context.Context) upstreamItemsResult {
				items, complete, truncated, err := a.fetchMergedItemsFromUpstream(ctx, reqCtx, c, "/Shows/Upcoming", q, nil, budget)
				return catalogFetchResult(c, items, complete, truncated, err)
			},
		})
	}
	results, fetchIncomplete := a.runCatalogFetchTasks(r.Context(), reqCtx, active, tasks, nil)
	a.writeUpcomingResponse(w, r, results, incomplete || fetchIncomplete)
}

// upcomingParentInstances maps each known copy server to its original parent
// ID, so a virtual ParentId reaches only the upstream that owns it.
func upcomingParentInstances(parent *routeResolution) map[string]string {
	instances := map[string]string{}
	if parent == nil {
		return instances
	}
	if parent.ServerID != "" && parent.OriginalID != "" {
		instances[parent.ServerID] = parent.OriginalID
	}
	for _, other := range parent.OtherInstances {
		if other.ServerID == "" || other.OriginalID == "" {
			continue
		}
		if _, exists := instances[other.ServerID]; !exists {
			instances[other.ServerID] = other.OriginalID
		}
	}
	return instances
}

func (a *App) writeUpcomingResponse(w http.ResponseWriter, r *http.Request, results []upstreamItemsResult, incomplete bool) {
	if requestAbandoned(r.Context()) {
		return
	}
	results = a.parentalVisibleResults(r, results)
	items := a.mergeRoundRobinItemsWithOptions(results, a.clientFacingUserIDFor(r), mergeOptions{deferPersist: true})
	sortUpcomingItems(items)
	payload := paginateItems(items, r.URL.Query())
	if incomplete {
		markIncompleteResults(w, payload)
	}
	if !a.strictSanitizedUserDataItems(w, r, asItems(payload)) {
		return
	}
	a.sanitizeRestrictedItemMedia(r, asItems(payload))
	if !a.parentalResponseReady(w, r, payload) || !a.persistPageOrUnavailable(w, payload) {
		return
	}
	if incompleteResultsMarked(w) {
		markIncompleteResults(w, payload)
	}
	writeJSON(w, http.StatusOK, payload)
}

// sortUpcomingItems orders the whole merged set by premiere day, then series
// name, season and episode.
func sortUpcomingItems(items []map[string]any) {
	sort.SliceStable(items, func(i, j int) bool {
		left, right := items[i], items[j]
		if cmp := compareUpcomingDay(itemText(left, "PremiereDate"), itemText(right, "PremiereDate")); cmp != 0 {
			return cmp < 0
		}
		if cmp := compareCatalogText(itemText(left, "SeriesName"), itemText(right, "SeriesName")); cmp != 0 {
			return cmp < 0
		}
		if cmp := compareCatalogNumber(itemNumber(left, "ParentIndexNumber"), itemNumber(right, "ParentIndexNumber")); cmp != 0 {
			return cmp < 0
		}
		if cmp := compareCatalogNumber(itemNumber(left, "IndexNumber"), itemNumber(right, "IndexNumber")); cmp != 0 {
			return cmp < 0
		}
		leftID, rightID := itemID(left), itemID(right)
		if leftID == rightID {
			return false
		}
		if leftID == "" {
			return false
		}
		if rightID == "" {
			return true
		}
		return leftID < rightID
	})
}

func compareUpcomingDay(left, right string) int {
	leftTime, leftOK := parseCatalogDate(strings.TrimSpace(left))
	rightTime, rightOK := parseCatalogDate(strings.TrimSpace(right))
	if !leftOK || !rightOK {
		return compareCatalogText(left, right)
	}
	ly, lm, ld := leftTime.Date()
	ry, rm, rd := rightTime.Date()
	switch {
	case ly != ry:
		return compareUpcomingInts(ly, ry)
	case lm != rm:
		return compareUpcomingInts(int(lm), int(rm))
	case ld != rd:
		return compareUpcomingInts(ld, rd)
	}
	return 0
}

func compareUpcomingInts(left, right int) int {
	switch {
	case left < right:
		return -1
	case left > right:
		return 1
	default:
		return 0
	}
}
