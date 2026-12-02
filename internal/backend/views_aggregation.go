package backend

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// errViewsPayloadShape marks a 200 answer that carries no library list: it is
// a malformed response, not a server that has no libraries.
var errViewsPayloadShape = errors.New("views response carries no library list")

// viewsPayloadItems returns the library list of a Views answer. Only an Items
// array (or a bare array) is a list; a missing or non-array Items is reported
// as malformed so it can never pass as a confirmed empty answer.
func viewsPayloadItems(payload any) ([]map[string]any, bool) {
	switch typed := payload.(type) {
	case []any:
		return asItems(typed), true
	case map[string]any:
		if raw, ok := typed["Items"].([]any); ok {
			return asItems(raw), true
		}
	}
	return nil, false
}

// viewsFetchResult is one upstream's answer to /Users/{id}/Views: the raw
// library DTOs, or the error that kept the server from answering.
type viewsFetchResult struct {
	index int
	items []map[string]any
	err   error
}

// viewsCollection is what the request-scoped Views collector obtained.
// results is indexed by the configured client order; a nil entry means the
// server failed or was cut off.
type viewsCollection struct {
	results   [][]map[string]any
	succeeded int
	failed    int
}

// collectUserViews queries every candidate server under one request-scoped
// context. The grace period starts only when a server returns at least one
// visible library; after it expires the remaining servers are cancelled.
// Nothing runs after this returns, so ID mappings are only written by the
// caller for results that are actually served.
func (a *App) collectUserViews(r *http.Request, clients []*UpstreamClient, visible func(*UpstreamClient, map[string]any) bool) viewsCollection {
	collection := viewsCollection{results: make([][]map[string]any, len(clients))}
	if len(clients) == 0 {
		return collection
	}
	cfg := a.ConfigStore.Snapshot()
	timeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	grace := time.Duration(cfg.Timeouts.SearchGracePeriod) * time.Millisecond
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	reqCtx := requestContextFrom(r.Context())

	resultCh := make(chan viewsFetchResult, len(clients))
	for index, client := range clients {
		go func(index int, c *UpstreamClient) {
			query := cloneValues(r.URL.Query())
			query.Set("UserId", c.clientUserID())
			payload, err := c.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, "/Users/"+c.clientUserID()+"/Views", query, nil)
			if err != nil {
				resultCh <- viewsFetchResult{index: index, err: err}
				return
			}
			listed, ok := viewsPayloadItems(payload)
			if !ok {
				resultCh <- viewsFetchResult{index: index, err: errViewsPayloadShape}
				return
			}
			var items []map[string]any
			for _, item := range listed {
				if visible(c, item) {
					items = append(items, item)
				}
			}
			resultCh <- viewsFetchResult{index: index, items: items}
		}(index, client)
	}

	var graceTimer <-chan time.Time
	for received := 0; received < len(clients); {
		select {
		case res := <-resultCh:
			received++
			if res.err != nil {
				collection.failed++
				continue
			}
			collection.succeeded++
			collection.results[res.index] = res.items
			if graceTimer == nil && len(res.items) > 0 && grace > 0 {
				graceTimer = time.After(grace)
			}
		case <-graceTimer:
			collection.failed += len(clients) - received
			return collection
		case <-ctx.Done():
			collection.failed += len(clients) - received
			return collection
		}
	}
	return collection
}

// unavailablePermittedServers counts the servers this user may aggregate that
// are not among the online candidates. A server paused by the administrator or
// outside the user's grants is not a candidate and is not counted.
func (a *App) unavailablePermittedServers(reqCtx *RequestContext, online []*UpstreamClient) int {
	onlineIDs := make(map[string]bool, len(online))
	for _, client := range online {
		onlineIDs[client.ID] = true
	}
	missing := 0
	for _, client := range a.Upstream.Clients() {
		if !onlineIDs[client.ID] && a.canUseAggregatedServer(reqCtx, client.ID) {
			missing++
		}
	}
	return missing
}

// handleUserViews merges the visible libraries of every permitted server in
// configured order. A server that answers with no libraries is a successful
// empty answer; when every candidate fails the request answers 502 instead of
// an empty list, and a partial answer carries the incomplete-results marker.
func (a *App) handleUserViews(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	onlineClients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	multiSource := len(onlineClients) > 1
	hidden := a.hiddenLibrariesFor(reqCtx)

	collection := a.collectUserViews(r, onlineClients, func(c *UpstreamClient, item map[string]any) bool {
		return !isHiddenLibraryItem(hidden, c.ID, item)
	})
	// A permitted server that is offline is an unanswered candidate, not one
	// without libraries: the list is incomplete, and with no answer at all the
	// request fails instead of claiming the user has no libraries.
	collection.failed += a.unavailablePermittedServers(reqCtx, onlineClients)
	if collection.succeeded == 0 && collection.failed > 0 {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed"})
		return
	}
	allViews := make([]map[string]any, 0)
	for index, items := range collection.results {
		c := onlineClients[index]
		for _, item := range items {
			rewritten := deepCloneMap(item)
			rewriteResponseIDs(rewritten, c.ID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
			if multiSource {
				if name, _ := rewritten["Name"].(string); name != "" {
					rewritten["Name"] = name + " (" + c.Name + ")"
				}
			}
			allViews = append(allViews, rewritten)
		}
	}
	payload := map[string]any{
		"Items":            toAnySlice(allViews),
		"TotalRecordCount": len(allViews),
		"StartIndex":       0,
	}
	if collection.failed > 0 {
		markIncompleteResults(w, payload)
	}
	writeJSON(w, http.StatusOK, payload)
}
