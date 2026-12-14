package backend

import (
	"net/http"
	"sync"
	"time"
)

// Replica demotion: short-lived, memory-only evidence that one physical copy no
// longer has an item. Only an authenticated item-detail 404 counts; 401/403,
// timeouts, rate limits and parental denials do not, and an image or media
// source 404 only says that one resource is missing. A demoted copy is moved
// behind its healthy siblings for request routing; it is never removed, the
// primary mapping and aliases are untouched, and when every usable copy is
// demoted the original order is kept so a recovered copy is still tried.
const (
	replicaDemotionBase = time.Minute
	replicaDemotionMax  = 15 * time.Minute
	// replicaDemotionCap bounds the table; expired entries are dropped first.
	replicaDemotionCap = 4096
)

type replicaDemotion struct {
	strikes int
	until   time.Time
}

// replicaDemotions is safe on its zero value.
type replicaDemotions struct {
	mu      sync.Mutex
	entries map[AdditionalInstance]replicaDemotion
}

// demoted reports whether the copy is still inside its cool-down.
func (d *replicaDemotions) demoted(inst AdditionalInstance, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.entries[inst]
	return ok && now.Before(entry.until)
}

// noteNotFound starts or extends the copy's cool-down: 1, 2, 4, 8 then 15
// minutes for consecutive 404s.
func (d *replicaDemotions) noteNotFound(inst AdditionalInstance, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.entries == nil {
		d.entries = map[AdditionalInstance]replicaDemotion{}
	}
	entry := d.entries[inst]
	if entry.strikes < 8 {
		entry.strikes++
	}
	cool := min(replicaDemotionBase<<(entry.strikes-1), replicaDemotionMax)
	entry.until = now.Add(cool)
	if _, exists := d.entries[inst]; !exists && len(d.entries) >= replicaDemotionCap {
		d.pruneLocked(now)
	}
	d.entries[inst] = entry
}

// noteFound clears the copy's record as soon as it answers again.
func (d *replicaDemotions) noteFound(inst AdditionalInstance) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.entries, inst)
}

func (d *replicaDemotions) pruneLocked(now time.Time) {
	for inst, entry := range d.entries {
		if !now.Before(entry.until.Add(replicaDemotionMax)) {
			delete(d.entries, inst)
		}
	}
	for inst := range d.entries {
		if len(d.entries) < replicaDemotionCap {
			return
		}
		delete(d.entries, inst)
	}
}

// noteItemDetailResult records the outcome of one authenticated item-detail
// read of a physical copy.
func (a *App) noteItemDetailResult(serverID, originalID string, err error) {
	inst := AdditionalInstance{OriginalID: originalID, ServerID: serverID}
	if err == nil {
		a.replicaDemotions.noteFound(inst)
		return
	}
	if resp, ok := asUpstreamResponseError(err); ok && resp.StatusCode == http.StatusNotFound {
		a.replicaDemotions.noteNotFound(inst, time.Now())
	}
}

// routeOrder lists candidate indexes with demoted copies after the others,
// keeping the original order within each group.
func (a *App) routeOrder(candidates []AdditionalInstance) []int {
	order := make([]int, 0, len(candidates))
	var demoted []int
	now := time.Now()
	for index, candidate := range candidates {
		if len(candidates) > 1 && a.replicaDemotions.demoted(candidate, now) {
			demoted = append(demoted, index)
			continue
		}
		order = append(order, index)
	}
	return append(order, demoted...)
}
