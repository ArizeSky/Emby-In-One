package backend

import (
	"net/http"
	"net/url"
	"strings"
)

// collectShowEpisodes accepts a season virtual ID in the series path slot.
// When the path ID is locally known as a season it is translated to its owning
// series with SeasonId before the ordinary episode flow runs. A normal series ID
// is never translated and makes the same upstream requests as before. If the
// local mapping cannot tell, the ordinary flow runs first and the upstream item
// is read once only when that flow produced no episodes.
func (a *App) collectShowEpisodes(r *http.Request, resolved *routeResolution) ([]map[string]any, showListAvailability) {
	if translated, seriesResolved, ok := a.translateSeasonRoute(r, resolved, false); ok {
		return a.collectShowEpisodesFor(translated, seriesResolved)
	}
	items, state := a.collectShowEpisodesFor(r, resolved)
	if len(items) > 0 || state.routeIsSeries || requestAbandoned(r.Context()) {
		return items, state
	}
	// The stored episode inventory has no season index, so it is read only here
	// and never on an ordinary series request.
	translated, seriesResolved, ok := a.translateSeasonRoute(r, resolved, true)
	if !ok {
		translated, seriesResolved, ok = a.probeSeasonRoute(r, resolved)
	}
	if !ok {
		return items, state
	}
	return a.collectShowEpisodesFor(translated, seriesResolved)
}

// translateSeasonRoute rewrites a request whose series path ID names a season:
// the path ID becomes the owning series and SeasonId carries the season unless
// the client already sent one. The original request stays untouched so the
// browse round identity (path and query) is the same on every page.
func (a *App) translateSeasonRoute(r *http.Request, resolved *routeResolution, useInventory bool) (*http.Request, *routeResolution, bool) {
	seasonID := r.PathValue("seriesId")
	if seasonID == "" || a == nil || a.IDStore == nil {
		return nil, nil, false
	}
	reqCtx := requestContextFrom(r.Context())
	seriesID, seriesResolved, ok := a.resolveSeasonSeries(reqCtx, seasonID, resolved, useInventory)
	if !ok {
		return nil, nil, false
	}
	return withSeasonRoute(r, seriesID, seasonID), seriesResolved, true
}

// resolveSeasonSeries finds the owning series from local mappings and records:
// the season resource-parent edges and, when useInventory is set, the shared
// episode inventory. The route
// instance is preferred so the translation stays on the copy the client already
// reached.
func (a *App) resolveSeasonSeries(reqCtx *RequestContext, seasonID string, resolved *routeResolution, useInventory bool) (string, *routeResolution, bool) {
	instances := a.IDStore.PhysicalInstances(seasonID)
	if len(instances) == 0 {
		return "", nil, false
	}
	ordered := make([]AdditionalInstance, 0, len(instances))
	if resolved != nil {
		for _, instance := range instances {
			if instance.ServerID == resolved.ServerID && instance.OriginalID == resolved.OriginalID {
				ordered = append(ordered, instance)
			}
		}
	}
	for _, instance := range instances {
		if resolved != nil && instance.ServerID == resolved.ServerID && instance.OriginalID == resolved.OriginalID {
			continue
		}
		ordered = append(ordered, instance)
	}
	for _, instance := range ordered {
		parents := a.IDStore.resourceParentIDs("season", instance.ServerID, instance.OriginalID)
		if len(parents) == 0 && useInventory && a.EpisodeInventory != nil {
			if parent := a.EpisodeInventory.seriesOriginalIDForSeason(instance.ServerID, instance.OriginalID); parent != "" {
				parents = []string{parent}
			}
		}
		for _, parent := range parents {
			seriesID := a.IDStore.existingVirtualID(parent, instance.ServerID)
			if seriesID == "" {
				seriesID = a.IDStore.GetOrCreateVirtualID(parent, instance.ServerID)
			}
			if seriesID == "" {
				continue
			}
			seriesResolved, status := a.resolveRouteForRequest(reqCtx, seriesID)
			if status != 0 || seriesResolved == nil {
				continue
			}
			return seriesID, seriesResolved, true
		}
	}
	return "", nil, false
}

// probeSeasonRoute reads the path item once from the upstream that owns it and
// translates the request when that item proves it is a Season with a SeriesId.
// The verified edge is registered so later requests resolve locally.
func (a *App) probeSeasonRoute(r *http.Request, resolved *routeResolution) (*http.Request, *routeResolution, bool) {
	if resolved == nil || resolved.Client == nil || resolved.OriginalID == "" || a.IDStore == nil {
		return nil, nil, false
	}
	seasonID := r.PathValue("seriesId")
	if seasonID == "" {
		return nil, nil, false
	}
	reqCtx := requestContextFrom(r.Context())
	if !requestCatalogBudget(reqCtx).tryAcquire() {
		return nil, nil, false
	}
	payload, err := resolved.Client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet,
		"/Users/"+resolved.Client.clientUserID()+"/Items/"+url.PathEscape(resolved.OriginalID), url.Values{"Fields": {"Type,SeriesId"}}, nil)
	if err != nil {
		return nil, nil, false
	}
	item, ok := payload.(map[string]any)
	if !ok {
		return nil, nil, false
	}
	seriesOriginal := itemText(item, "SeriesId")
	if seriesOriginal == "" {
		return nil, nil, false
	}
	if itemType := itemText(item, "Type"); itemType != "" && !strings.EqualFold(itemType, "Season") {
		return nil, nil, false
	}
	a.IDStore.RegisterResourceParent("season", resolved.ServerID, resolved.OriginalID, seriesOriginal)
	seriesID := a.IDStore.existingVirtualID(seriesOriginal, resolved.ServerID)
	if seriesID == "" {
		seriesID = a.IDStore.GetOrCreateVirtualID(seriesOriginal, resolved.ServerID)
	}
	if seriesID == "" {
		return nil, nil, false
	}
	seriesResolved, status := a.resolveRouteForRequest(reqCtx, seriesID)
	if status != 0 || seriesResolved == nil {
		return nil, nil, false
	}
	return withSeasonRoute(r, seriesID, seasonID), seriesResolved, true
}

// withSeasonRoute clones the request for the translated series route. The client
// URL is left unchanged for the browse round identity.
func withSeasonRoute(r *http.Request, seriesID, seasonID string) *http.Request {
	translated := r.Clone(r.Context())
	translated.SetPathValue("seriesId", seriesID)
	query := cloneValues(r.URL.Query())
	if queryValue(query, "SeasonId") == "" {
		setQueryValue(query, "SeasonId", seasonID)
	}
	translated.URL.RawQuery = query.Encode()
	return translated
}

// seriesOriginalIDForSeason answers which physical series owns a season from the
// active episode inventory. It is a read-only fallback for the season route when
// no resource-parent edge was recorded yet.
func (s *episodeInventoryStore) seriesOriginalIDForSeason(serverID, seasonOriginalID string) string {
	if s == nil || s.db == nil || serverID == "" || seasonOriginalID == "" {
		return ""
	}
	seriesID := ""
	err := s.db.withReadLock(func() error {
		stmt, err := s.db.prepare(`
			SELECT e.series_original_id
			FROM episode_inventory_entries e
			JOIN episode_inventory_heads h
			  ON h.server_id = e.server_id
			 AND h.series_original_id = e.series_original_id
			 AND h.source_view_hash = e.source_view_hash
			WHERE e.server_id = ? AND e.season_original_id = ?
			  AND h.active_generation > 0 AND e.generation = h.active_generation
			ORDER BY h.last_access_at DESC, e.series_original_id
			LIMIT 1
		`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(serverID, seasonOriginalID); err != nil {
			return err
		}
		hasRow, err := stmt.step()
		if err != nil {
			return err
		}
		if hasRow {
			seriesID = stmt.columnText(0)
		}
		return nil
	})
	if err != nil {
		return ""
	}
	return seriesID
}
