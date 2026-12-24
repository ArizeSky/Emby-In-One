package backend

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

const (
	// latestLibraryStaleWait is how long a single-library Latest request waits
	// for its upstream before it answers with the previous result, if one exists.
	latestLibraryStaleWait  = 2 * time.Second
	latestLibraryMaxAge     = 10 * time.Minute
	latestLibraryMaxEntries = 64
	latestLibraryMaxBytes   = 16 << 20
)

// latestLibraryStore keeps the last raw answer of each single-library Latest
// query. It is a fallback for a slow or failing upstream, not a cache that
// saves requests: the upstream is asked every time. Rows are stored as the
// upstream sent them; policy, virtual IDs and local state are applied by the
// caller to its own clone. The zero value is ready to use.
type latestLibraryStore struct {
	mu         sync.Mutex
	entries    map[string]latestLibraryResult
	flights    map[string]*latestLibraryFlight
	bytes      int64
	maxEntries int
	maxBytes   int64
	staleWait  time.Duration    // tests only; 0 = latestLibraryStaleWait
	now        func() time.Time // tests only
}

type latestLibraryResult struct {
	items   []map[string]any
	capped  bool
	size    int64
	fetched time.Time
}

// latestLibraryFlight is one upstream request shared by equal queries. result
// and err are written before done closes.
type latestLibraryFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	result  latestLibraryResult
	err     error
}

func (s *latestLibraryStore) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// join returns the running flight for key, or a new one the caller must start.
func (s *latestLibraryStore) join(key string, cancel context.CancelFunc) (*latestLibraryFlight, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.flights[key]; f != nil {
		f.waiters++
		return f, false
	}
	if s.flights == nil {
		s.flights = map[string]*latestLibraryFlight{}
	}
	f := &latestLibraryFlight{done: make(chan struct{}), cancel: cancel, waiters: 1}
	s.flights[key] = f
	return f, true
}

// leave drops a disconnected caller. The request is cancelled with its last
// caller; one that answered from the previous result never leaves, so its
// request still finishes and refreshes the entry.
func (s *latestLibraryStore) leave(key string, f *latestLibraryFlight) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f.waiters--
	if f.waiters == 0 {
		if s.flights[key] == f {
			delete(s.flights, key)
		}
		f.cancel()
	}
}

func (s *latestLibraryStore) finish(key string, f *latestLibraryFlight, result latestLibraryResult, err error) {
	if err == nil {
		result.size = measureCatalogRawItems(result.items)
	}
	s.mu.Lock()
	result.fetched = s.nowTime()
	f.result, f.err = result, err
	if s.flights[key] == f {
		delete(s.flights, key)
		switch {
		case err == nil:
			s.putLocked(key, result)
		case !upstreamUnavailable(err):
			// The upstream refused this query: its old answer is no longer valid.
			s.dropLocked(key)
		}
	}
	s.mu.Unlock()
	close(f.done)
	f.cancel()
}

func (s *latestLibraryStore) dropLocked(key string) {
	if old, ok := s.entries[key]; ok {
		s.bytes -= old.size
		delete(s.entries, key)
	}
}

func (s *latestLibraryStore) putLocked(key string, result latestLibraryResult) {
	maxEntries, maxBytes := s.maxEntries, s.maxBytes
	if maxEntries <= 0 {
		maxEntries = latestLibraryMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = latestLibraryMaxBytes
	}
	s.dropLocked(key)
	if result.size > maxBytes {
		return
	}
	if s.entries == nil {
		s.entries = map[string]latestLibraryResult{}
	}
	for len(s.entries) >= maxEntries || s.bytes+result.size > maxBytes {
		oldest := ""
		for k, e := range s.entries {
			if oldest == "" || e.fetched.Before(s.entries[oldest].fetched) {
				oldest = k
			}
		}
		s.dropLocked(oldest)
	}
	s.entries[key] = result
	s.bytes += result.size
}

func (s *latestLibraryStore) previous(key string) (latestLibraryResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if ok && s.nowTime().Sub(e.fetched) >= latestLibraryMaxAge {
		s.dropLocked(key)
		return latestLibraryResult{}, false
	}
	return e, ok
}

// upstreamUnavailable reports a failure that says nothing about the query
// itself: no answer, or a 5xx. A 4xx or a request that could not be prepared
// must not be covered up with an older answer.
func upstreamUnavailable(err error) bool {
	if resp, ok := asUpstreamResponseError(err); ok {
		return resp.StatusCode >= 500
	}
	_, preparation := asPreparationError(err)
	return !preparation
}

// fetchLibraryLatest asks one upstream for a library's newest items. When the
// upstream is slow or unavailable it returns the previous answer (at most
// latestLibraryMaxAge old) and lets the running request replace it. The
// returned rows belong to the caller.
func (a *App) fetchLibraryLatest(r *http.Request, c *UpstreamClient, query url.Values, window int) ([]map[string]any, bool, error) {
	reqCtx := requestContextFrom(r.Context())
	timeout := time.Duration(a.ConfigStore.Snapshot().Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	fetch := func(ctx context.Context) (latestLibraryResult, error) {
		payload, err := c.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, "/Users/"+c.clientUserID()+"/Items/Latest", query, nil)
		if err != nil {
			return latestLibraryResult{}, err
		}
		items := asItems(payload)
		return latestLibraryResult{items: items, capped: a.scanCapped(payload, len(items), window)}, nil
	}
	key, keyErr := catalogSnapshotKey(a, reqCtx, c, "/Users/%s/Items/Latest", query, nil)
	if keyErr != nil || catalogHasRandomSort(r.URL.Query()) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		result, err := fetch(ctx)
		return result.items, result.capped, err
	}
	// The shared key ignores Limit, but Latest cannot be resumed: an answer to
	// a narrower window is a different answer.
	key += ":" + strconv.Itoa(window)

	base := a.bgWorkCtx
	if base == nil {
		base = context.Background()
	}
	store := &a.latestLibrary
	ctx, cancel := context.WithTimeout(base, timeout)
	flight, leader := store.join(key, cancel)
	if leader {
		a.bgWorkWG.Add(1)
		go func() {
			defer a.bgWorkWG.Done()
			result, err := fetch(ctx)
			store.finish(key, flight, result, err)
		}()
	} else {
		cancel()
	}

	var staleC <-chan time.Time
	previous, hasPrevious := store.previous(key)
	if hasPrevious {
		wait := store.staleWait
		if wait <= 0 {
			wait = latestLibraryStaleWait
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		staleC = timer.C
	}
	select {
	case <-flight.done:
		if flight.err == nil {
			return cloneCatalogRawItems(flight.result.items), flight.result.capped, nil
		}
		if !hasPrevious || !upstreamUnavailable(flight.err) {
			return nil, false, flight.err
		}
	case <-staleC:
	case <-r.Context().Done():
		store.leave(key, flight)
		return nil, false, r.Context().Err()
	}
	if a.Logger != nil {
		a.Logger.Debugf("[%s] Latest is slow or unavailable; using the previous result", c.Name)
	}
	return cloneCatalogRawItems(previous.items), previous.capped, nil
}
