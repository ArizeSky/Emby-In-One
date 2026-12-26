package backend

import (
	"net/http"
	"strings"
)

func (a *App) writeMergedParentalResponse(w http.ResponseWriter, r *http.Request, results []upstreamItemsResult, incomplete bool) {
	if requestAbandoned(r.Context()) {
		return
	}
	results = a.parentalVisibleResults(r, results)
	items := a.mergeRoundRobinItemsWithOptions(results, a.clientFacingUserIDFor(r), mergeOptions{deferPersist: true})
	if err := validateCatalogSort(r.URL.Query()); err != nil {
		writeCatalogSortError(w, err)
		return
	}
	if strings.TrimSpace(firstQueryValue(r.URL.Query(), "SortBy", "sortBy")) != "" {
		if err := a.sortCatalogItemsForRequest(r, items, r.URL.Query()); err != nil {
			a.writeCatalogSortFailure(w, err)
			return
		}
	} else if strings.Contains(strings.ToLower(r.URL.Path), "/resume") {
		sortResumeItemsByLastPlayed(items)
	}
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

func (a *App) recordShowDisplaySource(item map[string]any, virtualID, serverID string, batch *idWriteBatch) {
	originalID, _ := item["_originalId"].(string)
	a.IDStore.SetDisplaySource(virtualID, serverID, originalID)
	recordImageSourceTags(batch, virtualID, serverID, originalID, item)
	if tag, ok := primaryImageTag(item); ok {
		batch.SetImageSource(virtualID, "Primary", tag, serverID, originalID)
	}
}

// Identity registration includes denied copies; only visible metadata is filtered.
// This preserves the original virtual ID when the first copy is restricted.
func (a *App) registerSeasonIdentities(rows []map[string]any, serverID string, identities map[int]string, batch *idWriteBatch) {
	for _, item := range rows {
		registerResponseRelations(item, serverID, a.IDStore, batch)
		index, ok := numericInt(item["IndexNumber"])
		id := itemID(item)
		if !ok || id == "" {
			continue
		}
		if virtual := identities[index]; virtual != "" {
			batch.AssociateAdditionalInstance(virtual, id, serverID)
		} else {
			identities[index] = batch.GetOrCreateVirtualID(id, serverID)
		}
	}
}

// Register identity facts before filtering, then build the visible metadata
// view only from allowed concrete copies. Never merge a denied DTO's fields
// and subsequently decide the permissions of the entire identity group.
//
// The first pass is identity-only on purpose: it associates the copies of one
// logical item (so the visible merge and later pages keep a stable virtual id),
// but it must not publish the denied copy as the global display/image route for
// that id. Otherwise a group with no visible copy at all would leave a source
// pointing at an invisible instance behind (review C-14). The visible merge that
// follows writes the display/image sources for what this user is actually served.
func (a *App) parentalVisibleResults(r *http.Request, results []upstreamItemsResult) []upstreamItemsResult {
	session := a.parentalSessionFor(r)
	if !session.restricted() {
		return results
	}
	facts := make([]upstreamItemsResult, len(results))
	count := 0
	for i, result := range results {
		facts[i] = result
		facts[i].Items = cloneCatalogRawItems(result.Items)
		count += len(result.Items)
	}
	a.mergeRoundRobinIdentityFacts(facts, a.clientFacingUserIDFor(r))
	// Prefetch across independent upstreams. Apply decisions to each server's
	// original window so response order stays independent of fetch timing.
	targets := make([]parentalTarget, 0, count)
	for _, result := range results {
		targets = appendParentalServerTargets(targets, a.Upstream.ClientByID(result.ServerID), result.Items)
	}
	a.prefetchParentalTargets(r, session, targets)
	visible := make([]upstreamItemsResult, len(results))
	for i, result := range results {
		end := len(result.Items)
		visible[i] = result
		visible[i].Items = a.applyParentalTargetDecisions(r, session, targets[:end])
		targets = targets[end:]
	}
	return visible
}
