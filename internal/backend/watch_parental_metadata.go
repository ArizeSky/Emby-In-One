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
	forEachMetadataUpstream(r.Context(), groups, cap(session.slots), func(serverID string, ids []string) {
		if !a.canUseAggregatedServer(reqCtx, serverID) {
			return
		}
		client := a.Upstream.ClientByID(serverID)
		if client == nil || !client.IsOnline() {
			return
		}
		lookup := metadataLookup{app: a, reqCtx: reqCtx, client: client, session: session, takeBudget: session.catalog.tryAcquire}
		for start := 0; start < len(ids); start += parentalConfirmBatchSize {
			end := min(start+parentalConfirmBatchSize, len(ids))
			if r.Context().Err() != nil {
				return
			}
			batch := ids[start:end]
			payload, partial := lookup.items(r.Context(), "/Items", metadataQuery(client, batch, fields.Get("Fields")), batch)
			if partial {
				incomplete.Store(true)
			}
			requested, seen := map[string]bool{}, map[string]bool{}
			for _, id := range batch {
				requested[id] = true
			}
			var rows []map[string]any
			for _, item := range asItems(payload) {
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
	})
	if len(groups) != 0 && session.restricted() && r.Context().Err() != nil {
		session.note(parentalUnconfirmed)
	}

	return fetched, incomplete.Load() || r.Context().Err() != nil
}
