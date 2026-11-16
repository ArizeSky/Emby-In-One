package backend

import (
	"context"
	"sort"
	"sync"
	"time"
)

// aggregationConfig controls the behavior of parallel upstream aggregation.
type aggregationConfig struct {
	gracePeriod   time.Duration // 0 = wait for all
	globalTimeout time.Duration // collector deadline; cooperative tasks also observe cancellation
}

// indexedResult pairs a server index with its upstream fetch result.
type indexedResult struct {
	index  int
	result upstreamItemsResult
}

// aggregationReport summarises one parallel aggregation (plan §6.2): how many
// servers were expected, how many answered, how many failed or timed out, and
// whether the merged candidate set is incomplete. Callers use it to attach the
// incomplete-results marker instead of pretending a partial answer is complete.
type aggregationReport struct {
	Expected     int
	Received     int
	Failed       int
	TimedOut     int
	GraceExpired bool
	Truncated    bool
	Incomplete   bool
}

// aggregateUpstreams runs tasks in parallel and returns the results, discarding
// the report. Callers that must surface partial results use
// aggregateUpstreamsWithReport instead.
func (a *App) aggregateUpstreams(parentCtx context.Context, cfg aggregationConfig, tasks []upstreamTask) []upstreamItemsResult {
	results, _ := a.aggregateUpstreamsWithReport(parentCtx, cfg, tasks)
	return results
}

// aggregateUpstreamsWithReport runs tasks in parallel with grace period and
// background completion, and returns both the collected results and a report
// describing what was and was not obtained (plan §6.2).
func (a *App) aggregateUpstreamsWithReport(parentCtx context.Context, cfg aggregationConfig, tasks []upstreamTask) ([]upstreamItemsResult, aggregationReport) {
	report := aggregationReport{Expected: len(tasks)}
	if len(tasks) == 0 {
		return nil, report
	}

	// Background context: not tied to the HTTP request, so goroutines survive
	// after the handler returns. Uses globalTimeout as hard deadline.
	bgTimeout := cfg.globalTimeout
	if bgTimeout <= 0 {
		bgTimeout = 15 * time.Second
	}
	bgCtx, bgCancel := context.WithTimeout(context.Background(), bgTimeout)

	resultCh := make(chan indexedResult, len(tasks))

	for _, task := range tasks {
		go func(t upstreamTask) {
			res := t.fn(bgCtx)
			resultCh <- indexedResult{index: t.index, result: res}
		}(task)
	}

	// Collect results with optional grace period
	var graceTimer <-chan time.Time
	collected := make([]indexedResult, 0, len(tasks))
	received := 0

	for received < len(tasks) {
		select {
		case res := <-resultCh:
			received++
			report.Received++
			if res.result.Err == nil {
				collected = append(collected, res)
				if res.result.Truncated {
					report.Truncated = true
					report.Incomplete = true
				}
				if !res.result.Complete {
					report.Incomplete = true
				}
			} else {
				report.Failed++
				report.Incomplete = true
			}
			if graceTimer == nil && len(collected) > 0 && cfg.gracePeriod > 0 {
				graceTimer = time.After(cfg.gracePeriod)
			}
		case <-graceTimer:
			if a.Logger != nil && received < len(tasks) {
				a.Logger.Debugf("Aggregation grace period expired: %d/%d servers responded", received, len(tasks))
			}
			report.GraceExpired = true
			report.TimedOut = len(tasks) - received
			report.Incomplete = true
			a.drainBackgroundResults(bgCtx, bgCancel, resultCh, len(tasks)-received)
			return orderedAggregationResults(collected), report
		case <-bgCtx.Done():
			report.TimedOut = len(tasks) - received
			report.Incomplete = true
			a.drainBackgroundResults(bgCtx, bgCancel, resultCh, len(tasks)-received)
			return orderedAggregationResults(collected), report
		case <-parentCtx.Done():
			report.TimedOut = len(tasks) - received
			report.Incomplete = true
			a.drainBackgroundResults(bgCtx, bgCancel, resultCh, len(tasks)-received)
			return orderedAggregationResults(collected), report
		}
	}

	// All tasks completed within grace period
	bgCancel()
	return orderedAggregationResults(collected), report
}

// orderedAggregationResults makes identity selection independent of arrival order.
func orderedAggregationResults(collected []indexedResult) []upstreamItemsResult {
	sort.SliceStable(collected, func(i, j int) bool { return collected[i].index < collected[j].index })
	out := make([]upstreamItemsResult, len(collected))
	for i, result := range collected {
		out[i] = result.result
	}
	return out
}

// drainBackgroundResults continues collecting late results in a background goroutine.
// It only performs ID mapping (GetOrCreateVirtualID + AssociateAdditionalInstance),
// not constructing client-facing responses.
func (a *App) drainBackgroundResults(bgCtx context.Context, bgCancel context.CancelFunc, ch <-chan indexedResult, remaining int) {
	if remaining <= 0 {
		bgCancel()
		return
	}
	// The drain writes ID mappings to the shared SQLite connection after the
	// handler that started it is gone: it is app-owned work, so Close cancels
	// it and waits for it before removing the handle (S8). Its own lifetime
	// stays bounded by the aggregation deadline.
	if a.bgWorkCancel != nil {
		a.bgWorkWG.Add(1)
		workCtx := a.bgWorkCtx
		go func() {
			defer a.bgWorkWG.Done()
			defer bgCancel()
			drained := 0
			for drained < remaining {
				select {
				case res := <-ch:
					drained++
					if len(res.result.Items) > 0 {
						a.registerBackgroundIDs(res.result)
					}
				case <-bgCtx.Done():
					return
				case <-workCtx.Done():
					return
				}
			}
		}()
		return
	}
	go func() {
		defer bgCancel()
		drained := 0
		for drained < remaining {
			select {
			case res := <-ch:
				drained++
				if len(res.result.Items) > 0 {
					a.registerBackgroundIDs(res.result)
				}
			case <-bgCtx.Done():
				return
			}
		}
	}()
}

// registerBackgroundIDs creates ID mappings for items from a late-arriving server.
// This ensures that the next search/detail request can find these items.
func (a *App) registerBackgroundIDs(result upstreamItemsResult) {
	cfg := a.ConfigStore.Snapshot()
	// A late result is registered as one unit: the drain runs after the request
	// that started it is gone, so nothing waits for these IDs, and one commit for
	// the whole batch keeps the writer from fsyncing once per item.
	batch := a.IDStore.beginWriteBatch()
	defer batch.commit()
	for _, item := range result.Items {
		if originalID, ok := item["Id"].(string); ok && originalID != "" {
			batch.GetOrCreateVirtualID(originalID, result.ServerID)
		}
		rewriteResponseIDsInto(item, result.ServerID, a.IDStore, cfg.Server.ID, a.Auth.ProxyUserID(), batch)
	}
}

// upstreamTask represents a single upstream fetch to be run in parallel.
type upstreamTask struct {
	index int
	fn    func(ctx context.Context) upstreamItemsResult
}

// fanOutClients runs fn for every client in parallel and returns the results in the
// input order, so callers can merge deterministically.
func fanOutClients[T any](clients []*UpstreamClient, fn func(*UpstreamClient) T) []T {
	results := make([]T, len(clients))
	var wg sync.WaitGroup
	for i, client := range clients {
		wg.Add(1)
		go func(index int, c *UpstreamClient) {
			defer wg.Done()
			results[index] = fn(c)
		}(i, client)
	}
	wg.Wait()
	return results
}

// flattenItems concatenates per-client item slices, preserving client order.
func flattenItems(groups [][]map[string]any) []map[string]any {
	out := make([]map[string]any, 0)
	for _, group := range groups {
		out = append(out, group...)
	}
	return out
}
