package backend

import (
	"context"
	"net/http"
	"time"
)

// serveShowBrowse looks up continuation pages before it resolves or scans an
// upstream. The concrete series path is part of the round's query identity.
func (a *App) serveShowBrowse(w http.ResponseWriter, r *http.Request, collect func(*http.Request, *routeResolution) ([]map[string]any, showListAvailability)) {
	query := cloneValues(r.URL.Query())
	roundID := takeCatalogBrowseID(query)
	start, limit := catalogBrowseWindow(query)
	related := []string{r.PathValue("seriesId"), firstQueryValue(query, "SeasonId")}
	a.serveItemsListing(w, r, catalogBrowseListing{
		Path:       r.URL.Path,
		Query:      query,
		RoundID:    roundID,
		Start:      start,
		Limit:      limit,
		RelatedIDs: related,
		Build: func() ([]map[string]any, bool, bool) {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 60*time.Second)
			defer cancel()
			r = r.WithContext(ctx)
			reqCtx := requestContextFrom(r.Context())
			resolved, status := a.resolveRouteForRequest(reqCtx, r.PathValue("seriesId"))
			if status != 0 || resolved == nil {
				// A series whose route cannot be resolved is unavailable, not a
				// confirmed empty season/episode list (review C-04).
				if status == 0 {
					status = http.StatusNotFound
				}
				a.writeRouteAccessError(w, status)
				return nil, false, false
			}
			if !a.requireServerAccess(w, r, resolved) {
				return nil, false, false
			}
			items, state := collect(r, resolved)
			if state.incomplete && !state.confirmed {
				writeJSON(w, http.StatusBadGateway, map[string]any{"kind": "show-list-unavailable", "message": "No upstream could confirm the show list; please retry"})
				return nil, false, false
			}
			if !a.parentalResponseReady(w, r, nil) {
				return nil, false, false
			}
			return items, state.incomplete || incompleteResultsMarked(w), true
		},
	})
}
