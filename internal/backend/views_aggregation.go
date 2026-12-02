package backend

import (
	"context"
	"net/http"
	"time"
)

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
			var items []map[string]any
			for _, item := range asItems(payload) {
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
	if len(onlineClients) > 0 && collection.succeeded == 0 {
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
