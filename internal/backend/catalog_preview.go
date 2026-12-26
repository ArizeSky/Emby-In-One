package backend

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const catalogPreviewMaxItems = 100

// catalogPreviewParams are the listing parameters of the web client's library
// page. Any other filter needs the regular listing's per-server translation.
var catalogPreviewParams = map[string]bool{
	"parentid": true, "limit": true, "startindex": true, "sortby": true, "sortorder": true,
	"genres": true, "fields": true, "recursive": true, "includeitemtypes": true,
}

// takeCatalogPreview removes the web client's preview switch from the query and
// reports whether it was set. It is our own parameter and never goes upstream.
func takeCatalogPreview(query url.Values) bool {
	requested := queryValue(query, "EioPreview") == "1"
	deleteQueryValues(query, "EioPreview")
	return requested
}

// serveContainerPreview answers with the first rows of a library in the
// upstream's own order, without collecting the whole library first. The web
// client shows them until the regular listing, requested at the same time,
// replaces them. They are therefore never paged, frozen or given a total, and
// every case the upstream alone cannot answer gets an empty preview.
func (a *App) serveContainerPreview(w http.ResponseWriter, r *http.Request, parentID string, query url.Values, limit int) {
	items, ok := a.containerPreviewItems(r, parentID, query, limit)
	if requestAbandoned(r.Context()) {
		return
	}
	if !ok {
		items = nil
	}
	if !a.strictSanitizedUserDataItems(w, r, items) {
		return
	}
	a.sanitizeRestrictedItemMedia(r, items)
	payload := map[string]any{"Items": toAnySlice(items), "EioPreview": true}
	if !a.persistPageOrUnavailable(w, payload) {
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (a *App) containerPreviewItems(r *http.Request, parentID string, query url.Values, limit int) ([]map[string]any, bool) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || catalogHasRandomSort(query) || validateCatalogSort(query) != nil {
		return nil, false
	}
	// A user-state order cannot be previewed from an upstream-sorted window:
	// the shared account would choose which rows are shown.
	if catalogHasUserStateSort(query) {
		return nil, false
	}
	for key := range query {
		if !catalogPreviewParams[strings.ToLower(key)] {
			return nil, false
		}
	}
	// The low-memory profile caps catalog requests; a preview is not worth a slot.
	if a.catalogSlots != nil || a.parentalSessionFor(r).restricted() {
		return nil, false
	}
	resolved, status := a.resolveRouteForRequest(reqCtx, parentID)
	if status != 0 || resolved == nil {
		return nil, false
	}
	// Even copies on the same server may have different contents.
	instances := a.collectAllowedInstances(reqCtx, resolved)
	if len(instances) != 1 || instances[0].ServerID != resolved.ServerID {
		return nil, false
	}
	client := instances[0].Client
	if limit <= 0 || limit > catalogPreviewMaxItems {
		limit = catalogPreviewMaxItems
	}
	ensureCatalogSortFields(query)
	setQueryValue(query, "ParentId", resolved.OriginalID)
	setQueryValue(query, "UserId", client.clientUserID())
	setQueryValue(query, "StartIndex", "0")
	setQueryValue(query, "Limit", strconv.Itoa(limit))
	setQueryValue(query, "EnableTotalRecordCount", "false")
	payload, err := client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Users/"+client.clientUserID()+"/Items", query, nil)
	if err != nil {
		return nil, false
	}
	rows := asItems(payload)
	if len(rows) > limit {
		// The upstream ignored the window, so its order cannot be trusted either.
		return nil, false
	}
	results := []upstreamItemsResult{{ServerID: client.ID, Items: rows}}
	items := a.mergeRoundRobinItemsWithOptions(results, a.clientFacingUserIDFor(r), mergeOptions{deferPersist: true})
	return items, a.sortCatalogItemsForRequest(r, items, query) == nil
}
