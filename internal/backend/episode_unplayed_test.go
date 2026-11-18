package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Watch-state clock and played_revision ordering (design 6.5).
//
// These tests drive the counting contract of N-4: the per-episode played state a
// user has today, ordered by the explicit operation that last touched it, and
// merged across the alias family of one logical episode. They live in this file
// because the unplayed count is the only consumer that depends on the ordering.
// ---------------------------------------------------------------------------

// newRevisionWatchStore opens one watch store over a fresh database and returns
// the store together with its handle, so a test can also write legacy rows and
// simulate a restart on the same file.
func newRevisionWatchStore(t *testing.T) (*WatchStore, *sqliteDB) {
	t.Helper()
	dir := t.TempDir()
	logger := NewLogger(LogConfig{Level: "error", FileLevel: "error", DataDir: dir})
	t.Cleanup(func() { logger.Close() })
	db, err := openSQLite(filepath.Join(dir, "mappings.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = closeSQLite(db) })
	ws, err := NewWatchStore(db, logger)
	if err != nil {
		t.Fatalf("new watch store: %v", err)
	}
	return ws, db
}

func TestWatchStoreMarkPlayedAliasesSharesOneRevision(t *testing.T) {
	ws, _ := newRevisionWatchStore(t)
	aliases := []string{"alias-a", "alias-b"}
	if err := ws.MarkPlayedAliases("user", aliases, true); err != nil {
		t.Fatalf("MarkPlayedAliases(true): %v", err)
	}
	rows, err := ws.GetProgressBatch("user", aliases)
	if err != nil {
		t.Fatalf("GetProgressBatch: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	revision := rows["alias-a"].PlayedRevision
	if revision == 0 {
		t.Fatalf("played_revision was not assigned")
	}
	if rows["alias-b"].PlayedRevision != revision {
		t.Fatalf("alias-b revision = %d, want %d (same operation, same revision)", rows["alias-b"].PlayedRevision, revision)
	}
	if !rows["alias-a"].Played || !rows["alias-b"].Played {
		t.Fatalf("both aliases must be played")
	}

	// An explicit unplayed mark bumps the clock again and writes the new revision
	// to the whole family, so the old true cannot win.
	if err := ws.MarkPlayedAliases("user", aliases, false); err != nil {
		t.Fatalf("MarkPlayedAliases(false): %v", err)
	}
	rows, err = ws.GetProgressBatch("user", aliases)
	if err != nil {
		t.Fatalf("GetProgressBatch: %v", err)
	}
	if rows["alias-a"].PlayedRevision <= revision {
		t.Fatalf("unplayed revision = %d, want > %d", rows["alias-a"].PlayedRevision, revision)
	}
	if merged := mergeWatchProgress(aliases, rows); merged == nil || merged.Played {
		t.Fatalf("merged played = %v, want false", merged)
	}
}

func TestWatchStoreExplicitUnplayedBeatsStaleAliasTrue(t *testing.T) {
	ws, _ := newRevisionWatchStore(t)
	if err := ws.MarkPlayedAliases("user", []string{"old", "new"}, true); err != nil {
		t.Fatalf("MarkPlayedAliases(true): %v", err)
	}
	// The user marks the item unplayed on the alias the client currently holds.
	if err := ws.MarkPlayedAliases("user", []string{"new"}, false); err != nil {
		t.Fatalf("MarkPlayedAliases(false): %v", err)
	}
	rows, err := ws.GetProgressBatch("user", []string{"old", "new"})
	if err != nil {
		t.Fatalf("GetProgressBatch: %v", err)
	}
	merged := mergeWatchProgress([]string{"old", "new"}, rows)
	if merged == nil {
		t.Fatalf("expected a merged record")
	}
	if merged.Played {
		t.Fatalf("a stale alias true overrode the newer explicit unplayed")
	}
}

func TestWatchStoreLegacyZeroRevisionsStillOr(t *testing.T) {
	ws, db := newRevisionWatchStore(t)
	// Legacy rows written before the revision column existed: played=1 on one
	// alias, no revision on either.
	if err := db.execParams(`INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, played)
		VALUES ('user', 'legacy-a', '', 1)`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	if err := db.execParams(`INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, played)
		VALUES ('user', 'legacy-b', '', 0)`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	rows, err := ws.GetProgressBatch("user", []string{"legacy-a", "legacy-b"})
	if err != nil {
		t.Fatalf("GetProgressBatch: %v", err)
	}
	merged := mergeWatchProgress([]string{"legacy-a", "legacy-b"}, rows)
	if merged == nil || !merged.Played {
		t.Fatalf("all-zero legacy rows must keep the OR behaviour")
	}
}

func TestWatchStorePlayedRevisionWritesKeepPositionAndFavorite(t *testing.T) {
	ws, _ := newRevisionWatchStore(t)
	if err := ws.RecordProgress(&WatchProgress{
		ProxyUserID: "user", VirtualItemID: "alias-a", ServerID: "srv",
		PositionTicks: 1234, RuntimeTicks: 9000, IsFavorite: true,
	}); err != nil {
		t.Fatalf("RecordProgress: %v", err)
	}
	if err := ws.MarkPlayedAliases("user", []string{"alias-a", "alias-b"}, true); err != nil {
		t.Fatalf("MarkPlayedAliases: %v", err)
	}
	row := mustGetProgress(t, ws, "user", "alias-a")
	if row == nil {
		t.Fatalf("row disappeared")
	}
	if row.PositionTicks != 1234 {
		t.Fatalf("position = %d, want 1234 (mark played must not move progress)", row.PositionTicks)
	}
	if !row.IsFavorite {
		t.Fatalf("favorite was cleared by a played write")
	}
	// The favorite-only alias keeps no invented position.
	sibling := mustGetProgress(t, ws, "user", "alias-b")
	if sibling == nil || sibling.PlayedRevision != row.PlayedRevision {
		t.Fatalf("alias-b revision = %+v, want the same revision as alias-a", sibling)
	}
	if sibling.PositionTicks != 0 {
		t.Fatalf("alias-b position = %d, want 0", sibling.PositionTicks)
	}
}

func TestWatchStoreAutoCompleteBumpsRevision(t *testing.T) {
	ws, _ := newRevisionWatchStore(t)
	// A progress report that auto-completes the item is an explicit watched
	// operation: it must allocate a revision, or a later stale alias true wins.
	if err := ws.RecordProgress(&WatchProgress{
		ProxyUserID: "user", VirtualItemID: "ep", ServerID: "srv",
		PositionTicks: 1000, RuntimeTicks: 1000,
	}); err != nil {
		t.Fatalf("RecordProgress: %v", err)
	}
	if err := ws.MarkPlayedAliases("user", []string{"ep", "ep-old"}, false); err != nil {
		t.Fatalf("MarkPlayedAliases(false): %v", err)
	}
	if err := ws.RecordProgress(&WatchProgress{
		ProxyUserID: "user", VirtualItemID: "ep", ServerID: "srv",
		PositionTicks: 1000, RuntimeTicks: 1000, Played: true,
	}); err != nil {
		t.Fatalf("RecordProgress(played): %v", err)
	}
	rows, err := ws.GetProgressBatch("user", []string{"ep", "ep-old"})
	if err != nil {
		t.Fatalf("GetProgressBatch: %v", err)
	}
	merged := mergeWatchProgress([]string{"ep", "ep-old"}, rows)
	if merged == nil || !merged.Played {
		t.Fatalf("auto-complete did not win over the older explicit unplayed")
	}
	if rows["ep"].PlayedRevision == 0 {
		t.Fatalf("auto-complete allocated no revision")
	}
}

func TestWatchStoreStartupRepairSkipsExplicitUnplayed(t *testing.T) {
	dir := t.TempDir()
	logger := NewLogger(LogConfig{Level: "error", FileLevel: "error", DataDir: dir})
	t.Cleanup(func() { logger.Close() })
	db, err := openSQLite(filepath.Join(dir, "mappings.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = closeSQLite(db) })
	// A database written before played_revision existed: one row watched past
	// 90% and never marked, one row explicitly unplayed with a non-zero revision.
	if err := db.exec(`
		CREATE TABLE user_watch_progress (
			proxy_user_id TEXT NOT NULL,
			virtual_item_id TEXT NOT NULL,
			server_id TEXT NOT NULL,
			original_item_id TEXT NOT NULL DEFAULT '',
			item_type TEXT NOT NULL DEFAULT '',
			series_virtual_id TEXT NOT NULL DEFAULT '',
			series_original_id TEXT NOT NULL DEFAULT '',
			series_name TEXT NOT NULL DEFAULT '',
			parent_index_number INTEGER NOT NULL DEFAULT 0,
			index_number INTEGER NOT NULL DEFAULT 0,
			name TEXT NOT NULL DEFAULT '',
			production_year INTEGER NOT NULL DEFAULT 0,
			provider_tmdb TEXT NOT NULL DEFAULT '',
			position_ticks INTEGER NOT NULL DEFAULT 0,
			runtime_ticks INTEGER NOT NULL DEFAULT 0,
			played INTEGER NOT NULL DEFAULT 0,
			is_favorite INTEGER NOT NULL DEFAULT 0,
			last_played INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (proxy_user_id, virtual_item_id)
		);
		INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, position_ticks, runtime_ticks, played)
			VALUES ('user', 'legacy-watched', '', 950, 1000, 0);
		INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, position_ticks, runtime_ticks, played)
			VALUES ('user', 'kept-row', '', 42, 1000, 0);
	`); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	ws, err := NewWatchStore(db, logger)
	if err != nil {
		t.Fatalf("NewWatchStore on legacy database: %v", err)
	}
	if row := mustGetProgress(t, ws, "user", "legacy-watched"); row == nil || !row.Played {
		t.Fatalf("legacy 90%% row was not repaired: %+v", row)
	}
	if row := mustGetProgress(t, ws, "user", "kept-row"); row == nil || row.PositionTicks != 42 {
		t.Fatalf("existing watch row was not preserved: %+v", row)
	}
	// The user explicitly marks it unplayed, then the service restarts.
	if err := ws.MarkPlayedAliases("user", []string{"legacy-watched"}, false); err != nil {
		t.Fatalf("MarkPlayedAliases(false): %v", err)
	}
	reopened, err := NewWatchStore(db, logger)
	if err != nil {
		t.Fatalf("reopen watch store: %v", err)
	}
	if row := mustGetProgress(t, reopened, "user", "legacy-watched"); row == nil || row.Played {
		t.Fatalf("startup repair resurrected an explicit unplayed row: %+v", row)
	}
	clock, err := reopened.watchStateClockRevision()
	if err != nil {
		t.Fatalf("clock revision: %v", err)
	}
	row := mustGetProgress(t, reopened, "user", "legacy-watched")
	if clock < row.PlayedRevision {
		t.Fatalf("clock revision = %d, want at least max(played_revision) = %d", clock, row.PlayedRevision)
	}
}

func TestWatchStoreMarkPlayedUsesAliasResolver(t *testing.T) {
	ws, _ := newRevisionWatchStore(t)
	ws.SetAliasResolver(func(virtualItemID string) []string {
		if virtualItemID == "a" {
			return []string{"a", "b"}
		}
		return []string{virtualItemID}
	})
	if err := ws.MarkPlayed("user", "a", true); err != nil {
		t.Fatalf("MarkPlayed: %v", err)
	}
	rows, err := ws.GetProgressBatch("user", []string{"a", "b"})
	if err != nil {
		t.Fatalf("GetProgressBatch: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("alias b was not written: %d rows", len(rows))
	}
	if rows["a"].PlayedRevision == 0 || rows["a"].PlayedRevision != rows["b"].PlayedRevision {
		t.Fatalf("alias revisions = %d/%d, want one shared non-zero revision", rows["a"].PlayedRevision, rows["b"].PlayedRevision)
	}
}

// ---------------------------------------------------------------------------
// Counting: |visible logical episodes \ played ones| (design 6.4).
// ---------------------------------------------------------------------------

// countHarnessSeries publishes a season-1 inventory and returns the series virtual id.
func countHarnessSeries(t *testing.T, harness *episodeTestHarness, seriesOriginalID string, episodeNumbers []int, seasonOriginalID string) string {
	t.Helper()
	episodes := make([]episodeTestEp, 0, len(episodeNumbers))
	for _, number := range episodeNumbers {
		episodes = append(episodes, episodeTestEp{
			originalID:       fmt.Sprintf("ep-%02d", number),
			seasonOriginalID: seasonOriginalID,
			seasonNumber:     1,
			episodeNumber:    number,
		})
	}
	harness.publish(seriesOriginalID, episodes)
	return harness.seriesVirtual(seriesOriginalID, harness.client.ID)
}

func countSeries(t *testing.T, harness *episodeTestHarness, userID, seriesVirtualID string) episodeUnplayedResult {
	t.Helper()
	reqCtx := harness.requestCtx(userID, "user", 0)
	return harness.app.episodeUnplayedFor(harness.request(reqCtx).Context(), reqCtx, userID, seriesVirtualID, episodeCountSeries)
}

func TestEpisodeUnplayedDesignExampleGrowsAndShrinks(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	numbers := make([]int, 0, 10)
	for number := 1; number <= 10; number++ {
		numbers = append(numbers, number)
	}
	series := countHarnessSeries(t, harness, "series-1", numbers, "season-1")
	watched := []string{
		harness.episodeVirtual("ep-01", harness.client.ID),
		harness.episodeVirtual("ep-03", harness.client.ID),
		harness.episodeVirtual("ep-08", harness.client.ID),
	}
	harness.markPlayed("user-1", watched)

	result := countSeries(t, harness, "user-1", series)
	if !result.Known || result.Total != 10 || result.Watched != 3 || result.Unplayed != 7 {
		t.Fatalf("count = %+v, want 7 unplayed of 10", result)
	}

	// A newly published episode after a complete refresh is unplayed.
	harness.now = harness.now.Add(time.Minute)
	series = countHarnessSeries(t, harness, "series-1", append(numbers, 11), "season-1")
	result = countSeries(t, harness, "user-1", series)
	if !result.Known || result.Total != 11 || result.Unplayed != 8 {
		t.Fatalf("count after a new episode = %+v, want 8 unplayed of 11", result)
	}

	// Removing an episode the user had watched shrinks both sides by one.
	remaining := []int{1, 2, 4, 5, 6, 7, 8, 9, 10, 11}
	harness.now = harness.now.Add(time.Minute)
	series = countHarnessSeries(t, harness, "series-1", remaining, "season-1")
	result = countSeries(t, harness, "user-1", series)
	if !result.Known || result.Total != 10 || result.Unplayed != 8 {
		t.Fatalf("count after removing episode 3 = %+v, want 8 unplayed of 10", result)
	}
}

func TestEpisodeUnplayedJumpWatchAndRewatch(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	series := countHarnessSeries(t, harness, "series-1", []int{1, 2, 3, 4, 5}, "season-1")
	episodeOne := harness.episodeVirtual("ep-01", harness.client.ID)
	episodeFive := harness.episodeVirtual("ep-05", harness.client.ID)
	harness.markPlayed("user-1", []string{episodeOne, episodeFive})
	if result := countSeries(t, harness, "user-1", series); result.Unplayed != 3 {
		t.Fatalf("jump-watching count = %+v, want 3 unplayed", result)
	}
	// Watching episode 1 again is still one watched episode.
	harness.now = harness.now.Add(time.Minute)
	harness.markPlayed("user-1", []string{episodeOne})
	if result := countSeries(t, harness, "user-1", series); result.Unplayed != 3 {
		t.Fatalf("rewatch count = %+v, want 3 unplayed", result)
	}
	// An explicit unplayed on the current alias wins over the older played row.
	if err := harness.watch.MarkPlayedAliases("user-1", []string{episodeFive}, false); err != nil {
		t.Fatalf("MarkPlayedAliases(false): %v", err)
	}
	if result := countSeries(t, harness, "user-1", series); result.Unplayed != 4 {
		t.Fatalf("explicit unplayed count = %+v, want 4 unplayed", result)
	}
}

func TestEpisodeUnplayedTwoUsersDifferForTheSameSeries(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	series := countHarnessSeries(t, harness, "series-1", []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, "season-1")
	var firstUser []string
	for _, number := range []int{1, 3, 8} {
		firstUser = append(firstUser, harness.episodeVirtual(fmt.Sprintf("ep-%02d", number), harness.client.ID))
	}
	harness.markPlayed("user-1", firstUser)
	harness.markPlayed("user-2", []string{harness.episodeVirtual("ep-02", harness.client.ID)})

	first := countSeries(t, harness, "user-1", series)
	second := countSeries(t, harness, "user-2", series)
	if first.Unplayed != 7 {
		t.Fatalf("user-1 unplayed = %d, want 7", first.Unplayed)
	}
	if second.Unplayed != 9 {
		t.Fatalf("user-2 unplayed = %d, want 9", second.Unplayed)
	}
}

func TestEpisodeUnplayedCrossServerDuplicateCountsOnce(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	second := &UpstreamClient{
		ID:         "server-b",
		Name:       "server-b",
		BaseURL:    harness.upstream.server.URL,
		httpClient: harness.client.httpClient,
		transport:  http.DefaultTransport,
		timeouts:   TimeoutsConfig{API: 5000},
	}
	second.setOnline("upstream-token-b", "upstream-user-b")
	harness.app.Upstream.clients = append(harness.app.Upstream.clients, second)

	seriesVirtual := harness.seriesVirtual("series-1", "server-a")
	harness.idStore.AssociateAdditionalInstance(seriesVirtual, "series-1", "server-b")
	episodeA := harness.episodeVirtual("ep-01", "server-a")
	episodeB := harness.episodeVirtual("ep-01", "server-b")
	harness.idStore.AssociateAdditionalInstance(episodeA, "ep-01", "server-b")

	providers := map[string]any{"Tvdb": "80379"}
	harness.publishKey(
		episodeInventoryKey{ServerID: "server-a", SeriesOriginalID: "series-1", ViewHash: harness.viewHash()},
		[]episodeTestEp{{originalID: "ep-01", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 1, providers: providers}},
	)
	keyB := episodeInventoryKey{ServerID: "server-b", SeriesOriginalID: "series-1", ViewHash: ""}
	hashB, err := episodeInventoryViewHash(second)
	if err != nil {
		t.Fatalf("view hash for server-b: %v", err)
	}
	keyB.ViewHash = hashB
	harness.publishKey(keyB, []episodeTestEp{{
		originalID: "ep-01", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 1, providers: providers,
	}})

	result := countSeries(t, harness, "user-1", seriesVirtual)
	if !result.Known || result.Total != 1 || result.Unplayed != 1 {
		t.Fatalf("cross-server duplicate count = %+v, want one logical episode", result)
	}
	// Watching the copy on the other server covers the logical episode.
	harness.markPlayed("user-1", []string{episodeB})
	if result := countSeries(t, harness, "user-1", seriesVirtual); result.Unplayed != 0 {
		t.Fatalf("count after watching the other copy = %+v, want 0", result)
	}
}

func TestReviewSixDiscoveryRequiredForExactCount(t *testing.T) {
	h := newEpisodeTestHarness(t)
	series := countHarnessSeries(t, h, "series-1", []int{1}, "season-1")
	second := &UpstreamClient{ID: "server-b", BaseURL: h.upstream.server.URL, httpClient: h.client.httpClient}
	second.setOnline("tok-b", "user-b")
	h.app.Upstream.clients = append(h.app.Upstream.clients, second)
	if result := countSeries(t, h, "user-1", series); result.Known {
		t.Fatalf("unknown peer discovery nevertheless reports an exact total: %+v", result)
	}
}

func TestEpisodeUnplayedSourceRangeRequiresScopeValidEvidence(t *testing.T) {
	h := newEpisodeTestHarness(t)
	series := countHarnessSeries(t, h, "series-1", []int{1, 2}, "season-1")
	second := &UpstreamClient{ID: "server-b", BaseURL: h.upstream.server.URL, httpClient: h.client.httpClient}
	second.setOnline("tok-b", "user-b")
	h.app.Upstream.clients = append(h.app.Upstream.clients, second)

	familyDigest := seriesDiscoveryFamilyDigest([]seriesDiscoveryFamilyMember{{
		serverID:   "server-a",
		originalID: "series-1",
		viewDigest: seriesIdentityViewDigest(h.app, h.client),
	}})
	storeEvidence := func(peer *UpstreamClient) {
		now := time.Now()
		evidence := seriesDiscoveryEvidence{
			Complete:    true,
			Reason:      seriesDiscoveryReasonOK,
			CompletedAt: now,
		}
		evidence.Scope = seriesDiscoveryEvidenceScope(familyDigest, peer.ID, seriesIdentityViewDigest(h.app, peer))
		h.app.seriesMetadata.storeDiscovery(seriesDiscoveryEvidenceKey(evidence.Scope), evidence, now)
	}
	storeEvidence(second)
	if result := countSeries(t, h, "user-1", series); !result.Known || result.Total != 2 || result.Unplayed != 2 {
		t.Fatalf("a proven negative peer conclusion did not make the count exact: %+v", result)
	}
	// The peer switches upstream account: the old proof must not be reused.
	second.setOnline("tok-b2", "user-b2")
	if result := countSeries(t, h, "user-1", series); result.Known {
		t.Fatalf("a switched peer account reused stale discovery evidence: %+v", result)
	}
	storeEvidence(second)
	if result := countSeries(t, h, "user-1", series); !result.Known {
		t.Fatalf("refreshed evidence did not make the count exact: %+v", result)
	}
	// A newly authorized online server has no proof at all.
	third := &UpstreamClient{ID: "server-c", BaseURL: h.upstream.server.URL, httpClient: h.client.httpClient}
	third.setOnline("tok-c", "user-c")
	h.app.Upstream.clients = append(h.app.Upstream.clients, third)
	if result := countSeries(t, h, "user-1", series); result.Known {
		t.Fatalf("a newly authorized server was treated as proven without discovery: %+v", result)
	}
}

// ---------------------------------------------------------------------------
// Unknown states: the count is withheld, never zero (design 6.6).
// ---------------------------------------------------------------------------

// assertUnknownContainer checks the response shape of an unprovable container:
// both count fields are gone from the item and its UserData, the status marker says
// unknown, the container Played is false and no percentage survives.
func assertUnknownContainer(t *testing.T, item map[string]any) {
	t.Helper()
	if _, present := item["RecursiveUnplayedItemCount"]; present {
		t.Fatalf("RecursiveUnplayedItemCount survived an unknown count")
	}
	if status := item["EioUnplayedCountStatus"]; status != "unknown" {
		t.Fatalf("EioUnplayedCountStatus = %v, want unknown", status)
	}
	block, ok := item["UserData"].(map[string]any)
	if !ok {
		t.Fatalf("item carries no UserData block")
	}
	if _, present := block["UnplayedItemCount"]; present {
		t.Fatalf("UserData.UnplayedItemCount survived an unknown count")
	}
	if _, present := block["PlayedPercentage"]; present {
		t.Fatalf("PlayedPercentage survived an unknown count")
	}
	if played, _ := block["Played"].(bool); played {
		t.Fatalf("an unknown container claimed Played=true")
	}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("marshal item: %v", err)
	}
	for _, key := range []string{"UnplayedItemCount", "PlayedPercentage"} {
		if strings.Contains(string(raw), key) {
			t.Fatalf("JSON still carries %s: %s", key, raw)
		}
	}
}

// seriesItem is the response DTO a Series carries in a list.
func seriesItem(virtualID string) map[string]any {
	return map[string]any{
		"Id":                         virtualID,
		"Type":                       "Series",
		"Name":                       "Series",
		"RecursiveUnplayedItemCount": float64(99),
		"UserData": map[string]any{
			"Played":                false,
			"PlayedPercentage":      float64(12.5),
			"UnplayedItemCount":     float64(99),
			"PlaybackPositionTicks": float64(0),
			"IsFavorite":            false,
		},
	}
}

func sanitizeItems(t *testing.T, harness *episodeTestHarness, reqCtx *RequestContext, items []map[string]any) {
	t.Helper()
	if err := harness.app.sanitizeResponseUserDataItems(harness.request(reqCtx), items); err != nil {
		t.Fatalf("sanitizeResponseUserDataItems: %v", err)
	}
}

func TestEpisodeUnplayedUnknownCasesDropBothFields(t *testing.T) {
	cases := []struct {
		name    string
		arrange func(t *testing.T, harness *episodeTestHarness) string
	}{
		{
			name: "no inventory",
			arrange: func(t *testing.T, harness *episodeTestHarness) string {
				return harness.seriesVirtual("series-1", harness.client.ID)
			},
		},
		{
			name: "stale inventory",
			arrange: func(t *testing.T, harness *episodeTestHarness) string {
				series := countHarnessSeries(t, harness, "series-1", []int{1, 2}, "season-1")
				harness.now = harness.now.Add(episodeInventoryFreshWindow + time.Minute)
				return series
			},
		},
		{
			name: "source offline",
			arrange: func(t *testing.T, harness *episodeTestHarness) string {
				series := countHarnessSeries(t, harness, "series-1", []int{1, 2}, "season-1")
				harness.client.setOffline("down")
				return series
			},
		},
		{
			name: "content view changed",
			arrange: func(t *testing.T, harness *episodeTestHarness) string {
				series := countHarnessSeries(t, harness, "series-1", []int{1, 2}, "season-1")
				harness.client.setOnline("upstream-token", "another-upstream-user")
				return series
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			harness := newEpisodeTestHarness(t)
			series := testCase.arrange(t, harness)
			item := seriesItem(series)
			sanitizeItems(t, harness, harness.requestCtx("user-1", "user", 0), []map[string]any{item})
			assertUnknownContainer(t, item)
		})
	}
}

func TestEpisodeUnplayedUnknownKeepsTheListUsable(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	series := harness.seriesVirtual("series-1", harness.client.ID)
	items := []map[string]any{seriesItem(series), seriesItem(series)}
	sanitizeItems(t, harness, harness.requestCtx("user-1", "user", 0), items)
	for _, item := range items {
		assertUnknownContainer(t, item)
	}
}

func TestEpisodeUnplayedSeasonUsesRealPhysicalOwnership(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	// Season 1 of series-1 owns episodes 1..3; another season copy with the same
	// number belongs to a different series and must never be counted here.
	harness.idStore.RegisterResourceParent("season", harness.client.ID, "season-1", "series-1")
	seasonVirtual := harness.seriesVirtual("season-1", harness.client.ID)
	harness.idStore.RegisterResourceParent("season", harness.client.ID, "season-9", "series-9")

	harness.publish("series-1", []episodeTestEp{
		{originalID: "ep-01", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 1},
		{originalID: "ep-02", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 2},
		{originalID: "ep-09", seasonOriginalID: "season-8", seasonNumber: 1, episodeNumber: 3},
	})
	harness.markPlayed("user-1", []string{harness.episodeVirtual("ep-01", harness.client.ID)})

	reqCtx := harness.requestCtx("user-1", "user", 0)
	result := harness.app.episodeUnplayedFor(harness.request(reqCtx).Context(), reqCtx, "user-1", seasonVirtual, episodeCountSeason)
	if !result.Known {
		t.Fatalf("season count unknown: %+v", result)
	}
	if result.Total != 2 || result.Unplayed != 1 {
		t.Fatalf("season count = %+v, want 1 unplayed of the 2 real season-1 episodes", result)
	}

	// A season copy whose parent series cannot be confirmed is unknown, never 0.
	unconfirmed := harness.seriesVirtual("season-7", harness.client.ID)
	result = harness.app.episodeUnplayedFor(harness.request(reqCtx).Context(), reqCtx, "user-1", unconfirmed, episodeCountSeason)
	if result.Known {
		t.Fatalf("a season without a confirmed parent answered %+v", result)
	}
}

// ---------------------------------------------------------------------------
// Overlay: where the two count fields land in a response (design 6.6).
// ---------------------------------------------------------------------------

func TestUserdataOverlayContainerAllPlayed(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	series := countHarnessSeries(t, harness, "series-1", []int{1, 2}, "season-1")
	harness.markPlayed("user-1", []string{
		harness.episodeVirtual("ep-01", harness.client.ID),
		harness.episodeVirtual("ep-02", harness.client.ID),
	})
	item := seriesItem(series)
	sanitizeItems(t, harness, harness.requestCtx("user-1", "user", 0), []map[string]any{item})
	if count, ok := item["RecursiveUnplayedItemCount"].(int64); !ok || count != 0 {
		t.Fatalf("RecursiveUnplayedItemCount = %v, want 0", item["RecursiveUnplayedItemCount"])
	}
	if status := item["EioUnplayedCountStatus"]; status != "known" {
		t.Fatalf("EioUnplayedCountStatus = %v, want known", status)
	}
	block := item["UserData"].(map[string]any)
	if count, ok := block["UnplayedItemCount"].(int64); !ok || count != 0 {
		t.Fatalf("UserData.UnplayedItemCount = %v, want 0", block["UnplayedItemCount"])
	}
	if played, _ := block["Played"].(bool); !played {
		t.Fatalf("an entirely watched container must report Played=true")
	}
	if percentage, ok := block["PlayedPercentage"].(int64); !ok || percentage != 100 {
		t.Fatalf("PlayedPercentage = %v, want 100", block["PlayedPercentage"])
	}
}

func TestUserdataOverlayContainerPartialAndEmpty(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	series := countHarnessSeries(t, harness, "series-1", []int{1, 2, 3, 4}, "season-1")
	harness.markPlayed("user-1", []string{harness.episodeVirtual("ep-01", harness.client.ID)})
	item := seriesItem(series)
	sanitizeItems(t, harness, harness.requestCtx("user-1", "user", 0), []map[string]any{item})
	if count, ok := item["RecursiveUnplayedItemCount"].(int64); !ok || count != 3 {
		t.Fatalf("RecursiveUnplayedItemCount = %v, want 3", item["RecursiveUnplayedItemCount"])
	}
	block := item["UserData"].(map[string]any)
	if played, _ := block["Played"].(bool); played {
		t.Fatalf("a partially watched container must not report Played=true")
	}
	if percentage, ok := block["PlayedPercentage"].(int64); !ok || percentage != 25 {
		t.Fatalf("PlayedPercentage = %v, want 25", block["PlayedPercentage"])
	}

	// A complete but empty inventory is a proven zero, not an unknown.
	harness.now = harness.now.Add(time.Minute)
	emptySeries := countHarnessSeries(t, harness, "series-empty", nil, "season-empty")
	emptyItem := seriesItem(emptySeries)
	sanitizeItems(t, harness, harness.requestCtx("user-1", "user", 0), []map[string]any{emptyItem})
	if count, ok := emptyItem["RecursiveUnplayedItemCount"].(int64); !ok || count != 0 {
		t.Fatalf("empty container count = %v, want a proven 0", emptyItem["RecursiveUnplayedItemCount"])
	}
	if status := emptyItem["EioUnplayedCountStatus"]; status != "known" {
		t.Fatalf("empty container status = %v, want known", status)
	}
}

func TestUserdataOverlayAdminAndAnonymousPassThrough(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	series := harness.seriesVirtual("series-1", harness.client.ID)
	for _, role := range []string{"admin", ""} {
		item := seriesItem(series)
		reqCtx := &RequestContext{Parental: newParentalReadSession(0, false)}
		if role != "" {
			reqCtx.ProxyUser = &tokenInfo{UserID: "admin-1", Username: "admin", Role: role}
		}
		sanitizeItems(t, harness, reqCtx, []map[string]any{item})
		if count, ok := item["RecursiveUnplayedItemCount"].(float64); !ok || count != 99 {
			t.Fatalf("%s response was rewritten: %v", role, item["RecursiveUnplayedItemCount"])
		}
		if status, present := item["EioUnplayedCountStatus"]; present {
			t.Fatalf("%s response gained a status marker: %v", role, status)
		}
	}
}

func TestUserdataOverlayNestedListAndStandaloneDTO(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	series := countHarnessSeries(t, harness, "series-1", []int{1, 2, 3}, "season-1")
	harness.markPlayed("user-1", []string{harness.episodeVirtual("ep-01", harness.client.ID)})

	nested := map[string]any{
		"Items": []any{seriesItem(series)},
	}
	sanitizeItems(t, harness, harness.requestCtx("user-1", "user", 0), []map[string]any{nested})
	nestedItem := nested["Items"].([]any)[0].(map[string]any)
	if count, ok := nestedItem["RecursiveUnplayedItemCount"].(int64); !ok || count != 2 {
		t.Fatalf("nested series count = %v, want 2", nestedItem["RecursiveUnplayedItemCount"])
	}

	// A standalone UserData DTO is resolved through its ItemId.
	standalone := map[string]any{
		"ItemId":                series,
		"Played":                false,
		"UnplayedItemCount":     float64(99),
		"PlaybackPositionTicks": float64(0),
		"IsFavorite":            false,
	}
	reqCtx := harness.requestCtx("user-1", "user", 0)
	payload := []map[string]any{standalone}
	if err := harness.app.sanitizeResponseUserDataItems(harness.request(reqCtx), payload); err != nil {
		t.Fatalf("sanitize standalone: %v", err)
	}
	if count, ok := standalone["UnplayedItemCount"].(int64); !ok || count != 2 {
		t.Fatalf("standalone UnplayedItemCount = %v, want 2", standalone["UnplayedItemCount"])
	}

	// A standalone DTO whose identity is not a countable container loses the field.
	unknown := map[string]any{
		"ItemId":                "virtual-unknown",
		"Played":                false,
		"UnplayedItemCount":     float64(99),
		"PlaybackPositionTicks": float64(0),
		"IsFavorite":            false,
	}
	payload = []map[string]any{unknown}
	if err := harness.app.sanitizeResponseUserDataItems(harness.request(reqCtx), payload); err != nil {
		t.Fatalf("sanitize unknown standalone: %v", err)
	}
	if _, present := unknown["UnplayedItemCount"]; present {
		t.Fatalf("an unconfirmable standalone count was kept: %v", unknown["UnplayedItemCount"])
	}
}

func TestUserdataOverlayLeafItemKeepsItsOwnState(t *testing.T) {
	harness := newEpisodeTestHarness(t)
	movie := harness.episodeVirtual("movie-1", harness.client.ID)
	harness.markPlayed("user-1", []string{movie})
	item := map[string]any{
		"Id":   movie,
		"Type": "Movie",
		"UserData": map[string]any{
			"Played":                false,
			"UnplayedItemCount":     float64(99),
			"PlaybackPositionTicks": float64(0),
			"IsFavorite":            false,
		},
	}
	sanitizeItems(t, harness, harness.requestCtx("user-1", "user", 0), []map[string]any{item})
	if _, present := item["RecursiveUnplayedItemCount"]; present {
		t.Fatalf("a leaf item gained a recursive unplayed count")
	}
	if _, present := item["EioUnplayedCountStatus"]; present {
		t.Fatalf("a leaf item gained an unplayed-count status")
	}
	block := item["UserData"].(map[string]any)
	if played, _ := block["Played"].(bool); !played {
		t.Fatalf("the leaf item's own played state was not used")
	}
	if count, ok := block["UnplayedItemCount"].(int64); !ok || count != 0 {
		t.Fatalf("leaf UnplayedItemCount = %v, want the clean default 0", block["UnplayedItemCount"])
	}
}
