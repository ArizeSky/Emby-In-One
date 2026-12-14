package backend

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Stale series copy repair (docs/stale-series-copy-repair.md). An upstream that
// rescans its library can give a series a new id while EIO still maps the old
// one. A series list read that answers 404 demotes that physical copy in the
// memory-only replicaDemotions table; the rules below then keep the demoted copy
// out of the places that would otherwise stop the new copy from being found or
// used. No mapping is ever removed: a 404 does not prove a permanent deletion,
// and every issued virtual id must stay resolvable.

// noteShowListResult feeds one series Seasons/Episodes read into the demotion
// table. Only an unfiltered read speaks for an empty/404 series id: with a
// SeasonId filter, either a 404 or an empty 200 can belong to the season alone.
func (a *App) noteShowListResult(inst seriesInstance, suffix string, query url.Values, rowsRead int, err error) {
	if suffix != "Seasons" && suffix != "Episodes" {
		return
	}
	if queryValue(query, "SeasonId") != "" && rowsRead == 0 {
		return
	}
	if err != nil && rowsRead > 0 {
		return
	}
	a.noteItemDetailResult(inst.ServerID, inst.OriginalID, err)
}

// supersededShowCopies drops a demoted copy from a list fan-out when the same
// server still has a copy that is not demoted, so a repaired series stops paying
// one certain 404 per request and its list is no longer marked incomplete. A
// demoted copy without such a sibling is still asked, and its failure is still
// reported as an incomplete list.
func (a *App) supersededShowCopies(instances []seriesInstance) []seriesInstance {
	if len(instances) < 2 {
		return instances
	}
	now := time.Now()
	demoted := make([]bool, len(instances))
	healthy := map[string]bool{}
	for i, inst := range instances {
		demoted[i] = a.replicaDemotions.demoted(AdditionalInstance{OriginalID: inst.OriginalID, ServerID: inst.ServerID}, now)
		if !demoted[i] {
			healthy[inst.ServerID] = true
		}
	}
	kept := make([]seriesInstance, 0, len(instances))
	for i, inst := range instances {
		if demoted[i] && healthy[inst.ServerID] {
			continue
		}
		kept = append(kept, inst)
	}
	return kept
}

// selectHealthyCopies keeps only non-demoted copies when at least one exists,
// otherwise retains the whole eligible set so discovery and inventory never
// collapse to an empty scope.
func (a *App) selectHealthyCopies(eligible []AdditionalInstance, now time.Time) []AdditionalInstance {
	var healthy []AdditionalInstance
	for _, pair := range eligible {
		if !a.replicaDemotions.demoted(pair, now) {
			healthy = append(healthy, pair)
		}
	}
	if len(healthy) > 0 {
		return healthy
	}
	return eligible
}

// seriesScopeCopies is the common physical family used for discovery evidence
// and inventory coverage. If every eligible copy is demoted, retain them all.
func (a *App) seriesScopeCopies(reqCtx *RequestContext, copies []AdditionalInstance, now time.Time) []AdditionalInstance {
	var eligible []AdditionalInstance
	for _, pair := range copies {
		if !a.episodeInventoryServerUsable(reqCtx, pair.ServerID) {
			continue
		}
		eligible = append(eligible, pair)
	}
	return a.selectHealthyCopies(eligible, now)
}

// A replacement series may be linked before its season is repaired. Use the
// full parent family to check coverage, including parents with no season row.
func (a *App) seasonParentFamily(seasons map[AdditionalInstance][]string) []AdditionalInstance {
	var family []AdditionalInstance
	for parent := range seasons {
		if slices.Contains(family, parent) {
			continue
		}
		family = append(family, parent)
		a.IDStore.mu.RLock()
		id := a.IDStore.originalToVirtual[compositeKey(parent.OriginalID, parent.ServerID)]
		a.IDStore.mu.RUnlock()
		if id != "" {
			for _, pair := range a.IDStore.PhysicalInstances(id) {
				family = appendIfMissing(family, pair)
			}
		}
	}
	return family
}

// staleSeasonOwner reports whether every known mapping of the season on this
// server belongs to a demoted series copy other than inst. Only then can the
// season be looked up again under inst: a season that is merely missing from
// a healthy copy is not a stale mapping.
func (a *App) staleSeasonOwner(inst seriesInstance, candidates []AdditionalInstance) bool {
	if len(candidates) == 0 {
		return false
	}
	now := time.Now()
	if a.replicaDemotions.demoted(AdditionalInstance{OriginalID: inst.OriginalID, ServerID: inst.ServerID}, now) {
		return false
	}
	for _, pair := range candidates {
		owners := a.IDStore.resourceParentIDs("season", pair.ServerID, pair.OriginalID)
		if len(owners) != 1 || owners[0] == inst.OriginalID {
			return false
		}
		if !a.replicaDemotions.demoted(AdditionalInstance{OriginalID: owners[0], ServerID: pair.ServerID}, now) {
			return false
		}
	}
	return true
}

// recoverStaleSeason maps a virtual season whose copy on inst's server belongs
// to a stale series id onto the season with the same number under inst. The
// number comes from the season's copy on another server of this request; the
// match must be unique. Any failure leaves the season unmapped (the caller then
// skips this copy, as before). It returns the recovered season id or "".
func (a *App) recoverStaleSeason(ctx context.Context, reqCtx *RequestContext, inst seriesInstance, instances []seriesInstance, virtualSeason string, budget *catalogRequestBudget) string {
	clients := map[string]*UpstreamClient{}
	parents := map[AdditionalInstance]bool{}
	now := time.Now()
	for _, other := range instances {
		if other.ServerID == inst.ServerID || other.Client == nil {
			continue
		}
		pair := AdditionalInstance{OriginalID: other.OriginalID, ServerID: other.ServerID}
		if a.replicaDemotions.demoted(pair, now) {
			continue
		}
		clients[other.ServerID] = other.Client
		parents[pair] = true
	}
	number, found := -1, false
	for _, pair := range a.IDStore.PhysicalInstances(virtualSeason) {
		client := clients[pair.ServerID]
		if client == nil {
			continue
		}
		if !budget.tryAcquire() {
			return ""
		}
		itemPath := "/Items/" + url.PathEscape(pair.OriginalID)
		if userID := client.clientUserID(); userID != "" {
			itemPath = "/Users/" + url.PathEscape(userID) + itemPath
		}
		payload, err := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, itemPath, url.Values{"Fields": {"SeriesId"}}, nil)
		item, ok := payload.(map[string]any)
		if err != nil || !ok || itemText(item, "Id") != pair.OriginalID || itemText(item, "Type") != "Season" {
			continue
		}
		if !parents[AdditionalInstance{OriginalID: itemText(item, "SeriesId"), ServerID: pair.ServerID}] {
			continue
		}
		if number, found = numericInt(item["IndexNumber"]); found {
			break
		}
	}
	if !found {
		return ""
	}
	query := url.Values{"UserId": {inst.Client.clientUserID()}}
	rows, complete, err := a.fetchShowPages(ctx, reqCtx, inst, "/Shows/"+url.PathEscape(inst.OriginalID)+"/Seasons", query, budget, nil)
	a.noteShowListResult(inst, "Seasons", query, len(rows), err)
	if err != nil || !complete {
		return ""
	}
	match := ""
	for _, season := range rows {
		parent := itemText(season, "SeriesId")
		if itemText(season, "Type") != "Season" || parent != "" && parent != inst.OriginalID {
			return ""
		}
		index, ok := numericInt(season["IndexNumber"])
		id := strings.TrimSpace(itemText(season, "Id"))
		if !ok || id == "" {
			return ""
		}
		if index != number {
			continue
		}
		if match != "" && match != id {
			return "" // Two seasons with one number have no unique attribution.
		}
		match = id
	}
	if match == "" {
		return ""
	}
	batch := a.IDStore.beginWriteBatch()
	a.IDStore.registerResourceParent("season", inst.ServerID, match, inst.OriginalID, batch)
	batch.AssociateAdditionalInstance(virtualSeason, match, inst.ServerID)
	if batch.commit() != nil {
		return ""
	}
	if a.Logger != nil {
		a.Logger.Infof("show_list server=%s series=%s season=%d remapped from a stale series copy", inst.ServerID, inst.OriginalID, number)
	}
	return match
}
