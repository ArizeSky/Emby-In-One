package backend

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// Independent upstream chains may overlap, while each chain still processes
// its batches and parent levels in sequence.
func forEachMetadataUpstream[K comparable](ctx context.Context, groups map[K][]string, limit int, fetch func(K, []string)) {
	if len(groups) <= 1 {
		for key, ids := range groups {
			if ctx.Err() == nil {
				fetch(key, ids)
			}
		}
		return
	}
	slots := make(chan struct{}, limit)
	var workers sync.WaitGroup
	defer workers.Wait()
	for key, ids := range groups {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() { <-slots }()
			if ctx.Err() == nil {
				fetch(key, ids)
			}
		}()
	}
}

// Fill missing targets, then each level of distinct parent IDs in batches.
// Detail fallback and concurrent readers share the same memo and budget.
func (a *App) prefetchParentalTargets(r *http.Request, s *parentalReadSession, targets []parentalTarget) {
	groups := map[*UpstreamClient][]string{}
	for _, t := range targets {
		_, presence := classifyItemRating(t.item)
		if t.client != nil && t.original != "" && presence == ratingMissing && !isParentalNavigation(t.item) {
			groups[t.client] = append(groups[t.client], t.original)
		}
	}
	ctx := r.Context()
	forEachMetadataUpstream(ctx, groups, cap(s.slots), func(client *UpstreamClient, ids []string) {
		a.prefetchParentalBatch(r, s, client, ids)
		for depth := 0; depth < maxParentalInheritanceDepth && ctx.Err() == nil; depth++ {
			parents := []string{}
			for _, id := range ids {
				record, ok := s.cached(parentalMetadataKey{client, id})
				if !ok || record.err != nil {
					continue
				}
				_, presence := classifyItemRating(record.item)
				if presence == ratingMissing && needsRatingInheritance(record.item) {
					if parent := nextParentID(record.item, map[string]bool{id: true}); parent != "" {
						parents = append(parents, parent)
					}
				}
			}
			if len(parents) == 0 {
				break
			}
			a.prefetchParentalBatch(r, s, client, parents)
			ids = parents
		}
	})
}

func (a *App) prefetchParentalBatch(r *http.Request, s *parentalReadSession, client *UpstreamClient, ids []string) {
	unique := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if _, ok := s.cached(parentalMetadataKey{client, id}); !ok && !seen[id] {
			unique = append(unique, id)
			seen[id] = true
		}
	}
	for start := 0; start < len(unique); start += parentalConfirmBatchSize {
		end := min(start+parentalConfirmBatchSize, len(unique))
		batch := unique[start:end]
		if r.Context().Err() != nil || !s.takeBudget() {
			return
		}
		rows, err := a.fetchMetadataBatch(r.Context(), requestContextFrom(r.Context()), s, client, batch,
			"OfficialRating,CustomRating,Type,SeriesId,SeasonId,ParentId")
		if err != nil {
			continue // A bounded detail fallback may still confirm the item.
		}
		requested := map[string]bool{}
		for _, id := range batch {
			requested[id] = true
		}
		for _, item := range rows {
			id, _ := item["Id"].(string)
			if !requested[id] {
				continue
			}
			_, presence := classifyItemRating(item)
			// Movies with absent ratings require full detail confirmation.
			// A season/episode with its parent identity can use inheritance.
			complete := presence != ratingMissing || (needsRatingInheritance(item) && nextParentID(item, map[string]bool{id: true}) != "")
			s.store(parentalMetadataKey{client, id}, parentalMetadataRecord{item: item, complete: complete})
		}
	}
}

func (a *App) fetchMetadataBatch(ctx context.Context, reqCtx *RequestContext, s *parentalReadSession, client *UpstreamClient, ids []string, fields string) ([]map[string]any, error) {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload, err := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, "/Items", url.Values{
		"Ids":    {strings.Join(ids, ",")},
		"UserId": {client.clientUserID()},
		"Fields": {fields},
	}, nil)
	if err != nil {
		return nil, err
	}
	return asItems(payload), nil
}
