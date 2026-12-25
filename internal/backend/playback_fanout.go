package backend

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// playbackCandidate is one copy's outcome of the concurrent PlaybackInfo
// stage: its parental verdict and the upstream answer. Identity writes,
// address rewriting and response shaping happen afterwards, serially and in
// copy order, so they behave exactly as they did when copies were fetched one
// after another.
type playbackCandidate struct {
	allowed   bool
	confirmed bool
	payload   any
	binding   *playbackIdentityBinding
	err       error
}

// usable reports whether the copy can be offered for playback. Only such a
// copy starts the grace period: a denied copy or one without media sources
// must not cut the wait for a slower copy that can actually play.
func (c *playbackCandidate) usable() bool {
	if c == nil || !c.allowed || c.err != nil {
		return false
	}
	data, _ := c.payload.(map[string]any)
	return len(asItems(map[string]any{"Items": data["MediaSources"]})) > 0
}

type playbackFanout struct {
	// results holds the kept outcome per instance index; nil means the copy
	// was dropped at the grace deadline or cancelled.
	results []*playbackCandidate
	// bindings lists every strict attempt reserved by any copy, kept or not,
	// in copy order, so the negotiation can release the unused ones.
	bindings []playbackIdentityBinding
	// truncated is set when a copy was dropped at the grace deadline.
	truncated bool
}

// fetchPlaybackCandidates asks every allowed copy for PlaybackInfo at once.
// Once the first usable copy answers, slower copies get SearchGracePeriod more
// before they are cancelled, the same rule merged item detail uses; waitAll or
// a zero grace waits for every copy. The copy at index required (an explicit
// MediaSourceId selection, -1 for none) is always waited for, and its parental
// denial ends the wait at once because it decides the response. Under strict
// negotiation a preparation error stops the collection: it fails the response
// there. An ordinary request skips such a copy, so it must not cancel the
// others.
// Every worker has exited when this returns, so no reservation can appear
// after the caller has handed the pending set to the negotiation.
func (a *App) fetchPlaybackCandidates(r *http.Request, instances []seriesInstance, restricted bool, query url.Values, body map[string]any, required int, waitAll bool) playbackFanout {
	reqCtx := requestContextFrom(r.Context())
	strict := reqCtx != nil && reqCtx.PlaybackNegotiation != nil
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	fr := r.WithContext(ctx)
	type outcome struct {
		index     int
		candidate *playbackCandidate
	}
	results := make(chan outcome, len(instances))
	var workers sync.WaitGroup
	for index, inst := range instances {
		workers.Add(1)
		go func(index int, inst seriesInstance) {
			defer workers.Done()
			c := &playbackCandidate{allowed: true, confirmed: true}
			if restricted {
				c.allowed, c.confirmed = a.checkInstanceParentalAccess(fr, inst.Client, inst.OriginalID)
				if !c.allowed {
					// A check cut short by the stop is a dropped copy, not an
					// unconfirmable rating.
					if ctx.Err() != nil {
						c.err = context.Canceled
					}
					results <- outcome{index, c}
					return
				}
			}
			// The client only ever holds EIO's virtual user ID, and Emby prefers a
			// UserId in the query or body over the one the request was
			// authenticated as. Forwarding the virtual ID made the upstream look up
			// a user that does not exist there and answer 500.
			instQuery := cloneValues(query)
			setQueryValue(instQuery, "UserId", inst.Client.clientUserID())
			// Only the top-level UserId varies. Outbound preparation and JSON
			// encoding treat the shared DeviceProfile and other nested values as read-only.
			instBody := maps.Clone(body)
			if instBody == nil {
				instBody = map[string]any{}
			}
			if _, sent := instBody["UserId"]; sent {
				instBody["UserId"] = inst.Client.clientUserID()
			}
			translateCurrentPlaySession(instBody, inst.Client.ID, a.IDStore)
			c.payload, c.binding, c.err = a.fetchPlaybackCandidate(fr, inst.Client, inst.OriginalID, instQuery, instBody)
			if restricted && c.err == nil {
				selected := firstNonEmpty(playbackStringField(instBody, "MediaSourceId"), queryValue(instQuery, "MediaSourceId"))
				c.allowed, c.confirmed = a.filterPlaybackVersions(fr, inst.Client, inst.OriginalID, selected, c.payload)
				if ctx.Err() != nil {
					c.err = ctx.Err()
				}
			}
			results <- outcome{index, c}
		}(index, inst)
	}

	fan := playbackFanout{results: make([]*playbackCandidate, len(instances))}
	grace := time.Duration(a.ConfigStore.Snapshot().Timeouts.SearchGracePeriod) * time.Millisecond
	var timer *time.Timer
	var timerC <-chan time.Time
	start := time.Now()
	var firstUsable time.Duration
	requiredDone := required < 0
	expired, fatal := false, false
	received := 0
collect:
	for received < len(instances) {
		select {
		case res := <-results:
			received++
			fan.results[res.index] = res.candidate
			if res.index == required {
				requiredDone = true
				if !res.candidate.allowed {
					break collect
				}
			}
			if _, ok := asPreparationError(res.candidate.err); ok && strict {
				fatal = true
				break collect
			}
			if expired && requiredDone {
				break collect
			}
			if timer == nil && res.candidate.usable() {
				firstUsable = time.Since(start)
				if !waitAll && grace > 0 {
					timer = time.NewTimer(grace)
					timerC = timer.C
				}
			}
		case <-timerC:
			timerC = nil
			expired = true
			if requiredDone {
				break collect
			}
		case <-ctx.Done():
			break collect
		}
	}
	if timer != nil {
		timer.Stop()
	}
	cancel()
	workers.Wait()
	close(results)
	// Answers that were already complete when collection stopped are kept;
	// copies cancelled by the stop are dropped, and only their reservations
	// survive, for release.
	reserved := make([]*playbackIdentityBinding, len(instances))
	for index, c := range fan.results {
		if c != nil {
			reserved[index] = c.binding
		}
	}
	for res := range results {
		reserved[res.index] = res.candidate.binding
		// After the grace deadline any failure of a copy still in flight is
		// treated as the stop's doing, whatever error the cancelled transport
		// surfaced.
		dropped := errors.Is(res.candidate.err, context.Canceled) || (expired && res.candidate.err != nil)
		if !dropped {
			fan.results[res.index] = res.candidate
			continue
		}
		if !fatal && r.Context().Err() == nil {
			fan.truncated = true
		}
	}
	for _, binding := range reserved {
		if binding != nil {
			fan.bindings = append(fan.bindings, *binding)
		}
	}
	if fan.truncated && a.Logger != nil {
		a.Logger.Infof("PlaybackInfo: itemId=%s first usable copy after %dms; slow copies dropped after %dms grace",
			r.PathValue("itemId"), firstUsable.Milliseconds(), grace.Milliseconds())
	}
	return fan
}
