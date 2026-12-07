package backend

import (
	"net/http"
	"sync"
)

type watchMetadataKey struct{ server, original string }

func (a *App) fetchWatchMetadata(r *http.Request, reqCtx *RequestContext, groups map[string][]string) map[watchMetadataKey]map[string]any {
	fetched := map[watchMetadataKey]map[string]any{}
	session := a.parentalSessionFor(r)
	var mu sync.Mutex
	forEachMetadataUpstream(r.Context(), groups, cap(session.slots), func(serverID string, ids []string) {
		if !a.canUseAggregatedServer(reqCtx, serverID) {
			return
		}
		client := a.Upstream.ClientByID(serverID)
		if client == nil || !client.IsOnline() {
			return
		}
		for start := 0; start < len(ids); start += parentalConfirmBatchSize {
			end := min(start+parentalConfirmBatchSize, len(ids))
			if r.Context().Err() != nil {
				return
			}
			if session.restricted() && !session.catalog.tryAcquire() {
				session.note(parentalUnconfirmed)
				return
			}
			items, err := a.fetchMetadataBatch(r.Context(), reqCtx, session, client, ids[start:end],
				"BasicSyncInfo,CanDelete,PrimaryImageAspectRatio,Overview,DateCreated,MediaSources,SortName,Studios,Taglines,Genres,CommunityRating,OfficialRating,CustomRating,Type,SeriesId,SeasonId,ParentId,CumulativeRunTimeTicks,Chapters,ProviderIds")
			if err != nil {
				if session.restricted() {
					session.note(parentalUnconfirmed)
				}
				continue
			}
			requested, seen := map[string]bool{}, map[string]bool{}
			for _, id := range ids[start:end] {
				requested[id] = true
			}
			var rows []map[string]any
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
	})
	if len(groups) != 0 && session.restricted() && r.Context().Err() != nil {
		session.note(parentalUnconfirmed)
	}

	return fetched
}
