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
	// seriesDiscoveryEvidenceTTL is the lifetime of a conclusive copy-search
	// proof that linked a copy: one candidate server was searched for one exact
	// family scope and its copy was registered (review R6). The linked identity
	// makes this the most stable proof.
	seriesDiscoveryEvidenceTTL = 10 * time.Minute
	// seriesDiscoveryEvidenceNegativeTTL is the lifetime of a conclusive "this
	// server holds no copy" conclusion. It is shorter than a linked-copy proof:
	// a library addition can invalidate an absence, so absence is rechecked
	// sooner.
	seriesDiscoveryEvidenceNegativeTTL = 5 * time.Minute
	// seriesDiscoveryEvidenceRetryTTL only suppresses an immediate retry after
	// an inconclusive search. It is deliberately short: an unfinished search
	// must be retried soon and must never be promoted to a completeness proof.
	seriesDiscoveryEvidenceRetryTTL = 30 * time.Second
)

// seriesMetadataCacheStatus tells a cached record apart from "no record". A
// negative record is the bounded retry suppression for a failed lookup; it is
// never evidence that a series does not exist.
type seriesMetadataCacheStatus int

const (
	seriesMetadataCachePositive seriesMetadataCacheStatus = iota + 1
	seriesMetadataCacheNegative
	// seriesMetadataCacheDiscoveryComplete records a conclusive provider-id
	// discovery for one physical series family scope, so a direct episode page
	// does not re-query every other server on each page. The cached scan is bound
	// to the upstream content view, the family members and the exact peer set;
	// permissions are re-checked by the caller before the record is consulted.
	seriesMetadataCacheDiscoveryComplete
	// seriesMetadataCacheDiscoveryIncomplete records a discovery attempt that
	// could not prove its scope. It is only retry suppression and expires much
	// sooner than a conclusive proof (review R6).
	seriesMetadataCacheDiscoveryIncomplete
)

type seriesMetadataCacheEntry struct {
	facts     dedupFacts
	status    seriesMetadataCacheStatus
	discovery seriesDiscoveryEvidence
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

// lookupDiscovery returns the live discovery evidence stored under key. A
// missing or expired record is reported as absent; only Complete evidence may
// be consumed as a completeness proof.
func (c *seriesMetadataCache) lookupDiscovery(key string, now time.Time) (seriesDiscoveryEvidence, bool) {
	entry, ok := c.lookup(key, now)
	if !ok {
		return seriesDiscoveryEvidence{}, false
	}
	if entry.status != seriesMetadataCacheDiscoveryComplete && entry.status != seriesMetadataCacheDiscoveryIncomplete {
		return seriesDiscoveryEvidence{}, false
	}
	return entry.discovery, true
}

// store replaces the record for key. Negative results and discovery scans have
// shorter lifetimes than verified facts: the first is only retry suppression,
// the second must be retried soon when it could not prove its scope.
func (c *seriesMetadataCache) store(key string, facts dedupFacts, status seriesMetadataCacheStatus, now time.Time) {
	c.storeRecord(key, seriesMetadataCacheEntry{facts: facts}, status, 0, now)
}

// storeDiscovery stores one copy-discovery evidence record. A linked copy keeps
// the long TTL, an absence proof is rechecked sooner, and an incomplete attempt
// gets the short retry TTL so a failing peer is not hammered - it is never read
// as a proof.
func (c *seriesMetadataCache) storeDiscovery(key string, evidence seriesDiscoveryEvidence, now time.Time) {
	status := seriesMetadataCacheDiscoveryComplete
	ttl := seriesDiscoveryEvidenceTTL
	switch {
	case !evidence.Complete:
		status = seriesMetadataCacheDiscoveryIncomplete
		ttl = seriesDiscoveryEvidenceRetryTTL
	case !evidence.HasCopy:
		ttl = seriesDiscoveryEvidenceNegativeTTL
	}
	c.storeRecord(key, seriesMetadataCacheEntry{discovery: evidence}, status, ttl, now)
}

func (c *seriesMetadataCache) storeRecord(key string, entry seriesMetadataCacheEntry, status seriesMetadataCacheStatus, ttl time.Duration, now time.Time) {
	if c == nil || key == "" || status == 0 {
		return
	}
	if ttl <= 0 {
		switch status {
		case seriesMetadataCacheNegative:
			ttl = seriesMetadataCacheNegativeTTL
		case seriesMetadataCacheDiscoveryIncomplete:
			ttl = seriesDiscoveryEvidenceRetryTTL
		case seriesMetadataCacheDiscoveryComplete:
			ttl = seriesDiscoveryEvidenceTTL
		default:
			ttl = seriesMetadataCacheTTL
		}
	}
	entry.expiresAt = now.Add(ttl)
	entry.status = status
	entry.bytes = estimateSeriesMetadataBytes(key, entry)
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
// key, the facts or discovery labels that carry strings, and a fixed per-entry
// overhead.
func estimateSeriesMetadataBytes(key string, entry seriesMetadataCacheEntry) int {
	size := len(key) + len(entry.facts.typ) + len(entry.facts.name) + len(entry.facts.year) + 64
	for provider, providerID := range entry.facts.providers {
		size += len(provider) + len(providerID)
	}
	if entry.discovery.Scope != "" {
		size += len(entry.discovery.Scope) + len(entry.discovery.CopyOriginalID) + len(entry.discovery.Reason) + 32
	}
	return size
}
