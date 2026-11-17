package backend

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestEpisodeInventoryScanPublishable(t *testing.T) {
	allowed := url.Values{"UserId": {"user-1"}, "Fields": {"ProviderIds"}}
	if !episodeInventoryScanPublishable("Episodes", allowed) {
		t.Fatalf("a plain whole-series episode query must be publishable")
	}
	for _, blocked := range []url.Values{
		{"SeasonId": {"season-1"}},
		{"SearchTerm": {"episode"}},
		{"Filters": {"IsUnplayed"}},
		{"IsPlayed": {"true"}},
		{"IsFavorite": {"true"}},
		{"IsUnplayed": {"true"}},
		{"Limit": {"20"}},
		{"StartIndex": {"200"}},
		{"ParentId": {"library-1"}},
		{"seasonid": {"season-1"}},
	} {
		if episodeInventoryScanPublishable("Episodes", blocked) {
			t.Fatalf("a filtered scan was treated as complete: %v", blocked)
		}
	}
	if episodeInventoryScanPublishable("Seasons", allowed) {
		t.Fatalf("a season listing can never prove an episode inventory")
	}
}

func TestEpisodeInventoryFilteredScanPublishesNothing(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	rows := []map[string]any{{
		"Id": "ep-1", "Type": "Episode", "SeriesId": "series-1", "SeasonId": "season-1",
		"ParentIndexNumber": 1, "IndexNumber": 1,
	}}
	instance := seriesInstance{OriginalID: "series-1", ServerID: "server-a", Client: harness.client}
	published, reason := harness.app.publishScannedEpisodeInventory(instance, url.Values{"SeasonId": {"season-1"}}, rows)
	if published || reason != "filtered-scan" {
		t.Fatalf("a season-scoped scan published an inventory (published=%v reason=%s)", published, reason)
	}
	if _, found, err := harness.store.head(episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-1", ViewHash: harness.viewHash()}); err != nil || found {
		t.Fatalf("a non-publishable scan created a head (found=%v err=%v)", found, err)
	}

	published, reason = harness.app.publishScannedEpisodeInventory(instance, url.Values{"UserId": {"user-1"}}, rows)
	if !published {
		t.Fatalf("an unfiltered whole-series scan did not publish: %s", reason)
	}
	reqCtx := harness.requestCtx("user-1", "user", 0)
	req := harness.request(reqCtx)
	result := harness.app.episodeUnplayedFor(req.Context(), reqCtx, "user-1", harness.seriesVirtual("series-1", "server-a"), episodeCountSeries)
	if !result.Known || result.Total != 1 || result.Unplayed != 1 {
		t.Fatalf("count after publish = %+v, want 1 unplayed of 1", result)
	}
}

func TestEpisodeInventoryShowScanPublishesOnlyCompleteScans(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	harness.app.ConfigStore = &ConfigStore{config: &Config{}}
	instance := seriesInstance{OriginalID: "series-1", ServerID: "server-a", Client: harness.client}
	requests := httptest.NewRequest(http.MethodGet, "/Shows/series-1/Episodes", nil)

	// A complete page (the reported total matches what arrived) publishes.
	harness.upstream.setEpisodes([]map[string]any{{
		"Id": "ep-1", "Type": "Episode", "SeriesId": "series-1", "SeasonId": "season-1",
		"ParentIndexNumber": 1, "IndexNumber": 1,
	}}, 1)
	_, state := harness.app.collectShowPages(requests, []seriesInstance{instance}, "Episodes", url.Values{})
	if len(state.episodeSources) != 1 || !state.episodeSources[0].Published {
		t.Fatalf("complete scan did not publish: %+v", state.episodeSources)
	}

	// A scan that stopped before the reported total (an early end) publishes
	// nothing and keeps the bounded reason.
	harness.upstream.setEpisodes([]map[string]any{{
		"Id": "ep-2", "Type": "Episode", "SeriesId": "series-1", "SeasonId": "season-1",
		"ParentIndexNumber": 1, "IndexNumber": 2,
	}}, 5)
	_, state = harness.app.collectShowPages(requests, []seriesInstance{instance}, "Episodes", url.Values{})
	if len(state.episodeSources) != 1 || state.episodeSources[0].Published || state.episodeSources[0].Reason == "" {
		t.Fatalf("an early-terminated scan was treated as complete: %+v", state.episodeSources)
	}
}

func TestEpisodeInventoryRefreshQueueCapAndIdenticalKeyMerge(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	refresher := newEpisodeInventoryRefresher(harness.app)
	defer refresher.close()
	viewHash := harness.viewHash()

	// Fill the queue to its cap without starting any task.
	refresher.mu.Lock()
	for index := 0; index < episodeInventoryRefreshQueueLimit; index++ {
		key := episodeInventoryKey{
			ServerID:         "server-a",
			SeriesOriginalID: "series-" + intToString(index),
			ViewHash:         viewHash,
		}
		task := &episodeInventoryRefreshTask{key: key, users: map[string]struct{}{"user-1": {}}}
		refresher.pending = append(refresher.pending, task)
		refresher.byKey[key.String()] = task
	}
	refresher.mu.Unlock()

	overflow := episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-overflow", ViewHash: viewHash}
	if refresher.enqueue("user-1", overflow) {
		t.Fatalf("a full queue accepted a new physical series")
	}
	refresher.mu.Lock()
	pending := len(refresher.pending)
	firstKey := refresher.pending[0].key
	refresher.mu.Unlock()
	if pending != episodeInventoryRefreshQueueLimit {
		t.Fatalf("pending = %d, want the cap %d", pending, episodeInventoryRefreshQueueLimit)
	}

	// An identical (server, series, view) key merges instead of growing the queue.
	if !refresher.enqueue("user-2", firstKey) {
		t.Fatalf("an already queued key was refused")
	}
	refresher.mu.Lock()
	mergedPending := len(refresher.pending)
	mergedUsers := len(refresher.byKey[firstKey.String()].users)
	refresher.mu.Unlock()
	if mergedPending != episodeInventoryRefreshQueueLimit {
		t.Fatalf("merged pending = %d, want %d", mergedPending, episodeInventoryRefreshQueueLimit)
	}
	if mergedUsers != 2 {
		t.Fatalf("merged task users = %d, want 2", mergedUsers)
	}
}

func TestEpisodeInventoryRefreshOfflineMakesNoUpstreamCallAndBacksOff(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	user, err := harness.userStore.Create("viewer", "secret", nil)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	key := episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-1", ViewHash: harness.viewHash()}
	harness.client.setOffline("down")
	refresher := newEpisodeInventoryRefresher(harness.app)
	harness.app.episodeRefresher = refresher
	defer refresher.close()

	if !refresher.enqueue(user.ID, key) {
		t.Fatalf("the refresh request was refused")
	}
	refresher.wg.Wait()
	if calls := harness.upstream.requestCount(); calls != 0 {
		t.Fatalf("an offline source made %d upstream call(s)", calls)
	}
	head, found, err := harness.store.head(key)
	if err != nil || !found {
		t.Fatalf("offline failure was not recorded: found=%v err=%v", found, err)
	}
	if head.LastFailure != episodeInventoryFailureOffline || head.RetryAfter <= harness.now.UnixMilli() {
		t.Fatalf("failure state = %+v, want class offline with a retry time", head)
	}
	retryAfter := head.RetryAfter

	// The source comes back, but the backoff still blocks an immediate retry.
	harness.client.setOnline("upstream-token", "upstream-user")
	if !refresher.enqueue(user.ID, key) {
		t.Fatalf("the retry request was refused")
	}
	refresher.wg.Wait()
	if calls := harness.upstream.requestCount(); calls != 0 {
		t.Fatalf("a backed-off source made %d upstream call(s)", calls)
	}
	after, _, err := harness.store.head(key)
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if after.RetryAfter != retryAfter {
		t.Fatalf("backoff was shortened: %d -> %d", retryAfter, after.RetryAfter)
	}
}

func TestEpisodeInventoryRefreshCloseCancelsAndWaits(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	user, err := harness.userStore.Create("viewer", "secret", nil)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	key := episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-1", ViewHash: harness.viewHash()}
	started := harness.upstream.setBlocking()
	refresher := newEpisodeInventoryRefresher(harness.app)
	harness.app.episodeRefresher = refresher
	if !refresher.enqueue(user.ID, key) {
		t.Fatalf("the refresh request was refused")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		refresher.close()
		t.Fatalf("the refresh task never reached the upstream")
	}
	done := make(chan struct{})
	go func() {
		refresher.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("Close did not wait for the cancelled refresh task")
	}
	if refresher.runningCount() != 0 {
		t.Fatalf("a refresh task survived Close")
	}
}
