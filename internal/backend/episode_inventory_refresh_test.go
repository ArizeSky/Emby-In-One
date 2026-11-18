package backend

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEpisodeInventoryScanPublishable(t *testing.T) {
	// Only parameters that cannot change the member set may accompany a complete
	// scan: decoration, ordering, field/artwork selection and the envelope flag.
	for _, allowed := range []url.Values{
		{},
		{"UserId": {"user-1"}, "Fields": {"ProviderIds"}},
		{"SortBy": {"SortName"}, "SortOrder": {"Ascending"}},
		{
			"EnableImages": {"true"}, "ImageTypeLimit": {"1"},
			"EnableImageTypes": {"Primary"}, "EnableUserData": {"true"},
			"EnableTotalRecordCount": {"true"},
		},
		{"Season": {""}}, // an empty value cannot narrow anything
	} {
		if !episodeInventoryScanPublishable("Episodes", allowed) {
			t.Fatalf("a non-narrowing episode query must be publishable: %v", allowed)
		}
	}
	for _, blocked := range []url.Values{
		{"Season": {"1"}},
		{"SeasonId": {"season-1"}},
		{"Episode": {"2"}},
		{"Ids": {"ep-1"}},
		{"SearchTerm": {"episode"}},
		{"NameStartsWith": {"S"}},
		{"Filters": {"IsUnplayed"}},
		{"IsPlayed": {"true"}},
		{"IsFavorite": {"true"}},
		{"IsUnplayed": {"true"}},
		{"IsResumable": {"true"}},
		{"Limit": {"20"}},
		{"StartIndex": {"200"}},
		{"ParentId": {"library-1"}},
		{"GenreIds": {"genre-1"}},
		{"StudioIds": {"studio-1"}},
		{"PersonIds": {"person-1"}},
		{"Years": {"2020"}},
		{"MinDate": {"2020-01-01"}},
		{"MaxDate": {"2021-01-01"}},
		{"AnyProviderIdEquals": {"tmdb.42"}},
		{"MinOfficialRating": {"PG-13"}},
		{"IncludeItemTypes": {"Episode"}},
		{"Recursive": {"true"}},
		{"seasonid": {"season-1"}},
	} {
		if episodeInventoryScanPublishable("Episodes", blocked) {
			t.Fatalf("a narrowing scan was treated as complete: %v", blocked)
		}
		reason := episodeInventoryScanRefusal("Episodes", blocked)
		if !strings.HasPrefix(reason, "filtered-scan:") {
			t.Fatalf("refusal reason = %q, want a bounded filtered-scan reason for %v", reason, blocked)
		}
	}
	if episodeInventoryScanPublishable("Seasons", url.Values{"UserId": {"user-1"}}) {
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
	if published || !strings.HasPrefix(reason, "filtered-scan") {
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
	mergedUsers := len(refresher.byKey[firstKey.String()].userSnapshot())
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

// TestEpisodeInventoryRefreshTaskUsersMergeSynchronized covers R1: every access to
// the requesting user set goes through the task's own lock. Writers merge while
// readers take the snapshot the refresh path uses, and the final snapshot must
// still hold every requester, so the race fix does not lose the merge semantics.
func TestEpisodeInventoryRefreshTaskUsersMergeSynchronized(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	refresher := newEpisodeInventoryRefresher(harness.app)
	defer refresher.close()
	viewHash := harness.viewHash()
	key := episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-race", ViewHash: viewHash}

	// Fill the queue so a merge never starts the task and never reaches an
	// upstream: this test is only about the user set.
	refresher.mu.Lock()
	for index := 0; index < episodeInventoryRefreshQueueLimit; index++ {
		fillerKey := episodeInventoryKey{
			ServerID:         "server-a",
			SeriesOriginalID: "filler-" + intToString(index),
			ViewHash:         viewHash,
		}
		filler := &episodeInventoryRefreshTask{key: fillerKey}
		filler.addUser("filler")
		refresher.pending = append(refresher.pending, filler)
		refresher.byKey[fillerKey.String()] = filler
	}
	task := &episodeInventoryRefreshTask{key: key}
	task.addUser("seed")
	refresher.byKey[key.String()] = task
	refresher.mu.Unlock()

	const writers, readers, rounds = 8, 4, 200
	users := make([]string, writers)
	for index := range users {
		users[index] = "user-" + intToString(index)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, userID := range users {
		wg.Add(1)
		go func(userID string) {
			defer wg.Done()
			<-start
			for round := 0; round < rounds; round++ {
				if !refresher.enqueue(userID, key) {
					t.Errorf("a merged request was refused")
					return
				}
			}
		}(userID)
	}
	for reader := 0; reader < readers; reader++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for round := 0; round < rounds; round++ {
				// The same snapshot method the refresh path uses.
				_ = harness.app.anyAllowedLocalUser(task.userSnapshot(), "server-a")
			}
		}()
	}
	close(start)
	wg.Wait()

	snapshot := task.userSnapshot()
	if len(snapshot) != writers+1 {
		t.Fatalf("merged users = %v, want the seed plus %d requesters", snapshot, writers)
	}
	for index := 1; index < len(snapshot); index++ {
		if snapshot[index-1] >= snapshot[index] {
			t.Fatalf("snapshot is not sorted and unique: %v", snapshot)
		}
	}
	for _, userID := range users {
		if !containsString(snapshot, userID) {
			t.Fatalf("requester %s was lost from the merged set: %v", userID, snapshot)
		}
	}
}

// TestEpisodeInventoryAnyAllowedLocalUserKeepsGrantSemantics pins the predicate the
// refresh queue relies on: at least one requesting local user must still be allowed
// to read the source, and its input is an immutable snapshot, not a live map.
func TestEpisodeInventoryAnyAllowedLocalUserKeepsGrantSemantics(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	allowed, err := harness.userStore.Create("allowed", "secret", []string{"server-a"})
	if err != nil {
		t.Fatalf("create allowed user: %v", err)
	}
	denied, err := harness.userStore.Create("denied", "secret", []string{"server-b"})
	if err != nil {
		t.Fatalf("create denied user: %v", err)
	}
	if !harness.app.anyAllowedLocalUser([]string{denied.ID, allowed.ID}, "server-a") {
		t.Fatalf("an allowed requester was ignored because another one lost the grant")
	}
	if harness.app.anyAllowedLocalUser([]string{denied.ID}, "server-a") {
		t.Fatalf("a user without the server grant was treated as allowed")
	}
	if harness.app.anyAllowedLocalUser(nil, "server-a") {
		t.Fatalf("an empty requester set was treated as allowed")
	}
	if harness.app.anyAllowedLocalUser([]string{"missing"}, "server-a") {
		t.Fatalf("an unknown local user was treated as allowed")
	}
}

// TestEpisodeInventorySeasonNumberScanCannotReplaceSeriesInventory covers R10: a
// response fetched for one numeric Season must never be published as the whole
// series' new generation, and the active generation must survive untouched.
func TestEpisodeInventorySeasonNumberScanCannotReplaceSeriesInventory(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	key := harness.publish("series-1", []episodeTestEp{
		{originalID: "ep-01", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 1},
		{originalID: "ep-02", seasonOriginalID: "season-2", seasonNumber: 2, episodeNumber: 1},
		{originalID: "ep-03", seasonOriginalID: "season-2", seasonNumber: 2, episodeNumber: 2},
	})
	instance := seriesInstance{OriginalID: "series-1", ServerID: "server-a", Client: harness.client}
	rows := []map[string]any{{
		"Id": "ep-01", "Type": "Episode", "SeriesId": "series-1", "SeasonId": "season-1",
		"ParentIndexNumber": 1, "IndexNumber": 1,
	}}
	published, reason := harness.app.publishScannedEpisodeInventory(instance, url.Values{"Season": {"1"}}, rows)
	if published {
		t.Fatalf("season-scoped response replaced the complete series inventory: reason=%s", reason)
	}
	if !strings.HasPrefix(reason, "filtered-scan:season") {
		t.Fatalf("refusal reason = %q, want it to name the Season parameter", reason)
	}
	// The refusal is decided from the query alone: no store write and no upstream
	// read happen on the hot path of a filtered scan.
	if calls := harness.upstream.requestCount(); calls != 0 {
		t.Fatalf("a narrowing scan made %d upstream request(s)", calls)
	}
	snapshot, found, err := harness.store.snapshot(key)
	if err != nil || !found {
		t.Fatalf("snapshot: found=%v err=%v", found, err)
	}
	if snapshot.Head.ActiveGeneration != 1 || len(snapshot.Entries) != 3 {
		t.Fatalf("active generation = %d with %d entries, want the untouched 3-episode generation 1",
			snapshot.Head.ActiveGeneration, len(snapshot.Entries))
	}
}
