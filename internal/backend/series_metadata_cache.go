package backend

import (
	"sync"
	"time"
)

// The parent-series metadata cache is App-level and process-local (design
// §3.2): it holds verified physical Series DTO facts long enough that a page of
// episodes does not re-read every parent series, while staying small enough to
// be irrelevant next to the catalog caches.
const (
	seriesMetadataCacheMaxEntries  = 2048
	seriesMetadataCacheMaxBytes    = 4 << 20
	seriesMetadataCacheTTL         = 10 * time.Minute
	seriesMetadataCacheNegativeTTL = 15 * time.Second
)

// seriesMetadataCacheStatus tells a cached record apart from "no record". A
// negative record is the bounded retry suppression for a failed lookup; it is
// never evidence that a series does not exist.
type seriesMetadataCacheStatus int

const (
	seriesMetadataCachePositive seriesMetadataCacheStatus = iota + 1
	seriesMetadataCacheNegative
	// seriesMetadataCacheDiscoveryComplete records a conclusive provider-id
	// discovery for one physical series, so a direct episode page does not
	// re-query every other server on each page. The cached scan is bound to the
	// upstream content view and the exact peer set; permissions are re-checked
	// by the caller before the record is consulted.
	seriesMetadataCacheDiscoveryComplete
)

type seriesMetadataCacheEntry struct {
	facts     dedupFacts
	status    seriesMetadataCacheStatus
	expiresAt time.Time
	sequence  uint64
	bytes     int
}

// seriesMetadataCache is safe for concurrent use and its zero value is ready:
// the entry map is created by the first write. It owns no goroutine and is
// bounded by both a fixed entry count and an approximate byte budget, evicting
// the oldest insertion first so the same workload always keeps the same
// records.
type seriesMetadataCache struct {
	mu       sync.Mutex
	entries  map[string]seriesMetadataCacheEntry
	bytes    int
	sequence uint64
}

// lookup returns the live record for key. An expired record is dropped on
// sight and reported as absent.
func (c *seriesMetadataCache) lookup(key string, now time.Time) (seriesMetadataCacheEntry, bool) {
	if c == nil || key == "" {
		return seriesMetadataCacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return seriesMetadataCacheEntry{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(c.entries, key)
		c.bytes -= entry.bytes
		if c.bytes < 0 {
			c.bytes = 0
		}
		return seriesMetadataCacheEntry{}, false
	}
	return entry, true
}

// store replaces the record for key. Negative results and completed discovery
// scans have shorter lifetimes than verified facts: the first is only retry
// suppression, the second may be invalidated by an upstream content change.
func (c *seriesMetadataCache) store(key string, facts dedupFacts, status seriesMetadataCacheStatus, now time.Time) {
	if c == nil || key == "" || status == 0 {
		return
	}
	ttl := seriesMetadataCacheTTL
	if status == seriesMetadataCacheNegative {
		ttl = seriesMetadataCacheNegativeTTL
	}
	entry := seriesMetadataCacheEntry{
		facts:     facts,
		status:    status,
		expiresAt: now.Add(ttl),
		bytes:     estimateSeriesMetadataBytes(key, facts),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]seriesMetadataCacheEntry)
	}
	if previous, ok := c.entries[key]; ok {
		c.bytes -= previous.bytes
	}
	c.sequence++
	entry.sequence = c.sequence
	c.entries[key] = entry
	c.bytes += entry.bytes
	c.evictLocked(now)
}

func (c *seriesMetadataCache) evictLocked(now time.Time) {
	for key, entry := range c.entries {
		if now.Before(entry.expiresAt) {
			continue
		}
		delete(c.entries, key)
		c.bytes -= entry.bytes
	}
	for len(c.entries) > seriesMetadataCacheMaxEntries || c.bytes > seriesMetadataCacheMaxBytes {
		oldestKey := ""
		var oldestSequence uint64
		for key, entry := range c.entries {
			if oldestKey == "" || entry.sequence < oldestSequence {
				oldestKey, oldestSequence = key, entry.sequence
			}
		}
		if oldestKey == "" {
			return
		}
		c.bytes -= c.entries[oldestKey].bytes
		delete(c.entries, oldestKey)
	}
	if c.bytes < 0 {
		c.bytes = 0
	}
}

// estimateSeriesMetadataBytes approximates the retained size of one record: the
// key, the facts that carry strings and a fixed per-entry overhead.
func estimateSeriesMetadataBytes(key string, facts dedupFacts) int {
	size := len(key) + len(facts.typ) + len(facts.name) + len(facts.year) + 64
	for provider, providerID := range facts.providers {
		size += len(provider) + len(providerID)
	}
	return size
}
