// episode_inventory_refresh.go owns the bounded refresh lifecycle of the shared
// episode inventory: how a scan is proven complete, how one is staged and
// published, the failure/backoff state of a source, and the App-owned queue that
// refreshes a page's series without blocking the response (design 6.2 / 6.3).
package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ————— failure state and the content-view digest ————————————————

// Failure classes are bounded, non-identifying labels: retry_after and the class
// are the only failure state a source keeps, and the previous generation plus the
// user's watch rows are preserved (design 6.2).
const (
	episodeInventoryFailureUpstream   = "upstream"
	episodeInventoryFailureTimeout    = "timeout"
	episodeInventoryFailureBudget     = "budget"
	episodeInventoryFailurePagination = "pagination"
	episodeInventoryFailureView       = "view"
	episodeInventoryFailureStore      = "store"
	episodeInventoryFailureInvalid    = "invalid"
	episodeInventoryFailureOffline    = "offline"
	episodeInventoryViewVersion       = "episode-inventory-view-v1"
)

// episodeInventoryBackoff doubles the previous window between 30 seconds and five
// minutes, so a page render after a failure does not immediately retry upstream
// (design 6.3).
func episodeInventoryBackoff(previous time.Duration) time.Duration {
	const (
		minWindow = 30 * time.Second
		maxWindow = 5 * time.Minute
	)
	if previous < minWindow {
		return minWindow
	}
	// The stored window includes up to 50% jitter. Recover its base tier
	// before doubling so successive failures never compound the extra delay.
	for tier := minWindow; tier < maxWindow; tier *= 2 {
		if previous < tier*2 {
			return min(tier*2, maxWindow)
		}
	}
	return maxWindow
}

// boundedFailureClass keeps only a short lowercase label so no upstream error text
// (which can carry a host, a path or a credential fragment) is persisted.
func boundedFailureClass(class string) string {
	out := make([]byte, 0, 32)
	for i := 0; i < len(class) && len(out) < 32; i++ {
		c := class[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c+'a'-'A')
		}
	}
	if len(out) == 0 {
		return "unknown"
	}
	return string(out)
}

// recordFailure stores the class and the next retry time of a failed refresh, or
// creates a head row that carries only that failure state. It never touches the
// active generation, so a previously complete inventory stays readable until it
// goes stale.
func (s *episodeInventoryStore) recordFailure(key episodeInventoryKey, class string, now time.Time) error {
	if s == nil || s.db == nil {
		return errEpisodeInventoryUnavailable
	}
	if !key.valid() {
		return errEpisodeInventoryInvalid
	}
	if now.IsZero() {
		now = s.clock()
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	return s.db.withWriteTx(func() error {
		current, found, err := s.loadHead(key)
		if err != nil {
			return err
		}
		previous := time.Duration(0)
		epoch := int64(0)
		if found {
			epoch = current.RefreshEpoch
			if current.RetryAfter > current.LastAttemptAt {
				previous = time.Duration(current.RetryAfter-current.LastAttemptAt) * time.Millisecond
			}
		}
		retryAfter := now.Add(s.timing.delay(episodeInventoryBackoff(previous))).UnixMilli()
		query := "INSERT INTO episode_inventory_heads (" +
			"server_id, series_original_id, source_view_hash, active_generation," +
			" complete, completed_at, expires_at, last_attempt_at, retry_after," +
			" last_failure, refresh_epoch, stored_bytes, last_access_at)" +
			" VALUES (?, ?, ?, 0, 0, 0, 0, ?, ?, ?, ?, 0, ?)" +
			" ON CONFLICT(server_id, series_original_id, source_view_hash) DO UPDATE SET" +
			" last_attempt_at = excluded.last_attempt_at," +
			" retry_after = excluded.retry_after," +
			" last_failure = excluded.last_failure"
		return s.db.execParams(query,
			key.ServerID, key.SeriesOriginalID, key.ViewHash,
			now.UnixMilli(), retryAfter, boundedFailureClass(class), epoch, now.UnixMilli())
	})
}

// retryBlocked reports whether a failed source is still inside its backoff window.
// A plain list render uses it to keep answering unknown without re-queuing.
func (s *episodeInventoryStore) retryBlocked(key episodeInventoryKey, now time.Time) bool {
	head, found, err := s.head(key)
	if err != nil || !found || head.RetryAfter <= 0 {
		return false
	}
	return now.Before(time.UnixMilli(head.RetryAfter))
}

// invalidate expires one source and moves its refresh epoch. A refresh task that
// started before the invalidation cannot commit its older view as complete.
func (s *episodeInventoryStore) invalidate(key episodeInventoryKey) error {
	if s == nil || s.db == nil {
		return errEpisodeInventoryUnavailable
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	query := "UPDATE episode_inventory_heads" +
		" SET refresh_epoch = refresh_epoch + 1, complete = 0, expires_at = 0" +
		" WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ?"
	return s.db.writeParams(query, key.ServerID, key.SeriesOriginalID, key.ViewHash)
}

// episodeInventoryViewHash derives the content-view digest of one upstream: the
// configured client identity the scan ran under plus the authenticated upstream
// subject. Two views never share a completeness proof, and a re-login as a
// different upstream user invalidates every inventory collected under the old one.
func episodeInventoryViewHash(client *UpstreamClient) (string, error) {
	if client == nil || !client.IsOnline() {
		return "", errEpisodeInventorySourceOffline
	}
	snapshot := client.authSnapshot()
	if snapshot.UserID == "" || snapshot.AccessToken == "" {
		return "", errEpisodeInventorySourceOffline
	}
	return episodeInventoryDigest([]string{
		episodeInventoryViewVersion,
		client.ID,
		snapshot.UserID,
		snapshot.ConfigRevision,
		client.residentIdentitySource(),
	}), nil
}

// episodeInventoryDigest hashes length-prefixed fields, so no combination of
// values can collide with another combination.
func episodeInventoryDigest(fields []string) string {
	var builder []byte
	for _, field := range fields {
		builder = append(builder, []byte(fmt.Sprintf("%d:%s", len(field), field))...)
		builder = append(builder, 0)
	}
	sum := sha256.Sum256(builder)
	return hex.EncodeToString(sum[:])
}

// ————— what a scan proved ————————————————

// episodeInventoryScanPublishable reports whether one show scan can prove the
// whole physical series (design 6.2). The rule is a whitelist: only parameters
// that provably cannot change which episodes belong to the series may accompany a
// complete scan. Anything else — a season scope, an explicit id list, a search, a
// user-state filter, a date or provider window, a paging window — can describe a
// subset, so none of them may publish a complete inventory.
func episodeInventoryScanPublishable(suffix string, query url.Values) bool {
	return episodeInventoryScanRefusal(suffix, query) == ""
}

// episodeInventoryScanAllowedParams lists the query parameters that cannot narrow
// the member set of a series' episode scan. UserId only decorates the response
// with user state, Fields/EnableUserData select fields, SortBy/SortOrder order it,
// EnableImages/ImageTypeLimit/EnableImageTypes select artwork and
// EnableTotalRecordCount changes the envelope. The credential spellings are
// identity, never a filter (and the upstream client replaces them with its own
// authentication anyway).
var episodeInventoryScanAllowedParams = map[string]struct{}{
	"userid":                 {},
	"fields":                 {},
	"sortby":                 {},
	"sortorder":              {},
	"enableimages":           {},
	"imagetypelimit":         {},
	"enableimagetypes":       {},
	"enableuserdata":         {},
	"enabletotalrecordcount": {},
	"api_key":                {},
	"apikey":                 {},
	"x-emby-token":           {},
	"x-mediabrowser-token":   {},
	"x-emby-client":          {},
	"x-emby-client-version":  {},
	"x-emby-device-id":       {},
	"x-emby-device-name":     {},
	"deviceid":               {},
}

// episodeInventoryScanRefusal returns the bounded reason a scan cannot prove the
// whole series, or "" when it can. The reason names the offending parameter (a
// short lowercase label, never arbitrary client text), so a refused publish is
// diagnosable without logging the query. The chosen parameter is the
// lexicographically smallest offender, so one query always yields one reason.
func episodeInventoryScanRefusal(suffix string, query url.Values) string {
	if suffix != "Episodes" {
		return "filtered-scan:listing-" + boundedQueryParameterName(suffix)
	}
	offender := ""
	for name, values := range query {
		if !inventoryQueryValuesPresent(values) {
			// An empty parameter cannot narrow a scan.
			continue
		}
		canonical := strings.ToLower(strings.TrimSpace(name))
		if _, allowed := episodeInventoryScanAllowedParams[canonical]; allowed {
			continue
		}
		if offender == "" || canonical < offender {
			offender = canonical
		}
	}
	if offender == "" {
		return ""
	}
	return "filtered-scan:" + boundedQueryParameterName(offender)
}

// inventoryQueryValuesPresent reports whether one parameter carries any non-empty
// value. The empty spelling a client uses to clear a filter is not a filter.
func inventoryQueryValuesPresent(values []string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

// boundedQueryParameterName keeps only a short lowercase label of a query
// parameter, so a refusal reason is bounded and never echoes arbitrary client
// input.
func boundedQueryParameterName(name string) string {
	out := make([]byte, 0, 32)
	for i := 0; i < len(name) && len(out) < 32; i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c+'a'-'A')
		}
	}
	if len(out) == 0 {
		return "unknown"
	}
	return string(out)
}

// episodeInventoryMetadata keeps only the identity and visibility fields an
// inventory entry may store. UserData, tokens, media URLs and viewer preferences
// never enter it (design 6.1).
func episodeInventoryMetadata(item map[string]any) map[string]any {
	metadata := map[string]any{}
	for _, key := range []string{"Type", "SeriesId", "SeasonId", "OfficialRating", "LibraryId"} {
		if value, ok := item[key].(string); ok && strings.TrimSpace(value) != "" {
			metadata[key] = strings.TrimSpace(value)
		}
	}
	if raw, ok := item["ProviderIds"].(map[string]any); ok && len(raw) > 0 {
		providers := map[string]any{}
		for provider, value := range raw {
			id, ok := value.(string)
			provider = strings.ToLower(strings.TrimSpace(provider))
			id = strings.TrimSpace(id)
			if !ok || provider == "" || id == "" {
				continue
			}
			providers[provider] = id
		}
		if len(providers) > 0 {
			metadata["ProviderIds"] = providers
		}
	}
	for _, key := range []string{"ParentIndexNumber", "IndexNumber"} {
		if number, ok := numericInt(item[key]); ok {
			metadata[key] = number
		}
	}
	return metadata
}

// episodeInventoryCoordinate returns one season/episode coordinate, or -1 when the
// upstream did not send it. -1 keeps the SQL columns "not present" distinct from
// a real season 0 (specials) without relying on NULL binding.
func episodeInventoryCoordinate(item map[string]any, key string) int {
	if number, ok := numericInt(item[key]); ok {
		return number
	}
	return -1
}

// Pin membership until a local inventory write finishes. Reload detaches the
// group before waiting, so no Add can race a removed server's Wait.
func (a *App) lockInventorySource(serverID string) (unlock func(), ok bool) {
	pool := a.Upstream
	if pool == nil {
		return func() {}, true
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, client := range pool.clients {
		if client == nil || client.ID != serverID {
			continue
		}
		if pool.inventoryWrites == nil {
			pool.inventoryWrites = make(map[string]*sync.WaitGroup)
		}
		writes := pool.inventoryWrites[serverID]
		if writes == nil {
			writes = new(sync.WaitGroup)
			pool.inventoryWrites[serverID] = writes
		}
		writes.Add(1)
		return writes.Done, true
	}
	return nil, false
}

func (a *App) recordInventoryFailure(key episodeInventoryKey, class string, now time.Time) error {
	unlock, ok := a.lockInventorySource(key.ServerID)
	if !ok {
		return errEpisodeInventorySourceOffline
	}
	defer unlock()
	return a.EpisodeInventory.recordFailure(key, class, now)
}

// buildEpisodeInventoryEntries converts the scanned rows of one physical series
// into inventory entries. Every minted episode ID is committed before the caller
// publishes, so a published entry never points at an ID that another request has
// still to write.
func (a *App) buildEpisodeInventoryEntries(serverID, seriesOriginalID string, rows []map[string]any) ([]episodeInventoryEntry, error) {
	if a.IDStore == nil {
		return nil, errEpisodeInventoryUnavailable
	}
	unlock, ok := a.lockInventorySource(serverID)
	if !ok {
		return nil, errEpisodeInventorySourceOffline
	}
	defer unlock()
	batch := a.IDStore.beginWriteBatch()
	defer func() { _ = batch.commit() }()
	entries := make([]episodeInventoryEntry, 0, len(rows))
	for _, item := range rows {
		originalID, _ := item["Id"].(string)
		originalID = strings.TrimSpace(originalID)
		if originalID == "" {
			return nil, fmt.Errorf("%w: episode without an id", errEpisodeInventoryInvalid)
		}
		if itemType, _ := item["Type"].(string); itemType != "Episode" {
			return nil, fmt.Errorf("%w: %s is not an episode", errEpisodeInventoryInvalid, originalID)
		}
		if series, _ := item["SeriesId"].(string); strings.TrimSpace(series) != seriesOriginalID {
			return nil, fmt.Errorf("%w: %s does not belong to the scanned series", errEpisodeInventoryInvalid, originalID)
		}
		seasonID, _ := item["SeasonId"].(string)
		virtualID := batch.GetOrCreateVirtualID(originalID, serverID)
		// The inventory publishes the whole identity, including associations
		// that another open batch may have registered but not committed.
		a.IDStore.mu.RLock()
		mapped := a.IDStore.virtualToOriginal[virtualID]
		if mapped != nil && (!mapped.persisted || a.IDStore.hasPendingInstancesLocked(mapped)) {
			batch.enqueue(idBatchRow{virtualID: virtualID})
		}
		a.IDStore.mu.RUnlock()
		entries = append(entries, episodeInventoryEntry{
			EpisodeOriginalID: originalID,
			SeasonOriginalID:  strings.TrimSpace(seasonID),
			SeasonNumber:      episodeInventoryCoordinate(item, "ParentIndexNumber"),
			EpisodeNumber:     episodeInventoryCoordinate(item, "IndexNumber"),
			VirtualItemID:     virtualID,
			Metadata:          episodeInventoryMetadata(item),
		})
		if len(entries) > episodeInventoryMaxEpisodes {
			return nil, fmt.Errorf("%w: more than %d episodes", errEpisodeInventoryCapExceeded, episodeInventoryMaxEpisodes)
		}
	}
	if err := batch.commit(); err != nil {
		return nil, fmt.Errorf("%w: %w", errEpisodeInventoryUnavailable, err)
	}
	return entries, nil
}

func episodeInventoryBuildFailure(err error) string {
	if errors.Is(err, errEpisodeInventoryUnavailable) {
		return episodeInventoryFailureStore
	}
	if errors.Is(err, errEpisodeInventoryCapExceeded) {
		return episodeInventoryFailureBudget
	}
	return episodeInventoryFailureInvalid
}

// publishEpisodeInventory protects the referenced IDs against concurrent removal
// or rehoming until the inventory transaction finishes.
func (a *App) publishEpisodeInventory(pub episodeInventoryPublish) (episodeInventoryHead, error) {
	finishRebuildOperation := a.IDStore.beginRebuildOperation()
	defer finishRebuildOperation()
	unlock, ok := a.lockInventorySource(pub.Key.ServerID)
	if !ok {
		return episodeInventoryHead{}, errEpisodeInventorySourceOffline
	}
	defer unlock()
	store := a.IDStore
	store.mu.RLock()
	defer store.mu.RUnlock()
	if !store.inventoryIDsDurableLocked(pub.Key.ServerID, pub.Entries) {
		return episodeInventoryHead{}, errEpisodeInventoryUnavailable
	}
	return a.EpisodeInventory.publish(pub)
}

// inventoryIDsDurableLocked checks the persisted public ID and its physical
// source. The caller holds the IDStore read lock.
func (s *IDStore) inventoryIDsDurableLocked(serverID string, entries []episodeInventoryEntry) bool {
	for _, entry := range entries {
		mapped := s.virtualToOriginal[entry.VirtualItemID]
		if mapped == nil || !mapped.persisted {
			return false
		}
		physical := AdditionalInstance{OriginalID: entry.EpisodeOriginalID, ServerID: serverID}
		if !s.pairDurableLocked(mapped, physical) {
			return false
		}
	}
	return true
}

// publishScannedEpisodeInventory publishes one physical series' complete episode
// scan. It runs on the request's own goroutine under ctx and adds exactly one
// bounded ancestor read that proves the series' library attribution; the caller
// already fetched the whole episode list (design 6.3). It returns whether a
// complete inventory was published and, when not, the bounded reason.
func (a *App) publishScannedEpisodeInventory(ctx context.Context, inst seriesInstance, query url.Values, rows []map[string]any) (bool, string) {
	if a == nil || a.EpisodeInventory == nil {
		return false, "store-unavailable"
	}
	if reason := episodeInventoryScanRefusal("Episodes", query); reason != "" {
		return false, reason
	}
	viewHash, err := episodeInventoryViewHash(inst.Client)
	if err != nil {
		return false, "source-offline"
	}
	entries, err := a.buildEpisodeInventoryEntries(inst.ServerID, inst.OriginalID, rows)
	if err != nil {
		return false, episodeInventoryBuildFailure(err)
	}
	key := episodeInventoryKey{ServerID: inst.ServerID, SeriesOriginalID: inst.OriginalID, ViewHash: viewHash}
	epoch, err := a.EpisodeInventory.refreshEpoch(key)
	if err != nil {
		return false, boundedFailureClass(episodeInventoryFailureStore)
	}
	// One bounded ancestor read proves which library this generation belongs to.
	// Its failure never blocks the publish: the generation is stored unverified and
	// the count side answers unknown instead of guessing "not hidden".
	libraryIDs, libraryVerified := a.resolveSeriesLibraryAncestry(ctx, inst.Client, inst.OriginalID)
	if _, err := a.publishEpisodeInventory(episodeInventoryPublish{
		Key:             key,
		RefreshEpoch:    epoch,
		Entries:         entries,
		LibraryIDs:      libraryIDs,
		LibraryVerified: libraryVerified,
		Now:             a.EpisodeInventory.clock(),
	}); err != nil {
		class := episodeInventoryFailureStore
		if errors.Is(err, errEpisodeInventoryCapExceeded) {
			class = episodeInventoryFailureBudget
		}
		_ = a.recordInventoryFailure(key, class, a.EpisodeInventory.clock())
		return false, class
	}
	return true, ""
}

// refreshEpoch reports the epoch a refresh task must present to publish. An absent
// source starts at epoch zero.
func (s *episodeInventoryStore) refreshEpoch(key episodeInventoryKey) (int64, error) {
	if s == nil || s.db == nil {
		return 0, errEpisodeInventoryUnavailable
	}
	head, found, err := s.head(key)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, nil
	}
	return head.RefreshEpoch, nil
}

// ————— the bounded refresh queue (design 6.3) ————————————————

const (
	episodeInventoryRefreshConcurrency = 2
	episodeInventoryRefreshQueueLimit  = 64
	episodeInventoryRefreshRequestCap  = 100
	episodeInventoryRefreshPageSize    = 200
	episodeInventoryRefreshTimeoutCap  = 15 * time.Second
)

// episodeInventoryRefreshTask is one physical series refresh. Identical
// (server, series, view) keys merge, so several users rendering the same page
// share one upstream scan.
//
// The requesting user set is owned by the task and guarded by mu: enqueue merges
// under the queue lock and a refresh takes an immutable snapshot before it leaves
// the lock, so no goroutine ever iterates a set another one is mutating and no
// user store is queried while the queue lock is held (design 6.3).
type episodeInventoryRefreshTask struct {
	key   episodeInventoryKey
	mu    sync.Mutex
	users map[string]struct{}
}

// addUser merges one requesting user into the task. It only touches memory, so the
// caller may hold the queue lock while calling it.
func (t *episodeInventoryRefreshTask) addUser(userID string) {
	if t == nil || userID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.users == nil {
		t.users = map[string]struct{}{}
	}
	t.users[userID] = struct{}{}
}

// userSnapshot returns an immutable, deterministic copy of the requesting users.
// A refresh takes it once and then performs every authorization query outside the
// lock; the copy is never written again.
func (t *episodeInventoryRefreshTask) userSnapshot() []string {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	users := make([]string, 0, len(t.users))
	for userID := range t.users {
		users = append(users, userID)
	}
	sort.Strings(users)
	return users
}

// episodeInventoryRefresher owns the refresh queue and its goroutines. It lives on
// the App, never survives App.Close, and never triggers a login or a reconnect:
// it only uses a client that is already online.
type episodeInventoryRefresher struct {
	app    *App
	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	pending    []*episodeInventoryRefreshTask
	byKey      map[string]*episodeInventoryRefreshTask
	running    int
	maxQueued  int
	maxRunning int
	closed     bool
	wg         sync.WaitGroup
	now        func() time.Time
}

func newEpisodeInventoryRefresher(app *App) *episodeInventoryRefresher {
	ctx, cancel := context.WithCancel(context.Background())
	return &episodeInventoryRefresher{
		app:       app,
		ctx:       ctx,
		cancel:    cancel,
		byKey:     map[string]*episodeInventoryRefreshTask{},
		maxQueued: app.limits().queue, maxRunning: app.limits().refreshers,
		now: time.Now,
	}
}

// enqueue asks for one source refresh without blocking the response. It reports
// whether the request was accepted; a full queue keeps the caller on unknown and
// never grows (design 6.3).
func (r *episodeInventoryRefresher) enqueue(userID string, key episodeInventoryKey) bool {
	if r == nil || !key.valid() {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	if running, ok := r.byKey[key.String()]; ok {
		// A merged request only touches the task's own memory, never a database or
		// an upstream, while the queue lock is held.
		running.addUser(userID)
		return true
	}
	if len(r.pending) >= r.maxQueued {
		return false
	}
	task := &episodeInventoryRefreshTask{key: key}
	task.addUser(userID)
	r.pending = append(r.pending, task)
	r.byKey[key.String()] = task
	r.startLocked()
	return true
}

// startLocked launches queued tasks up to the concurrency limit. The caller holds
// r.mu.
func (r *episodeInventoryRefresher) startLocked() {
	maxRunning := r.maxRunning
	if maxRunning <= 0 {
		maxRunning = episodeInventoryRefreshConcurrency
	}
	for !r.closed && r.running < maxRunning && len(r.pending) > 0 {
		task := r.pending[0]
		r.pending = r.pending[1:]
		r.running++
		r.wg.Add(1)
		go func(task *episodeInventoryRefreshTask) {
			defer r.wg.Done()
			defer func() {
				r.mu.Lock()
				r.running--
				delete(r.byKey, task.key.String())
				r.startLocked()
				r.mu.Unlock()
			}()
			r.run(task)
		}(task)
	}
}

// close cancels the in-flight tasks and waits for them. App.Close calls it before
// the SQLite handle is closed, so a refresh can never write into a closed database.
func (r *episodeInventoryRefresher) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.pending = nil
	r.byKey = map[string]*episodeInventoryRefreshTask{}
	r.mu.Unlock()
	r.cancel()
	r.wg.Wait()
}

func (r *episodeInventoryRefresher) clock() time.Time {
	if r == nil || r.now == nil {
		return time.Now()
	}
	return r.now()
}

// run executes one refresh under every bound of design 6.3: existing online client
// only, live local-user grant, unchanged content view, request/episode/time budget.
func (r *episodeInventoryRefresher) run(task *episodeInventoryRefreshTask) {
	app := r.app
	if app == nil || app.EpisodeInventory == nil || task == nil {
		return
	}
	store := app.EpisodeInventory
	key := task.key
	ctx := r.ctx
	if ctx == nil || ctx.Err() != nil {
		return
	}
	if store.retryBlocked(key, r.clock()) {
		return
	}
	// The local user who asked must still be allowed to read this source. The
	// snapshot is taken under the task lock; the user store is queried outside it.
	if !app.anyAllowedLocalUser(task.userSnapshot(), key.ServerID) {
		return
	}
	client := app.upstreamClientFor(key.ServerID)
	if client == nil || !client.IsOnline() {
		_ = app.recordInventoryFailure(key, episodeInventoryFailureOffline, r.clock())
		return
	}
	viewHash, err := episodeInventoryViewHash(client)
	if err != nil || viewHash != key.ViewHash {
		_ = app.recordInventoryFailure(key, episodeInventoryFailureView, r.clock())
		return
	}
	epoch, err := store.refreshEpoch(key)
	if err != nil {
		return
	}
	scanCtx, cancel := context.WithTimeout(ctx, app.episodeInventoryRefreshTimeout())
	rows, class, scanErr := app.scanPhysicalSeriesEpisodes(scanCtx, client, key.SeriesOriginalID)
	cancel()
	if current, hashErr := episodeInventoryViewHash(client); hashErr != nil || current != key.ViewHash {
		_ = app.recordInventoryFailure(key, episodeInventoryFailureView, r.clock())
		return
	}
	if scanErr != nil {
		_ = app.recordInventoryFailure(key, class, r.clock())
		return
	}
	entries, buildErr := app.buildEpisodeInventoryEntries(key.ServerID, key.SeriesOriginalID, rows)
	if buildErr != nil {
		_ = app.recordInventoryFailure(key, episodeInventoryBuildFailure(buildErr), r.clock())
		return
	}
	// One bounded ancestor read proves the library attribution of this generation.
	// Its failure never blocks the publish: the generation is stored unverified and
	// the count side answers unknown instead of guessing "not hidden".
	libraryIDs, libraryVerified := app.resolveSeriesLibraryAncestry(ctx, client, key.SeriesOriginalID)
	if _, publishErr := app.publishEpisodeInventory(episodeInventoryPublish{
		Key:             key,
		RefreshEpoch:    epoch,
		Entries:         entries,
		LibraryIDs:      libraryIDs,
		LibraryVerified: libraryVerified,
		Now:             r.clock(),
	}); publishErr != nil {
		if errors.Is(publishErr, errEpisodeInventoryEpochChanged) {
			return
		}
		class := episodeInventoryFailureStore
		if errors.Is(publishErr, errEpisodeInventoryCapExceeded) {
			class = episodeInventoryFailureBudget
		}
		_ = app.recordInventoryFailure(key, class, r.clock())
	}
}

// runningCount reports how many refresh tasks are in flight. Tests use it to prove
// that Close waited; the request path never needs it.
func (r *episodeInventoryRefresher) runningCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

// upstreamClientFor returns the configured client of one server, or nil.
func (a *App) upstreamClientFor(serverID string) *UpstreamClient {
	if a == nil || a.Upstream == nil || serverID == "" {
		return nil
	}
	return a.Upstream.ClientByID(serverID)
}

// localUserMayReadServer re-validates the grant of a local account before a queued
// refresh uses an upstream on its behalf.
func (a *App) localUserMayReadServer(userID, serverID string) bool {
	if a == nil || a.UserStore == nil || userID == "" || serverID == "" {
		return false
	}
	user := a.UserStore.Get(userID)
	if user == nil || !user.Enabled {
		return false
	}
	if user.AllowedServers == nil {
		return true
	}
	return containsString(user.AllowedServers, serverID)
}

// anyAllowedLocalUser reports whether at least one of the users that asked for this
// refresh may still read the source. The caller passes an immutable snapshot
// (task.userSnapshot()), so the user store is queried without holding any queue or
// task lock.
func (a *App) anyAllowedLocalUser(users []string, serverID string) bool {
	for _, userID := range users {
		if a.localUserMayReadServer(userID, serverID) {
			return true
		}
	}
	return false
}

// episodeInventoryRefreshTimeout is min(configured global timeout, 15s).
func (a *App) episodeInventoryRefreshTimeout() time.Duration {
	timeout := episodeInventoryRefreshTimeoutCap
	if a != nil && a.ConfigStore != nil {
		configured := time.Duration(a.ConfigStore.Snapshot().Timeouts.Global) * time.Millisecond
		if configured > 0 && configured < timeout {
			timeout = configured
		}
	}
	return timeout
}

// enqueueEpisodeInventoryRefresh is the overlay's trigger: a container whose
// inventory is missing or stale asks for a background refresh and answers unknown
// in the meantime.
func (a *App) enqueueEpisodeInventoryRefresh(userID string, key episodeInventoryKey) {
	if a == nil || a.episodeRefresher == nil || a.EpisodeInventory == nil {
		return
	}
	if a.EpisodeInventory.retryBlocked(key, a.EpisodeInventory.clock()) {
		return
	}
	a.episodeRefresher.enqueue(userID, key)
}

// scanPhysicalSeriesEpisodes reads every page of one physical series' episode list
// under the refresh budgets: at most 100 upstream requests and 50000 accepted
// episodes. It stops on an upstream end signal only through an empty error; a
// paging ambiguity, a budget stop or a cancelled context is a failure.
func (a *App) scanPhysicalSeriesEpisodes(ctx context.Context, client *UpstreamClient, seriesOriginalID string) ([]map[string]any, string, error) {
	if client == nil || seriesOriginalID == "" {
		return nil, episodeInventoryFailureOffline, errEpisodeInventorySourceOffline
	}
	if ctx == nil {
		ctx = context.Background()
	}
	items := make([]map[string]any, 0, episodeInventoryRefreshPageSize)
	seen := map[string]struct{}{}
	offset := 0
	for request := 0; request < episodeInventoryRefreshRequestCap; request++ {
		if err := ctx.Err(); err != nil {
			return items, episodeInventoryFailureTimeout, err
		}
		query := url.Values{}
		setQueryValue(query, "UserId", client.clientUserID())
		setQueryValue(query, "Limit", strconv.Itoa(episodeInventoryRefreshPageSize))
		setQueryValue(query, "StartIndex", strconv.Itoa(offset))
		setQueryValue(query, "EnableTotalRecordCount", "true")
		payload, err := client.RequestJSON(ctx, nil, a.Identity, http.MethodGet, "/Shows/"+url.PathEscape(seriesOriginalID)+"/Episodes", query, nil)
		if err != nil {
			if ctx.Err() != nil {
				return items, episodeInventoryFailureTimeout, err
			}
			return items, episodeInventoryFailureUpstream, err
		}
		batch := asItems(payload)
		if len(batch) == 0 {
			if block, ok := payload.(map[string]any); ok {
				if reported, ok := numericInt(block["TotalRecordCount"]); ok && offset < reported {
					return items, episodeInventoryFailurePagination, fmt.Errorf("upstream episode page is incomplete")
				}
			}
			return items, "", nil
		}
		added := 0
		for _, item := range batch {
			id, _ := item["Id"].(string)
			if strings.TrimSpace(id) == "" {
				return items, episodeInventoryFailureInvalid, fmt.Errorf("upstream episode has no id")
			}
			if _, duplicate := seen[id]; duplicate {
				continue
			}
			seen[id] = struct{}{}
			items = append(items, item)
			added++
			if len(items) > episodeInventoryMaxEpisodes {
				return items, episodeInventoryFailureBudget, fmt.Errorf("episode budget exhausted")
			}
		}
		offset += len(batch)
		if block, ok := payload.(map[string]any); ok {
			if reported, ok := numericInt(block["TotalRecordCount"]); ok && offset >= reported {
				return items, "", nil
			}
		}
		if added == 0 {
			return items, episodeInventoryFailurePagination, fmt.Errorf("upstream episode pagination did not advance")
		}
	}
	return items, episodeInventoryFailureBudget, fmt.Errorf("episode request budget exhausted")
}
