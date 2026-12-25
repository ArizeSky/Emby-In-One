package backend

import (
	"errors"
	"net/http"
	"net/url"
)

type routeResolution struct {
	OriginalID     string
	ServerID       string
	Client         *UpstreamClient
	OtherInstances []AdditionalInstance
}

type upstreamItemsResult struct {
	ServerID string
	Items    []map[string]any
	// Err distinguishes "this upstream answered with no items" from "this upstream did not
	// answer", which the index can no longer express now that an empty page is collected
	// from every server alike.
	Err error
	// Complete reports that this server's candidate set was read in full (not just
	// that the last request succeeded). Truncated reports that a scan cap or a
	// known remaining tail left the set incomplete (plan §6.2). The zero value is
	// not "complete": callers that fully read a server must set Complete=true
	// explicitly, so a task that was never wired into the scanner is not silently
	// reported as a partial failure.
	Complete  bool
	Truncated bool
}

// errBatchQueryNotTranslatable marks a request an upstream cannot answer because the batch
// ID query it carries names items that server does not know. It is a failure of that
// server, not an empty result.
var errBatchQueryNotTranslatable = errors.New("batch query is not translatable for this server")

// errTaxonomyQueryNotTranslatable marks a catalog request whose taxonomy filter
// (GenreIds) names an id this server cannot translate. The server is skipped
// rather than queried without the filter, which would return the whole library.
var errTaxonomyQueryNotTranslatable = errors.New("taxonomy query is not translatable for this server")

// errTaxonomyFilterIDUnknown marks a catalog request whose taxonomy filter names
// a virtual ID this proxy has no mapping for. 这不是「该服务器没有这个实体」的
// complete-empty：没有任何服务器能翻译它，候选集只能是下界，所以结果必须按
// incomplete 合同标记，不能当成确切的空集。
var errTaxonomyFilterIDUnknown = errors.New("taxonomy filter id is unknown")

func (a *App) registerMediaRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /Users/{userId}/Items", gzipResponse(a.withContext(a.requireAuth(a.handleUserItems))))
	mux.HandleFunc("GET /Items", gzipResponse(a.withContext(a.requireAuth(a.handleItemsCollection))))
	// Literal segments are more specific than the {itemId} wildcards below, so Go's
	// ServeMux routes these exact Emby endpoints here regardless of registration
	// order. Without them the wildcard handlers treat "Root"/"Counts" as item ids.
	mux.HandleFunc("GET /Users/{userId}/Items/Root", a.withContext(a.requireAuth(a.handleCatalogRoot)))
	mux.HandleFunc("GET /Users/{userId}/Items/root", a.withContext(a.requireAuth(a.handleCatalogRoot)))
	mux.HandleFunc("GET /Items/root", a.withContext(a.requireAuth(a.handleCatalogRoot)))
	mux.HandleFunc("GET /Items/Counts", a.withContext(a.requireAuth(a.handleCatalogItemsCounts)))
	mux.HandleFunc("GET /Users/{userId}/Items/Resume", a.withContext(a.requireAuth(a.handleUserScopedResume)))
	mux.HandleFunc("GET /Users/{userId}/Items/Latest", gzipResponse(a.withContext(a.requireAuth(a.handleUserItemsLatest))))
	mux.HandleFunc("GET /Users/{userId}/Items/{itemId}", gzipResponse(a.withContext(a.requireAuth(a.handleUserItemByID))))
	mux.HandleFunc("GET /Items/{itemId}", gzipResponse(a.withContext(a.requireAuth(a.handleItemByID))))
	mux.HandleFunc("GET /Items/{itemId}/Similar", gzipResponse(a.withContext(a.requireAuth(a.handleItemSimilar))))
	mux.HandleFunc("GET /Items/{itemId}/ThemeMedia", a.withContext(a.requireAuth(a.handleItemThemeMedia)))
	mux.HandleFunc("GET /Shows/NextUp", gzipResponse(a.withContext(a.requireAuth(a.handleShowsNextUp))))
	mux.HandleFunc("GET /Items/{itemId}/PlaybackInfo", a.withContext(a.requireAuth(a.handlePlaybackInfo)))
	mux.HandleFunc("POST /Items/{itemId}/PlaybackInfo", a.withContext(a.requireAuth(a.handlePlaybackInfo)))
	mux.HandleFunc("GET /Videos/{itemId}/{rest...}", a.withContext(a.requireAuth(a.handleVideoProxy)))
	mux.HandleFunc("GET /Audio/{itemId}/{rest...}", a.withContext(a.requireAuth(a.handleAudioProxy)))
	// Some clients (montage, Emby ATV) lowercase the route. Without these the
	// request falls through to the plain pass-through proxy, which forwards the
	// virtual item/mediaSource ids unchanged and the player stalls.
	mux.HandleFunc("GET /videos/{itemId}/{rest...}", a.withContext(a.requireAuth(a.handleVideoProxy)))
	mux.HandleFunc("GET /audio/{itemId}/{rest...}", a.withContext(a.requireAuth(a.handleAudioProxy)))
	mux.HandleFunc("DELETE /Videos/ActiveEncodings", a.withContext(a.requireAuth(a.handleDeleteActiveEncodings)))
	// The detail-page attachment entries (SpecialFeatures, LocalTrailers,
	// Intros, AdditionalParts) are item-scoped reads; item_auxiliary.go owns
	// their identity checks, instance locking and DTO cleanup.
	a.registerItemAuxiliaryRoutes(mux)
	// User-scoped PlaybackInfo and top-level Resume reuse the canonical handlers.
	a.registerUserScopedRoutes(mux)
}

// localMediaContainer reports whether id names an existing proxy-local playlist
// or collection. Detail, image and directory routes call this before any
// physical lookup: a local container has no upstream identity, so its ID must
// never be resolved by IDStore or handed to the ID rewriter. The store lookup is
// only attempted for the recognisable local namespaces.
func (a *App) localMediaContainer(id string) (*localMediaList, bool) {
	if a == nil || a.LocalMediaLists == nil {
		return nil, false
	}
	return a.LocalMediaLists.Container(id)
}

func (a *App) resolveRouteID(id string) *routeResolution {
	resolved := a.IDStore.ResolveVirtualID(id)
	if resolved == nil {
		return nil
	}
	// Try primary instance first
	client := a.Upstream.ClientByID(resolved.ServerID)
	if client != nil && client.IsOnline() && a.isServerAggregationEnabled(resolved.ServerID) {
		return &routeResolution{
			OriginalID:     resolved.OriginalID,
			ServerID:       resolved.ServerID,
			Client:         client,
			OtherInstances: append([]AdditionalInstance(nil), resolved.OtherInstances...),
		}
	}
	// Primary offline — try OtherInstances
	for _, other := range resolved.OtherInstances {
		alt := a.Upstream.ClientByID(other.ServerID)
		if alt != nil && alt.IsOnline() && a.isServerAggregationEnabled(other.ServerID) {
			remaining := make([]AdditionalInstance, 0, len(resolved.OtherInstances))
			remaining = append(remaining, AdditionalInstance{
				OriginalID: resolved.OriginalID,
				ServerID:   resolved.ServerID,
			})
			for _, oi := range resolved.OtherInstances {
				if oi.ServerID != other.ServerID || oi.OriginalID != other.OriginalID {
					remaining = append(remaining, oi)
				}
			}
			return &routeResolution{
				OriginalID:     other.OriginalID,
				ServerID:       other.ServerID,
				Client:         alt,
				OtherInstances: remaining,
			}
		}
	}
	return nil
}

// collectAllowedInstances returns the online instances of an item that the
// current user may access and whose aggregation switch is on. ID mappings are
// global, so an item's OtherInstances can reference upstream servers the user
// has no permission for, or that an administrator paused; both are dropped here
// so no handler forwards a request to them. Admins are filtered too.
func (a *App) collectAllowedInstances(reqCtx *RequestContext, resolved *routeResolution) []seriesInstance {
	instances := buildSeriesInstances(resolved, a.Upstream)
	allowed := make([]seriesInstance, 0, len(instances))
	for _, instance := range instances {
		if a.canUseAggregatedServer(reqCtx, instance.ServerID) {
			allowed = append(allowed, instance)
		}
	}
	return allowed
}

func cloneValues(values url.Values) url.Values {
	cloned := url.Values{}
	for key, rawValues := range values {
		cloned[key] = append([]string(nil), rawValues...)
	}
	return cloned
}

func asItems(payload any) []map[string]any {
	switch typed := payload.(type) {
	case []any:
		items := make([]map[string]any, 0, len(typed))
		for _, raw := range typed {
			if item, ok := raw.(map[string]any); ok {
				items = append(items, item)
			}
		}
		return items
	case map[string]any:
		if rawItems, ok := typed["Items"]; ok {
			return asItems(rawItems)
		}
		if rawItems, ok := typed["items"]; ok {
			return asItems(rawItems)
		}
	}
	return []map[string]any{}
}

// rewriteItems rewrites the resource IDs of a list of items and reports the
// current user's own ID as the response identity. clientUserID is passed in
// explicitly so a background aggregation goroutine can never fall back to the
// global admin placeholder.
func (a *App) rewriteItems(items []map[string]any, serverID string, clientUserID string) []map[string]any {
	cfg := a.ConfigStore.Snapshot()
	// One list, one commit: rewriting the items separately would put one fsync
	// behind each item's IDs. The batch commits before this returns, so the
	// caller still sends nothing the store cannot reproduce after a restart.
	batch := a.IDStore.beginWriteBatch()
	defer batch.commit()
	for _, item := range items {
		originalID, _ := item["Id"].(string)
		rewriteResponseIDsInto(item, serverID, a.IDStore, cfg.Server.ID, clientUserID, batch)
		// The images belong to this server's copy. Without the record, an item that
		// other servers also have loses its tag and asks the copies in turn.
		if virtualID, _ := item["Id"].(string); virtualID != originalID {
			recordImageSourceTags(batch, virtualID, serverID, originalID, item)
			if tag, ok := primaryImageTag(item); ok && !batch.store.isSolePhysicalCopy(virtualID, serverID, originalID) {
				batch.SetImageSource(virtualID, "Primary", tag, serverID, originalID)
			}
		}
	}
	return items
}
