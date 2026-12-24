package backend

import (
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
)

type watchMetadataKey struct{ server, original string }

func (a *App) fetchWatchMetadata(r *http.Request, reqCtx *RequestContext, groups map[string][]string) (map[watchMetadataKey]map[string]any, bool) {
	fetched := map[watchMetadataKey]map[string]any{}
	session := a.parentalSessionFor(r)
	var mu sync.Mutex
	var incomplete atomic.Bool
	fields := url.Values{"Fields": {"BasicSyncInfo,CanDelete,PrimaryImageAspectRatio,Overview,DateCreated,MediaSources,SortName,Studios,Taglines,Genres,CommunityRating,OfficialRating,CustomRating,Type,SeriesId,SeasonId,ParentId,CumulativeRunTimeTicks,Chapters,ProviderIds"}}
	addCatalogSortFields(fields, r.URL.Query())
	// Try every server's batch routes before spending the shared HTTP
	// budget on one-item reads. A rejected batch must not starve peers.
	fallback := make(map[string][]string)
	read := func(details bool) func(string, []string) {
		return func(serverID string, ids []string) {
			if !a.canUseAggregatedServer(reqCtx, serverID) {
				incomplete.Store(true)
				return
			}
			client := a.Upstream.ClientByID(serverID)
			if client == nil || !client.IsOnline() {
				incomplete.Store(true)
				return
			}
			lookup := metadataLookup{app: a, reqCtx: reqCtx, client: client, session: session, takeBudget: session.catalog.tryAcquire}
			for start := 0; start < len(ids); start += parentalConfirmBatchSize {
				if r.Context().Err() != nil {
					return
				}
				batch := ids[start:min(start+parentalConfirmBatchSize, len(ids))]
				query := metadataQuery(client, batch, fields.Get("Fields"))
				var payload any
				if details {
					var partial bool
					payload, partial = lookup.details(r.Context(), query, batch)
					if partial {
						incomplete.Store(true)
					}
				} else {
					var err error
					payload, err = lookup.batch(r.Context(), "/Items", query)
					if canFallbackMetadataBatch(r.Context(), err) {
						mu.Lock()
						fallback[serverID] = append(fallback[serverID], batch...)
						mu.Unlock()
						continue
					}
					if err != nil {
						incomplete.Store(true)
					}
				}
				requested, seen := map[string]bool{}, map[string]bool{}
				for _, id := range batch {
					requested[id] = true
				}
				var rows []map[string]any
				items := asItems(payload)
				if block, ok := payload.(map[string]any); ok && incompleteItemWindow(block, len(items), false) {
					incomplete.Store(true)
				}
				for _, item := range items {
					id, _ := item["Id"].(string)
					if requested[id] {
						rows = append(rows, item)
						seen[id] = true
					}
				}
				if session.restricted() && len(seen) < len(requested) {
					session.note(parentalUnconfirmed)
				}
				kept := a.parentalFilterServerItems(r, client, rows)
				mu.Lock()
				for _, item := range kept {
					id, _ := item["Id"].(string)
					fetched[watchMetadataKey{serverID, id}] = item
				}
				mu.Unlock()
			}
		}
	}
	forEachMetadataUpstream(r.Context(), groups, cap(session.slots), read(false))
	forEachMetadataUpstream(r.Context(), fallback, cap(session.slots), read(true))
	if len(groups) != 0 && session.restricted() && r.Context().Err() != nil {
		session.note(parentalUnconfirmed)
	}

	return fetched, incomplete.Load() || r.Context().Err() != nil
}
