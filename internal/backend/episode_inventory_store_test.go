package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Test harness for the shared episode inventory (N-4).
//
// It uses the same SQLite file for the ID store, the watch store, the user store
// and the inventory, exactly like the App does, and never touches a real upstream:
// inventory generations are published directly and the unplayed count is derived
// from them plus the local watch rows.
// ---------------------------------------------------------------------------

type episodeTestEp struct {
	originalID       string
	seasonOriginalID string
	seasonNumber     int
	episodeNumber    int
	providers        map[string]any
}

// episodeTestUpstream is one fake Emby upstream. It answers /Shows/{id}/Episodes
// and counts requests, so a test can prove that a refresh never called it.
type episodeTestUpstream struct {
	server    *httptest.Server
	mu        sync.Mutex
	items     []map[string]any
	total     int
	ancestors []map[string]any
	// ancestryStatus, when non-zero, makes every ancestor read fail with it.
	ancestryStatus int
	requests       int
	block          chan struct{}
	started        chan struct{}
	announced      bool
}

func newEpisodeTestUpstream(t *testing.T) *episodeTestUpstream {
	t.Helper()
	upstream := &episodeTestUpstream{}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.mu.Lock()
		upstream.requests++
		items := upstream.items
		total := upstream.total
		block := upstream.block
		started := upstream.started
		announce := started != nil && !upstream.announced
		if announce {
			upstream.announced = true
		}
		upstream.mu.Unlock()
		if announce {
			close(started)
		}
		if block != nil {
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
		}
		if strings.HasSuffix(r.URL.Path, "/Ancestors") {
			upstream.mu.Lock()
			ancestors := append([]map[string]any(nil), upstream.ancestors...)
			status := upstream.ancestryStatus
			upstream.mu.Unlock()
			if status != 0 {
				http.Error(w, "ancestry failed", status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(toAnySlice(ancestors))
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/Shows/") {
			http.NotFound(w, r)
			return
		}
		if total <= 0 {
			total = len(items)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Items":            toAnySlice(items),
			"TotalRecordCount": total,
		})
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

func (u *episodeTestUpstream) setEpisodes(items []map[string]any, total int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.items = items
	u.total = total
}

// setAncestors makes /Items/{id}/Ancestors return this chain. A nil list is a
// successful, empty chain.
func (u *episodeTestUpstream) setAncestors(ancestors []map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ancestors = ancestors
}

// setAncestryStatus makes every ancestor read fail with the given status, which is
// how a test proves that a failed attribution stays explicitly unverified.
func (u *episodeTestUpstream) setAncestryStatus(status int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ancestryStatus = status
}

// setBlocking makes the next request hang until its context is cancelled and
// reports when the first one arrived.
func (u *episodeTestUpstream) setBlocking() chan struct{} {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.block = make(chan struct{})
	u.started = make(chan struct{})
	u.announced = false
	return u.started
}

func (u *episodeTestUpstream) requestCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.requests
}

type episodeTestHarness struct {
	t         *testing.T
	app       *App
	store     *episodeInventoryStore
	idStore   *IDStore
	watch     *WatchStore
	userStore *UserStore
	client    *UpstreamClient
	upstream  *episodeTestUpstream
	now       time.Time
}

func newEpisodeTestHarness(t *testing.T) *episodeTestHarness {
	t.Helper()
	dir := t.TempDir()
	logger := NewLogger(LogConfig{Level: "error", FileLevel: "error", DataDir: dir})
	t.Cleanup(func() { logger.Close() })
	idStore, err := NewIDStore(dir, logger)
	if err != nil {
		t.Fatalf("NewIDStore: %v", err)
	}
	t.Cleanup(func() { _ = idStore.Close() })
	db := idStore.DB()
	if db == nil {
		t.Fatalf("ID store has no database handle")
	}
	watch, err := NewWatchStore(db, logger)
	if err != nil {
		t.Fatalf("NewWatchStore: %v", err)
	}
	users, err := NewUserStore(db, logger)
	if err != nil {
		t.Fatalf("NewUserStore: %v", err)
	}
	store, err := newEpisodeInventoryStore(db, logger)
	if err != nil {
		t.Fatalf("newEpisodeInventoryStore: %v", err)
	}
	harness := &episodeTestHarness{
		t:         t,
		store:     store,
		idStore:   idStore,
		watch:     watch,
		userStore: users,
		now:       time.UnixMilli(1_700_000_000_000),
	}
	store.now = func() time.Time { return harness.now }
	upstream := newEpisodeTestUpstream(t)
	client := &UpstreamClient{
		ID:         "server-a",
		Name:       "server-a",
		BaseURL:    upstream.server.URL,
		httpClient: &http.Client{Timeout: 5 * time.Second},
		transport:  http.DefaultTransport,
		timeouts:   TimeoutsConfig{API: 5000},
	}
	client.setOnline("upstream-token", "upstream-user")
	harness.client = client
	harness.upstream = upstream
	harness.app = &App{
		IDStore:          idStore,
		WatchStore:       watch,
		UserStore:        users,
		EpisodeInventory: store,
		Upstream:         &UpstreamPool{clients: []*UpstreamClient{client}},
		Logger:           logger,
	}
	return harness
}

func (h *episodeTestHarness) viewHash() string {
	h.t.Helper()
	hash, err := episodeInventoryViewHash(h.client)
	if err != nil {
		h.t.Fatalf("episodeInventoryViewHash: %v", err)
	}
	return hash
}

func (h *episodeTestHarness) seriesVirtual(originalID, serverID string) string {
	return h.idStore.GetOrCreateVirtualID(originalID, serverID)
}

func (h *episodeTestHarness) episodeVirtual(originalID, serverID string) string {
	return h.idStore.GetOrCreateVirtualID(originalID, serverID)
}

// publish installs one complete generation for the harness's only upstream.
func (h *episodeTestHarness) publish(seriesOriginalID string, episodes []episodeTestEp) episodeInventoryKey {
	h.t.Helper()
	key := episodeInventoryKey{ServerID: h.client.ID, SeriesOriginalID: seriesOriginalID, ViewHash: h.viewHash()}
	h.publishKey(key, episodes)
	return key
}

func (h *episodeTestHarness) publishKey(key episodeInventoryKey, episodes []episodeTestEp) {
	h.t.Helper()
	entries := make([]episodeInventoryEntry, 0, len(episodes))
	for _, episode := range episodes {
		metadata := map[string]any{"Type": "Episode", "SeriesId": key.SeriesOriginalID}
		if episode.seasonOriginalID != "" {
			metadata["SeasonId"] = episode.seasonOriginalID
		}
		if episode.seasonNumber >= 0 {
			metadata["ParentIndexNumber"] = episode.seasonNumber
		}
		if episode.episodeNumber >= 0 {
			metadata["IndexNumber"] = episode.episodeNumber
		}
		if len(episode.providers) > 0 {
			metadata["ProviderIds"] = episode.providers
		}
		entries = append(entries, episodeInventoryEntry{
			EpisodeOriginalID: episode.originalID,
			SeasonOriginalID:  episode.seasonOriginalID,
			SeasonNumber:      episode.seasonNumber,
			EpisodeNumber:     episode.episodeNumber,
			VirtualItemID:     h.episodeVirtual(episode.originalID, key.ServerID),
			Metadata:          metadata,
		})
	}
	epoch, err := h.store.refreshEpoch(key)
	if err != nil {
		h.t.Fatalf("refreshEpoch: %v", err)
	}
	if _, err := h.store.publish(episodeInventoryPublish{Key: key, RefreshEpoch: epoch, Entries: entries, Now: h.now}); err != nil {
		h.t.Fatalf("publish: %v", err)
	}
}

// requestCtx builds the per-request identity the overlay and the count read.
func (h *episodeTestHarness) requestCtx(userID, role string, maxRating int) *RequestContext {
	return &RequestContext{
		ProxyUser: &tokenInfo{UserID: userID, Username: userID, Role: role},
		Parental:  newParentalReadSession(maxRating, false),
	}
}

func (h *episodeTestHarness) request(reqCtx *RequestContext) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/Users/u/Items", nil)
	return req.WithContext(context.WithValue(req.Context(), requestContextKey{}, reqCtx))
}

func (h *episodeTestHarness) markPlayed(userID string, virtualIDs []string) {
	h.t.Helper()
	if err := h.watch.MarkPlayedAliases(userID, virtualIDs, true); err != nil {
		h.t.Fatalf("MarkPlayedAliases: %v", err)
	}
}

// linearEpisodes builds season 1 episodes 1..count with stable physical IDs.
func linearEpisodes(seasonOriginalID string, count int) []episodeTestEp {
	episodes := make([]episodeTestEp, 0, count)
	for number := 1; number <= count; number++ {
		episodes = append(episodes, episodeTestEp{
			originalID:       fmt.Sprintf("ep-%02d", number),
			seasonOriginalID: seasonOriginalID,
			seasonNumber:     1,
			episodeNumber:    number,
		})
	}
	return episodes
}

// entriesFor builds the inventory entries of one series without publishing them.
func (h *episodeTestHarness) entriesFor(key episodeInventoryKey, episodes []episodeTestEp) []episodeInventoryEntry {
	h.t.Helper()
	entries := make([]episodeInventoryEntry, 0, len(episodes))
	for _, episode := range episodes {
		metadata := map[string]any{"Type": "Episode", "SeriesId": key.SeriesOriginalID}
		if episode.seasonOriginalID != "" {
			metadata["SeasonId"] = episode.seasonOriginalID
		}
		if episode.seasonNumber >= 0 {
			metadata["ParentIndexNumber"] = episode.seasonNumber
		}
		if episode.episodeNumber >= 0 {
			metadata["IndexNumber"] = episode.episodeNumber
		}
		entries = append(entries, episodeInventoryEntry{
			EpisodeOriginalID: episode.originalID,
			SeasonOriginalID:  episode.seasonOriginalID,
			SeasonNumber:      episode.seasonNumber,
			EpisodeNumber:     episode.episodeNumber,
			VirtualItemID:     h.episodeVirtual(episode.originalID, key.ServerID),
			Metadata:          metadata,
		})
	}
	return entries
}

func TestEpisodeInventoryPublishAndRead(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	key := harness.publish("series-1", linearEpisodes("season-1", 2))

	snapshot, found, err := harness.store.snapshot(key)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if !found {
		t.Fatalf("published source not found")
	}
	if !snapshot.Head.Complete || snapshot.Head.ActiveGeneration != 1 {
		t.Fatalf("head = %+v, want a complete generation 1", snapshot.Head)
	}
	if !snapshot.Head.freshAt(harness.now) {
		t.Fatalf("a just-completed inventory must be fresh")
	}
	if snapshot.Head.freshAt(harness.now.Add(episodeInventoryFreshWindow + time.Second)) {
		t.Fatalf("freshness must not survive the absolute window")
	}
	if len(snapshot.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(snapshot.Entries))
	}
	if got := snapshot.Entries[0].Metadata["Type"]; got != "Episode" {
		t.Fatalf("metadata Type = %v, want Episode", got)
	}
	if got := snapshot.Entries[0].Metadata["SeriesId"]; got != "series-1" {
		t.Fatalf("metadata SeriesId = %v, want series-1", got)
	}
	if got := snapshot.Entries[0].Metadata["IndexNumber"]; got != float64(1) && got != 1 {
		t.Fatalf("metadata IndexNumber = %v (%T), want 1", got, got)
	}
	bytes, series := harness.store.stats()
	if bytes <= 0 || bytes != snapshot.Head.StoredBytes {
		t.Fatalf("stored bytes = %d, want the head's %d", bytes, snapshot.Head.StoredBytes)
	}
	if series != 1 {
		t.Fatalf("series count = %d, want 1", series)
	}
}

func TestEpisodeInventoryEmptyCompleteGenerationIsNotAbsent(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	key := harness.publish("series-empty", nil)
	snapshot, found, err := harness.store.snapshot(key)
	if err != nil || !found {
		t.Fatalf("snapshot: found=%v err=%v", found, err)
	}
	if !snapshot.Head.Complete {
		t.Fatalf("an empty complete scan must still be complete")
	}
	if len(snapshot.Entries) != 0 {
		t.Fatalf("entries = %d, want 0", len(snapshot.Entries))
	}
	if _, err := harness.store.publish(episodeInventoryPublish{
		Key: episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-other", ViewHash: harness.viewHash()},
		Entries: []episodeInventoryEntry{{
			EpisodeOriginalID: "ep-x",
			Metadata:          map[string]any{"Type": "Episode", "SeriesId": "a-different-series"},
		}},
	}); err == nil {
		t.Fatalf("an entry from another series must not be accepted")
	}
}

func TestEpisodeInventoryFailedPublishKeepsPreviousGeneration(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	key := harness.publish("series-1", linearEpisodes("season-1", 3))
	before, _, err := harness.store.snapshot(key)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	// A stale epoch (an explicit invalidation happened after the task started)
	// aborts the publish transaction: the old generation stays active.
	if _, err := harness.store.publish(episodeInventoryPublish{
		Key:          key,
		RefreshEpoch: before.Head.RefreshEpoch + 1,
		Entries:      nil,
		Now:          harness.now,
	}); err == nil {
		t.Fatalf("publish with a stale epoch was accepted")
	}
	after, _, err := harness.store.snapshot(key)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if after.Head.ActiveGeneration != before.Head.ActiveGeneration {
		t.Fatalf("active generation = %d, want %d", after.Head.ActiveGeneration, before.Head.ActiveGeneration)
	}
	if len(after.Entries) != 3 {
		t.Fatalf("entries after a refused publish = %d, want 3", len(after.Entries))
	}

	// An invalid generation is refused before the transaction.
	if _, err := harness.store.publish(episodeInventoryPublish{
		Key: key,
		Entries: []episodeInventoryEntry{{
			EpisodeOriginalID: "ep-bad",
			Metadata:          map[string]any{"Type": "Movie"},
		}},
		Now: harness.now,
	}); err == nil {
		t.Fatalf("a non-episode entry was accepted")
	}
	still, _, err := harness.store.snapshot(key)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(still.Entries) != 3 || still.Head.ActiveGeneration != before.Head.ActiveGeneration {
		t.Fatalf("refused publishes changed the stored generation: %+v/%d", still.Head, len(still.Entries))
	}
}

func TestEpisodeInventoryGenerationSwapDropsSupersededRows(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	key := harness.publish("series-1", linearEpisodes("season-1", 3))
	harness.now = harness.now.Add(time.Minute)
	harness.publish("series-1", linearEpisodes("season-1", 2))

	snapshot, _, err := harness.store.snapshot(key)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snapshot.Head.ActiveGeneration != 2 {
		t.Fatalf("active generation = %d, want 2", snapshot.Head.ActiveGeneration)
	}
	if len(snapshot.Entries) != 2 {
		t.Fatalf("entries = %d, want only the new generation's 2", len(snapshot.Entries))
	}
	var rows int
	err = harness.store.db.withReadLock(func() error {
		stmt, err := harness.store.db.prepare("SELECT COUNT(*) FROM episode_inventory_entries WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?")
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(key.ServerID, key.SeriesOriginalID, key.ViewHash); err != nil {
			return err
		}
		hasRow, err := stmt.step()
		if err == nil && hasRow {
			rows = stmt.columnInt(0)
		}
		return err
	})
	if err != nil {
		t.Fatalf("count entries: %v", err)
	}
	if rows != 2 {
		t.Fatalf("stored entries = %d, want 2 (the superseded generation must be deleted)", rows)
	}
}

func TestEpisodeInventoryReaderNeverMixesGenerations(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	key := harness.publish("series-1", []episodeTestEp{
		{originalID: "a1", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 1},
		{originalID: "a2", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 2},
	})
	stop := make(chan struct{})
	var failures []string
	var mu sync.Mutex
	var reader sync.WaitGroup
	reader.Add(1)
	go func() {
		defer reader.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			snapshot, found, err := harness.store.snapshot(key)
			if err != nil || !found {
				mu.Lock()
				failures = append(failures, fmt.Sprintf("snapshot found=%v err=%v", found, err))
				mu.Unlock()
				continue
			}
			if len(snapshot.Entries) != 2 {
				mu.Lock()
				failures = append(failures, fmt.Sprintf("entries=%d generation=%d", len(snapshot.Entries), snapshot.Head.ActiveGeneration))
				mu.Unlock()
				continue
			}
			first := strings.TrimSuffix(snapshot.Entries[0].EpisodeOriginalID, "1")
			for _, entry := range snapshot.Entries {
				if !strings.HasPrefix(entry.EpisodeOriginalID, first) {
					mu.Lock()
					failures = append(failures, fmt.Sprintf("mixed generations: %s and %s", snapshot.Entries[0].EpisodeOriginalID, entry.EpisodeOriginalID))
					mu.Unlock()
					break
				}
			}
		}
	}()
	for round := 0; round < 12; round++ {
		prefix := fmt.Sprintf("%c", 'b'+rune(round))
		harness.publish("series-1", []episodeTestEp{
			{originalID: prefix + "1", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 1},
			{originalID: prefix + "2", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 2},
		})
	}
	close(stop)
	reader.Wait()
	if len(failures) > 0 {
		t.Fatalf("consistent read violated: %s", failures[0])
	}
}

func TestEpisodeInventoryByteAccountingAndCapRefusal(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	harness.store.maxBytes = 400
	bigKey := episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-big", ViewHash: harness.viewHash()}
	_, err := harness.store.publish(episodeInventoryPublish{
		Key:     bigKey,
		Entries: harness.entriesFor(bigKey, linearEpisodes("season-1", 10)),
		Now:     harness.now,
	})
	if err == nil {
		t.Fatalf("a generation larger than the cap was accepted")
	}
	if !strings.Contains(err.Error(), "storage cap") {
		t.Fatalf("refusal reason = %v, want the storage cap", err)
	}
	if _, found, headErr := harness.store.head(bigKey); headErr != nil || found {
		t.Fatalf("a refused inventory left a head row (found=%v err=%v)", found, headErr)
	}
	if bytes, series := harness.store.stats(); bytes != 0 || series != 0 {
		t.Fatalf("refused inventory changed the accounting: %d bytes, %d series", bytes, series)
	}

	// Two small sources fit; the accounting is the sum of the heads.
	harness.store.maxBytes = 1 << 20
	keyA := harness.publish("series-a", linearEpisodes("season-1", 2))
	harness.now = harness.now.Add(time.Minute)
	keyB := harness.publish("series-b", linearEpisodes("season-1", 3))
	headA, _, err := harness.store.head(keyA)
	if err != nil {
		t.Fatalf("head A: %v", err)
	}
	headB, _, err := harness.store.head(keyB)
	if err != nil {
		t.Fatalf("head B: %v", err)
	}
	bytes, series := harness.store.stats()
	if bytes != headA.StoredBytes+headB.StoredBytes {
		t.Fatalf("total bytes = %d, want %d", bytes, headA.StoredBytes+headB.StoredBytes)
	}
	if series != 2 {
		t.Fatalf("series count = %d, want 2", series)
	}
}

func TestEpisodeInventoryEvictionOrder(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	harness.store.maxSeries = 2
	keyA := harness.publish("series-a", linearEpisodes("season-1", 1))
	harness.now = harness.now.Add(time.Minute)
	keyB := harness.publish("series-b", linearEpisodes("season-1", 1))
	harness.now = harness.now.Add(time.Minute)
	// Access A after B was published, so B is the least recently used source.
	if _, _, err := harness.store.snapshot(keyA); err != nil {
		t.Fatalf("snapshot A: %v", err)
	}
	harness.now = harness.now.Add(time.Minute)
	keyC := harness.publish("series-c", linearEpisodes("season-1", 1))

	if _, found, err := harness.store.head(keyB); err != nil || found {
		t.Fatalf("least recently accessed source was not evicted (found=%v err=%v)", found, err)
	}
	for _, key := range []episodeInventoryKey{keyA, keyC} {
		if _, found, err := harness.store.head(key); err != nil || !found {
			t.Fatalf("source %s was evicted unexpectedly (found=%v err=%v)", key.String(), found, err)
		}
	}
	if _, series := harness.store.stats(); series != 2 {
		t.Fatalf("series count = %d, want 2", series)
	}

	// A source an active read holds is not evictable.
	harness.now = harness.now.Add(time.Minute)
	harness.store.beginUse(keyA)
	harness.now = harness.now.Add(time.Minute)
	keyD := harness.publish("series-d", linearEpisodes("season-1", 1))
	harness.store.endUse(keyA)
	if _, found, err := harness.store.head(keyA); err != nil || !found {
		t.Fatalf("a source held by an active read was evicted (found=%v err=%v)", found, err)
	}
	if _, found, err := harness.store.head(keyC); err != nil || found {
		t.Fatalf("the unprotected source was not evicted (found=%v err=%v)", found, err)
	}
	if _, found, err := harness.store.head(keyD); err != nil || !found {
		t.Fatalf("the new source is missing (found=%v err=%v)", found, err)
	}
}

func TestEpisodeInventoryAuditRepairsStoredBytes(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	key := harness.publish("series-1", linearEpisodes("season-1", 2))
	if err := harness.store.db.writeParams(`UPDATE episode_inventory_heads SET stored_bytes = 1 WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?`,
		key.ServerID, key.SeriesOriginalID, key.ViewHash); err != nil {
		t.Fatalf("corrupt stored_bytes: %v", err)
	}
	reopened, err := newEpisodeInventoryStore(harness.store.db, nil)
	if err != nil {
		t.Fatalf("reopen inventory store: %v", err)
	}
	if _, series := reopened.stats(); series != 1 {
		t.Fatalf("series count after audit = %d, want 1", series)
	}
	head, found, err := reopened.head(key)
	if err != nil || !found {
		t.Fatalf("head after audit: found=%v err=%v", found, err)
	}
	if head.StoredBytes <= 1 {
		t.Fatalf("stored_bytes was not repaired: %d", head.StoredBytes)
	}
	if bytes, _ := reopened.stats(); bytes != head.StoredBytes {
		t.Fatalf("audited total = %d, want %d", bytes, head.StoredBytes)
	}
}

// TestEpisodeInventoryLibraryAttributionPersistsWithGeneration covers the storage
// half of R11: the attribution proven by one scan is written with that generation,
// survives a reopen, and is never inherited by a later generation that proved
// nothing.
func TestEpisodeInventoryLibraryAttributionPersistsWithGeneration(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	episodes := linearEpisodes("season-1", 2)
	key := harness.publish("series-1", episodes)
	entries := harness.entriesFor(key, episodes)
	epoch, err := harness.store.refreshEpoch(key)
	if err != nil {
		t.Fatalf("refreshEpoch: %v", err)
	}
	if _, err := harness.store.publish(episodeInventoryPublish{
		Key:             key,
		RefreshEpoch:    epoch,
		Entries:         entries,
		LibraryIDs:      []string{" lib-1 ", "lib-1", "lib-2"},
		LibraryVerified: true,
		Now:             harness.now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("publish with attribution: %v", err)
	}
	reopened, err := newEpisodeInventoryStore(harness.store.db, nil)
	if err != nil {
		t.Fatalf("reopen inventory store: %v", err)
	}
	snapshot, found, err := reopened.snapshot(key)
	if err != nil || !found {
		t.Fatalf("snapshot after reopen: found=%v err=%v", found, err)
	}
	if !snapshot.Head.LibraryVerified {
		t.Fatalf("a verified attribution did not survive a reopen: %+v", snapshot.Head)
	}
	if len(snapshot.Head.LibraryIDs) != 2 || snapshot.Head.LibraryIDs[0] != "lib-1" || snapshot.Head.LibraryIDs[1] != "lib-2" {
		t.Fatalf("stored library ids = %v, want the normalized [lib-1 lib-2]", snapshot.Head.LibraryIDs)
	}

	// A generation whose scan proved nothing must clear the attribution: a reader
	// may never inherit "not hidden" from an older generation.
	if _, err := reopened.publish(episodeInventoryPublish{
		Key:          key,
		RefreshEpoch: snapshot.Head.RefreshEpoch,
		Entries:      entries,
		Now:          harness.now.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("publish without attribution: %v", err)
	}
	cleared, found, err := harness.store.snapshot(key)
	if err != nil || !found {
		t.Fatalf("snapshot after unverified publish: found=%v err=%v", found, err)
	}
	if cleared.Head.LibraryVerified || len(cleared.Head.LibraryIDs) != 0 {
		t.Fatalf("an unverified generation inherited attribution: %+v", cleared.Head)
	}
}

// TestEpisodeInventorySchemaAddsLibraryColumnsToOldDatabase proves the upgrade
// path of R11: a database written before library attribution existed gains the two
// columns in place, keeps its rows, and reads the old head as unverified.
func TestEpisodeInventorySchemaAddsLibraryColumnsToOldDatabase(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	db := harness.store.db
	key := episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-old", ViewHash: "view-old"}
	if err := db.exec("DROP TABLE episode_inventory_heads"); err != nil {
		t.Fatalf("drop heads: %v", err)
	}
	if err := db.exec(`
		CREATE TABLE episode_inventory_heads (
			server_id TEXT NOT NULL,
			series_original_id TEXT NOT NULL,
			source_view_hash TEXT NOT NULL,
			active_generation INTEGER NOT NULL DEFAULT 0,
			complete INTEGER NOT NULL DEFAULT 0,
			completed_at INTEGER NOT NULL DEFAULT 0,
			expires_at INTEGER NOT NULL DEFAULT 0,
			last_attempt_at INTEGER NOT NULL DEFAULT 0,
			retry_after INTEGER NOT NULL DEFAULT 0,
			last_failure TEXT NOT NULL DEFAULT '',
			refresh_epoch INTEGER NOT NULL DEFAULT 0,
			stored_bytes INTEGER NOT NULL DEFAULT 0,
			last_access_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (server_id, series_original_id, source_view_hash)
		)
	`); err != nil {
		t.Fatalf("create pre-library heads table: %v", err)
	}
	if err := db.execParams(`
		INSERT INTO episode_inventory_heads (
			server_id, series_original_id, source_view_hash, active_generation,
			complete, completed_at, expires_at, last_attempt_at, retry_after,
			last_failure, refresh_epoch, stored_bytes, last_access_at
		) VALUES (?, ?, ?, 1, 1, ?, ?, ?, 0, 'upstream', 2, 0, ?)
	`, key.ServerID, key.SeriesOriginalID, key.ViewHash,
		harness.now.UnixMilli(), harness.now.Add(episodeInventoryFreshWindow).UnixMilli(),
		harness.now.UnixMilli(), harness.now.UnixMilli()); err != nil {
		t.Fatalf("seed pre-library head: %v", err)
	}
	if err := db.execParams(`
		INSERT INTO episode_inventory_entries (
			server_id, series_original_id, source_view_hash, generation,
			episode_original_id, season_original_id, season_number,
			episode_number, virtual_item_id, metadata_json
		) VALUES (?, ?, ?, 1, 'ep-old', 'season-1', 1, 1, ?, ?)
	`, key.ServerID, key.SeriesOriginalID, key.ViewHash,
		harness.episodeVirtual("ep-old", key.ServerID), `{"Type":"Episode","SeriesId":"series-old"}`); err != nil {
		t.Fatalf("seed pre-library entry: %v", err)
	}

	reopened, err := newEpisodeInventoryStore(db, nil)
	if err != nil {
		t.Fatalf("upgrade inventory store: %v", err)
	}
	for _, column := range []string{"library_ids", "library_verified"} {
		has, err := tableHasColumn(db, "episode_inventory_heads", column)
		if err != nil || !has {
			t.Fatalf("column %s was not added in place (has=%v err=%v)", column, has, err)
		}
	}
	head, found, err := reopened.head(key)
	if err != nil || !found {
		t.Fatalf("old head after upgrade: found=%v err=%v", found, err)
	}
	if !head.Complete || head.ActiveGeneration != 1 || head.RefreshEpoch != 2 || head.LastFailure != "upstream" {
		t.Fatalf("the upgrade changed the stored head: %+v", head)
	}
	if head.LibraryVerified || len(head.LibraryIDs) != 0 {
		t.Fatalf("a pre-library head must upgrade as unverified: %+v", head)
	}
	snapshot, found, err := reopened.snapshot(key)
	if err != nil || !found {
		t.Fatalf("old generation after upgrade: found=%v err=%v", found, err)
	}
	if len(snapshot.Entries) != 1 || snapshot.Entries[0].EpisodeOriginalID != "ep-old" {
		t.Fatalf("the upgrade lost the stored generation: %+v", snapshot.Entries)
	}
	if snapshot.Head.StoredBytes <= 0 {
		t.Fatalf("the audit did not repair the upgraded head's stored bytes: %+v", snapshot.Head)
	}
}
