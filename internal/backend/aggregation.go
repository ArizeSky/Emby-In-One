package backend

import (
	"context"
	"errors"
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
	index   int
	stalled bool
	result  upstreamItemsResult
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
	if parentCtx.Err() != nil {
		report.TimedOut = len(tasks)
		report.Incomplete = true
		return nil, report
	}

	// Background context: not tied to the HTTP request, so goroutines survive
	// after the handler returns. Uses globalTimeout as hard deadline.
	bgTimeout := cfg.globalTimeout
	if bgTimeout <= 0 {
		bgTimeout = 15 * time.Second
	}
	// Queued catalog work shares the request's absolute deadline. Grace
	// still detaches late results, but queue time cannot buy a fresh budget.
	if deadline, ok := parentCtx.Deadline(); ok && a.catalogSlots != nil {
		bgTimeout = min(bgTimeout, time.Until(deadline))
	}
	bgCtx, bgCancel := context.WithTimeout(context.Background(), bgTimeout)

	deadline, _ := bgCtx.Deadline()
	bgCtx = context.WithValue(bgCtx, catalogFillDeadlineKey{}, deadline)
	resultCh := make(chan indexedResult, len(tasks))

	stalled, healthy := stalledTasks(tasks)
	for i, task := range tasks {
		go func(t upstreamTask, stalled bool) {
			if a.catalogSlots != nil {
				if stalled && a.stalledSlot != nil {
					// Late requests keep their slot until the timeout. Let the
					// stalled upstreams hold one between them, not all.
					select {
					case a.stalledSlot <- struct{}{}:
						defer func() { <-a.stalledSlot }()
					case <-bgCtx.Done():
						return
					}
				}
				if !a.takeCatalogSlot(bgCtx) {
					return
				}
				defer func() { <-a.catalogSlots }()
			}
			res := t.fn(bgCtx)
			resultCh <- indexedResult{index: t.index, stalled: stalled, result: res}
		}(task, stalled[i])
	}

	// Collect results with optional grace period
	var graceTimer, stalledTimer <-chan time.Time
	collected := make([]indexedResult, 0, len(tasks))
	received := 0
	usable := false // an answer with rows, or a complete empty one

collect:
	for received < len(tasks) {
		select {
		case res := <-resultCh:
			received++
			report.Received++
			if res.result.Err == nil {
				collected = append(collected, res)
				usable = usable || res.result.Complete || len(res.result.Items) > 0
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
			if !res.stalled {
				healthy--
			}
			if stalledTimer == nil && healthy == 0 && usable && received < len(tasks) {
				stalledTimer = time.After(upstreamStallGrace)
			}
		case <-stalledTimer:
			break collect
		case <-graceTimer:
			if parentCtx.Err() == nil {
				report.GraceExpired = true
				if a.Logger != nil {
					a.Logger.Debugf("Aggregation grace period expired: %d/%d servers responded", received, len(tasks))
				}
			}
			break collect
		case <-bgCtx.Done():
			break collect
		case <-parentCtx.Done():
			break collect
		}
	}

	report.TimedOut = len(tasks) - received
	report.Incomplete = report.Incomplete || report.TimedOut > 0
	if report.TimedOut == 0 || requestAbandoned(parentCtx) {
		bgCancel()
	} else {
		a.drainBackgroundResults(bgCtx, bgCancel, resultCh, report.TimedOut)
	}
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
	// The drain registers identities after the request ends and may write
	// relation/image metadata. It is app-owned work, so Close cancels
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
	// A later response that emits these identities makes their mappings durable.
	batch := a.IDStore.beginWriteBatch()
	batch.deferred = true
	defer batch.commit()
	for _, item := range result.Items {
		if originalID, ok := item["Id"].(string); ok && originalID != "" {
			batch.GetOrCreateVirtualID(originalID, result.ServerID)
		}
		rewriteResponseIDsInto(item, result.ServerID, a.IDStore, cfg.Server.ID, a.Auth.ProxyUserID(), batch)
	}
}

// upstreamTask represents a single upstream fetch to be run in parallel.
//
// client and kind are set by listings that may answer without an upstream that
// keeps timing out (upstream_stall.go). A task without them is always awaited.
type upstreamTask struct {
	index  int
	client *UpstreamClient
	kind   string
	fn     func(ctx context.Context) upstreamItemsResult
}

// fanOutClients runs fn for every client in parallel and returns the results in the
// input order, so callers can merge deterministically.
func fanOutClients[T any](ctx context.Context, a *App, clients []*UpstreamClient, fn func(*UpstreamClient) T) []T {
	results := make([]T, len(clients))
	var wg sync.WaitGroup
	for i, client := range clients {
		wg.Add(1)
		go func(index int, c *UpstreamClient) {
			defer wg.Done()
			if a.catalogSlots != nil {
				if !a.takeCatalogSlot(ctx) {
					return
				}
				defer func() { <-a.catalogSlots }()
			}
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

// requestAbandoned reports whether the caller went away (client disconnect or
// an explicit cancel). A passed deadline is not abandonment: the handler still
// answers with the partial results it already holds.
func requestAbandoned(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.Canceled)
}
