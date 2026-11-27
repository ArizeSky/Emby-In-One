package backend

// HideFromResume tests (design E.2). The routes are exercised through the real
// Handler with synthetic upstreams; the store-level cases cover alias growth,
// primary-copy promotion, restart durability and the revision clock.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func hideFromResumeTarget(userID, itemID string, hide bool) string {
	return "/Users/" + url.PathEscape(userID) + "/Items/" + url.PathEscape(itemID) +
		"/HideFromResume?Hide=" + strconv.FormatBool(hide)
}

func postHideFromResume(t *testing.T, handler http.Handler, userID, itemID string, hide bool, token string) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequest(t, handler, http.MethodPost, hideFromResumeTarget(userID, itemID, hide), nil, token)
}

// seedResumeProgress records one in-progress item and pins its last-played stamp
// so a test controls the resume ordering deterministically.
func seedResumeProgress(t *testing.T, app *App, userID string, row WatchProgress, lastPlayed int64) {
	t.Helper()
	row.ProxyUserID = userID
	row.RuntimeTicks = 10000000
	if row.PositionTicks <= 0 {
		row.PositionTicks = 1000
	}
	if err := app.WatchStore.RecordProgress(&row); err != nil {
		t.Fatalf("RecordProgress(%s): %v", row.VirtualItemID, err)
	}
	if err := app.IDStore.DB().execParams(
		"UPDATE user_watch_progress SET last_played = ? WHERE proxy_user_id = ? AND virtual_item_id = ?",
		lastPlayed, userID, row.VirtualItemID,
	); err != nil {
		t.Fatalf("pin last_played: %v", err)
	}
}

func resumeNames(t *testing.T, handler http.Handler, userID, token string) []string {
	t.Helper()
	rr := doJSONRequest(t, handler, http.MethodGet, "/Users/"+url.PathEscape(userID)+"/Items/Resume?Limit=20", nil, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("resume list status = %d, body=%s", rr.Code, rr.Body.String())
	}
	return itemNames(t, rr.Body.Bytes())
}

func hideResponseFlag(t *testing.T, body []byte) bool {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode hide response: %v body=%s", err, body)
	}
	value, ok := payload["HideFromResume"].(bool)
	if !ok {
		t.Fatalf("hide response carries no HideFromResume decision: %s", body)
	}
	return value
}

// TestHideFromResumeTwoUsersAndPlaybackState covers the per-user isolation and
// the "a hide is not a playback event" rule: one user's decision never affects
// another user, and it never rewrites progress/played state.
func TestHideFromResumeTwoUsersAndPlaybackState(t *testing.T) {
	upstream := newCompatUpstream("a", "user-a")
	upstream.rootItems = []map[string]any{compatMovie("movie-1", "Movie One")}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		userA, tokenA := compatCreateUser(t, app, handler, adminToken, "dora", nil)
		userB, tokenB := compatCreateUser(t, app, handler, adminToken, "evan", nil)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("movie-1", serverID)
		seedResumeProgress(t, app, userA.ID, WatchProgress{VirtualItemID: item, ServerID: serverID, OriginalItemID: "movie-1", ItemType: "Movie", Name: "Movie One"}, 1000)
		seedResumeProgress(t, app, userB.ID, WatchProgress{VirtualItemID: item, ServerID: serverID, OriginalItemID: "movie-1", ItemType: "Movie", Name: "Movie One"}, 1000)

		if names := resumeNames(t, handler, userA.ID, tokenA); !reflect.DeepEqual(names, []string{"Movie One"}) {
			t.Fatalf("resume before the hide = %v", names)
		}
		beforeRequests := len(upstream.itemRequests())

		rr := postHideFromResume(t, handler, userA.ID, item, true, tokenA)
		if rr.Code != http.StatusOK {
			t.Fatalf("hide status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if !hideResponseFlag(t, rr.Body.Bytes()) {
			t.Fatalf("hide response does not report the committed decision: %s", rr.Body.String())
		}
		if len(upstream.itemRequests()) != beforeRequests {
			t.Fatal("a local HideFromResume write reached the upstream")
		}

		if names := resumeNames(t, handler, userA.ID, tokenA); len(names) != 0 {
			t.Fatalf("hidden item still in the owner's resume list: %v", names)
		}
		if names := resumeNames(t, handler, userB.ID, tokenB); !reflect.DeepEqual(names, []string{"Movie One"}) {
			t.Fatalf("another user's resume list changed: %v", names)
		}
		progress := mustGetProgress(t, app.WatchStore, userA.ID, item)
		if progress == nil || progress.PositionTicks != 1000 || progress.Played {
			t.Fatalf("hide changed the playback state: %+v", progress)
		}
	})
}

// TestHideFromResumeSameSeriesKeepsOtherEpisodes proves a hidden episode is
// filtered before it can claim the series' resume slot: the same series' next
// legitimate episode still appears.
func TestHideFromResumeSameSeriesKeepsOtherEpisodes(t *testing.T) {
	upstream := newCompatUpstream("a", "user-a")
	upstream.rootItems = []map[string]any{
		{"Id": "ep-1", "Name": "Pilot", "Type": "Episode", "SeriesId": "series-1", "SeriesName": "Show", "ParentIndexNumber": float64(1), "IndexNumber": float64(1)},
		{"Id": "ep-2", "Name": "Second", "Type": "Episode", "SeriesId": "series-1", "SeriesName": "Show", "ParentIndexNumber": float64(1), "IndexNumber": float64(2)},
	}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		user, token := compatCreateUser(t, app, handler, adminToken, "faye", nil)
		serverID := app.Upstream.Clients()[0].ID
		episodeOne := app.IDStore.GetOrCreateVirtualID("ep-1", serverID)
		episodeTwo := app.IDStore.GetOrCreateVirtualID("ep-2", serverID)
		series := app.IDStore.GetOrCreateVirtualID("series-1", serverID)
		seedResumeProgress(t, app, user.ID, WatchProgress{
			VirtualItemID: episodeOne, ServerID: serverID, OriginalItemID: "ep-1", ItemType: "Episode",
			SeriesVirtualID: series, SeriesOriginalID: "series-1", SeriesName: "Show",
			ParentIndexNumber: 1, IndexNumber: 1, Name: "Pilot",
		}, 2000)
		seedResumeProgress(t, app, user.ID, WatchProgress{
			VirtualItemID: episodeTwo, ServerID: serverID, OriginalItemID: "ep-2", ItemType: "Episode",
			SeriesVirtualID: series, SeriesOriginalID: "series-1", SeriesName: "Show",
			ParentIndexNumber: 1, IndexNumber: 2, Name: "Second",
		}, 1000)

		if names := resumeNames(t, handler, user.ID, token); !reflect.DeepEqual(names, []string{"Pilot"}) {
			t.Fatalf("resume before the hide = %v, want the most recent episode only", names)
		}
		if rr := postHideFromResume(t, handler, user.ID, episodeOne, true, token); rr.Code != http.StatusOK {
			t.Fatalf("hide status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if names := resumeNames(t, handler, user.ID, token); !reflect.DeepEqual(names, []string{"Second"}) {
			t.Fatalf("hidden episode blocked the same series' next episode: %v", names)
		}
	})
}

// TestHideFromResumeAliasGrowthAndPrimaryPromotion covers the alias-family
// contract: a decision written on one copy applies to the whole family, an alias
// added later still resolves it, and removing the original server keeps the
// decision derivable from the surviving copy.
func TestHideFromResumeAliasGrowthAndPrimaryPromotion(t *testing.T) {
	store, err := NewIDStore(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewIDStore: %v", err)
	}
	defer store.Close()
	ws, err := NewWatchStore(store.DB(), nil)
	if err != nil {
		t.Fatalf("NewWatchStore: %v", err)
	}
	ws.SetAliasResolver(store.AliasVirtualIDs)

	primary := store.GetOrCreateVirtualID("movie-a", "srv-a")
	copyB := store.GetOrCreateVirtualID("movie-b", "srv-b")
	store.AssociateAdditionalInstance(primary, "movie-b", "srv-b")
	// The decision is written through one alias; the whole family must carry it.
	if err := ws.SetHideFromResume("user", primary, true); err != nil {
		t.Fatalf("SetHideFromResume: %v", err)
	}
	rows, err := ws.GetItemPreferences("user", store.AliasVirtualIDs(copyB))
	if err != nil {
		t.Fatalf("GetItemPreferences: %v", err)
	}
	if preference := mergeItemPreferences(store.AliasVirtualIDs(copyB), rows); !preference.known() || !preference.HideFromResume {
		t.Fatalf("alias family did not carry the hide decision: %+v", preference)
	}

	// An alias published after the write still resolves the decision through the
	// family it now shares.
	late := store.GetOrCreateVirtualID("movie-c", "srv-c")
	store.AssociateAdditionalInstance(primary, "movie-c", "srv-c")
	lateAliases := store.AliasVirtualIDs(late)
	lateRows, err := ws.GetItemPreferences("user", lateAliases)
	if err != nil {
		t.Fatalf("GetItemPreferences(late): %v", err)
	}
	if preference := mergeItemPreferences(lateAliases, lateRows); !preference.known() || !preference.HideFromResume {
		t.Fatalf("late alias did not resolve the family decision: aliases=%v preference=%+v", lateAliases, preference)
	}

	// Permanently removing the original server promotes the surviving copy under
	// the same virtual identity; the decision must survive that rehome.
	if err := store.RemoveByServerID("srv-a"); err != nil {
		t.Fatalf("RemoveByServerID: %v", err)
	}
	rows, err = ws.GetItemPreferences("user", store.AliasVirtualIDs(primary))
	if err != nil {
		t.Fatalf("GetItemPreferences after removal: %v", err)
	}
	if preference := mergeItemPreferences(store.AliasVirtualIDs(primary), rows); !preference.known() || !preference.HideFromResume {
		t.Fatalf("hide decision lost after the primary copy was removed: %v aliases=%v", preference, store.AliasVirtualIDs(primary))
	}

	// The newest decision wins across the family, and an explicit false is a
	// decision too (it keeps a revision instead of erasing the row).
	if err := ws.SetHideFromResume("user", copyB, false); err != nil {
		t.Fatalf("SetHideFromResume(false): %v", err)
	}
	rows, err = ws.GetItemPreferences("user", store.AliasVirtualIDs(primary))
	if err != nil {
		t.Fatalf("GetItemPreferences(second): %v", err)
	}
	preference := mergeItemPreferences(store.AliasVirtualIDs(primary), rows)
	if !preference.known() || preference.HideFromResume {
		t.Fatalf("explicit unhide did not win: %+v", preference)
	}
	if err := ws.SetHideFromResume("user", primary, true); err != nil {
		t.Fatalf("SetHideFromResume(again): %v", err)
	}
	rows, _ = ws.GetItemPreferences("user", []string{primary})
	if preference := mergeItemPreferences([]string{primary}, rows); !preference.known() || !preference.HideFromResume {
		t.Fatalf("re-hide after unhide lost the later revision: %+v", preference)
	}

	// A permanently removed identity with no surviving copy has no derivable
	// decision left; its orphaned rows follow the server-removal cleanup.
	orphan := store.GetOrCreateVirtualID("movie-orphan", "srv-orphan")
	if err := ws.SetHideFromResume("user", orphan, true); err != nil {
		t.Fatalf("SetHideFromResume(orphan): %v", err)
	}
	if err := store.RemoveByServerID("srv-orphan"); err != nil {
		t.Fatalf("RemoveByServerID(orphan): %v", err)
	}
	orphanRows, err := ws.GetItemPreferences("user", []string{orphan})
	if err != nil {
		t.Fatalf("GetItemPreferences(orphan): %v", err)
	}
	if len(orphanRows) != 0 {
		t.Fatalf("removed identity kept an orphaned preference row: %v", orphanRows)
	}
}

// TestHideFromResumePagingSkipsHiddenMembers keeps the page fill correct: a
// hidden candidate between two visible ones is skipped without shortening the
// page or claiming a different total.
func TestHideFromResumePagingSkipsHiddenMembers(t *testing.T) {
	upstream := newCompatUpstream("a", "user-a")
	upstream.rootItems = []map[string]any{
		compatMovie("m-1", "First"),
		compatMovie("m-2", "Second"),
		compatMovie("m-3", "Third"),
	}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		user, token := compatCreateUser(t, app, handler, adminToken, "gina", nil)
		serverID := app.Upstream.Clients()[0].ID
		first := app.IDStore.GetOrCreateVirtualID("m-1", serverID)
		second := app.IDStore.GetOrCreateVirtualID("m-2", serverID)
		third := app.IDStore.GetOrCreateVirtualID("m-3", serverID)
		seedResumeProgress(t, app, user.ID, WatchProgress{VirtualItemID: first, ServerID: serverID, OriginalItemID: "m-1", ItemType: "Movie", Name: "First"}, 3000)
		seedResumeProgress(t, app, user.ID, WatchProgress{VirtualItemID: second, ServerID: serverID, OriginalItemID: "m-2", ItemType: "Movie", Name: "Second"}, 2000)
		seedResumeProgress(t, app, user.ID, WatchProgress{VirtualItemID: third, ServerID: serverID, OriginalItemID: "m-3", ItemType: "Movie", Name: "Third"}, 1000)

		if rr := postHideFromResume(t, handler, user.ID, first, true, token); rr.Code != http.StatusOK {
			t.Fatalf("hide status = %d, body=%s", rr.Code, rr.Body.String())
		}
		rr := doJSONRequest(t, handler, http.MethodGet, "/Users/"+url.PathEscape(user.ID)+"/Items/Resume?Limit=2", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("resume page status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if names := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(names, []string{"Second", "Third"}) {
			t.Fatalf("resume page = %v, want the page filled past the hidden member", names)
		}
		if total := itemTotal(t, rr.Body.Bytes()); total != 2 {
			t.Fatalf("resume page total = %d, want the 2 visible candidates", total)
		}
		if rr.Header().Get("X-EIO-Results-Incomplete") != "" {
			t.Fatalf("a complete resume page was marked incomplete: %v", rr.Header())
		}
	})
}

// TestHideFromResumeWithoutProgressAndUnhide covers a hide with no progress row
// (the decision must be readable and reversible), and proves a real playback
// update keeps the original position while hidden and after unhide.
func TestHideFromResumeWithoutProgressAndUnhide(t *testing.T) {
	upstream := newCompatUpstream("a", "user-a")
	upstream.rootItems = []map[string]any{compatMovie("movie-1", "Movie One")}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		user, token := compatCreateUser(t, app, handler, adminToken, "hugo", nil)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("movie-1", serverID)

		rr := postHideFromResume(t, handler, user.ID, item, true, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("hide without progress status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if !hideResponseFlag(t, rr.Body.Bytes()) {
			t.Fatalf("hide without progress did not report the decision: %s", rr.Body.String())
		}
		if names := resumeNames(t, handler, user.ID, token); len(names) != 0 {
			t.Fatalf("hidden item without progress appeared in resume: %v", names)
		}

		// A normal playback update while hidden must keep the real position.
		if err := app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID: user.ID, VirtualItemID: item, ServerID: serverID, OriginalItemID: "movie-1",
			ItemType: "Movie", Name: "Movie One", PositionTicks: 5000, RuntimeTicks: 10000000,
		}); err != nil {
			t.Fatalf("RecordProgress: %v", err)
		}
		record, err := app.localUserState(user.ID, privacyItem{virtualID: item, aliases: app.privacyAliases(item)})
		if err != nil || record == nil || record.PositionTicks != 5000 || !record.HideFromResume {
			t.Fatalf("state while hidden = %+v err=%v", record, err)
		}
		if names := resumeNames(t, handler, user.ID, token); len(names) != 0 {
			t.Fatalf("hidden item with progress appeared in resume: %v", names)
		}

		unhide := postHideFromResume(t, handler, user.ID, item, false, token)
		if unhide.Code != http.StatusOK {
			t.Fatalf("unhide status = %d, body=%s", unhide.Code, unhide.Body.String())
		}
		if hideResponseFlag(t, unhide.Body.Bytes()) {
			t.Fatalf("unhide response still reports hidden: %s", unhide.Body.String())
		}
		list := doJSONRequest(t, handler, http.MethodGet, "/Users/"+url.PathEscape(user.ID)+"/Items/Resume?Limit=20", nil, token)
		if list.Code != http.StatusOK {
			t.Fatalf("resume after unhide status = %d, body=%s", list.Code, list.Body.String())
		}
		if names := itemNames(t, list.Body.Bytes()); !reflect.DeepEqual(names, []string{"Movie One"}) {
			t.Fatalf("resume after unhide = %v", names)
		}
		if position, ok := numericInt64(itemUserDataOf(t, list.Body.Bytes(), "Movie One")["PlaybackPositionTicks"]); !ok || position != 5000 {
			t.Fatalf("resume after unhide lost the real position: %v", itemUserDataOf(t, list.Body.Bytes(), "Movie One"))
		}
	})
}

// TestHideFromResumeRestartDurability proves the decision and its revision are
// durable across a restart of the shared database handle.
func TestHideFromResumeRestartDurability(t *testing.T) {
	dir := t.TempDir()
	store, err := NewIDStore(dir, nil)
	if err != nil {
		t.Fatalf("NewIDStore: %v", err)
	}
	item := store.GetOrCreateVirtualID("movie-a", "srv-a")
	ws, err := NewWatchStore(store.DB(), nil)
	if err != nil {
		t.Fatalf("NewWatchStore: %v", err)
	}
	if err := ws.SetHideFromResume("user", item, true); err != nil {
		t.Fatalf("SetHideFromResume: %v", err)
	}
	before, err := ws.watchStateClockRevision()
	if err != nil {
		t.Fatalf("watchStateClockRevision: %v", err)
	}
	store.Close()

	reopened, err := NewIDStore(dir, nil)
	if err != nil {
		t.Fatalf("reopen NewIDStore: %v", err)
	}
	defer reopened.Close()
	ws2, err := NewWatchStore(reopened.DB(), nil)
	if err != nil {
		t.Fatalf("reopen NewWatchStore: %v", err)
	}
	rows, err := ws2.GetItemPreferences("user", []string{item})
	if err != nil {
		t.Fatalf("GetItemPreferences after restart: %v", err)
	}
	preference := mergeItemPreferences([]string{item}, rows)
	if !preference.known() || !preference.HideFromResume {
		t.Fatalf("hide decision lost across restart: %+v", preference)
	}
	if preference.HideRevision < before {
		t.Fatalf("revision went backwards across restart: %d < %d", preference.HideRevision, before)
	}
	// An unrelated user must not resolve the decision.
	other, err := ws2.GetItemPreferences("another-user", []string{item})
	if err != nil || len(other) != 0 {
		t.Fatalf("cross-user preference read = %v err=%v", other, err)
	}
	// Deleting the local account removes the decision with the rest of its state.
	if err := ws2.DeleteUser("user"); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	afterDelete, err := ws2.GetItemPreferences("user", []string{item})
	if err != nil || len(afterDelete) != 0 {
		t.Fatalf("preference survived the user deletion: %v err=%v", afterDelete, err)
	}
}

// TestHideFromResumeDatabaseFailure proves a failed local write is reported as a
// retryable failure and leaves neither a decision nor a revision behind.
func TestHideFromResumeDatabaseFailure(t *testing.T) {
	upstream := newCompatUpstream("a", "user-a")
	upstream.rootItems = []map[string]any{compatMovie("movie-1", "Movie One")}
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		user, token := compatCreateUser(t, app, handler, adminToken, "ivy", nil)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("movie-1", serverID)
		if err := app.IDStore.DB().exec(`CREATE TRIGGER reject_item_preference BEFORE INSERT ON user_item_preferences BEGIN SELECT RAISE(ABORT, 'forced preference write failure'); END;`); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
		beforeRevision, err := app.WatchStore.watchStateClockRevision()
		if err != nil {
			t.Fatalf("watchStateClockRevision: %v", err)
		}
		rr := postHideFromResume(t, handler, user.ID, item, true, token)
		if rr.Code != http.StatusBadGateway {
			t.Fatalf("failed hide status = %d, want 502; body=%s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "watch-item-preference-write-failed") {
			t.Fatalf("failed hide body = %s", rr.Body.String())
		}
		rows, err := app.WatchStore.GetItemPreferences(user.ID, []string{item})
		if err != nil || len(rows) != 0 {
			t.Fatalf("failed write left a preference row: %v err=%v", rows, err)
		}
		afterRevision, err := app.WatchStore.watchStateClockRevision()
		if err != nil {
			t.Fatalf("watchStateClockRevision(after): %v", err)
		}
		if afterRevision != beforeRevision {
			t.Fatalf("failed write consumed a revision: %d -> %d", beforeRevision, afterRevision)
		}
	})
}

// TestHideFromResumeInputValidation covers the strict-boolean contract: a
// missing value, a non-boolean value and contradictory carriers are 400.
func TestHideFromResumeInputValidation(t *testing.T) {
	upstream := newCompatUpstream("a", "user-a")
	server := upstream.start(t)
	withTempAppConfig(t, compatAppConfig("Compat Server", 15000, server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		user, token := compatCreateUser(t, app, handler, adminToken, "jack", nil)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("movie-1", serverID)
		base := "/Users/" + url.PathEscape(user.ID) + "/Items/" + url.PathEscape(item) + "/HideFromResume"

		for _, target := range []string{
			base,
			base + "?Hide=maybe",
			base + "?Hide=true&Hide=false",
		} {
			if rr := doJSONRequest(t, handler, http.MethodPost, target, nil, token); rr.Code != http.StatusBadRequest {
				t.Fatalf("target %q status = %d, want 400; body=%s", target, rr.Code, rr.Body.String())
			}
		}
		// A JSON body carrier is accepted, and a body/query conflict is a 400.
		bodyAccept := doJSONRequest(t, handler, http.MethodPost, base, map[string]any{"Hide": true}, token)
		if bodyAccept.Code != http.StatusOK || !hideResponseFlag(t, bodyAccept.Body.Bytes()) {
			t.Fatalf("body Hide=true status=%d body=%s", bodyAccept.Code, bodyAccept.Body.String())
		}
		conflict := doJSONRequest(t, handler, http.MethodPost, base+"?Hide=false", map[string]any{"Hide": true}, token)
		if conflict.Code != http.StatusBadRequest {
			t.Fatalf("conflicting Hide carriers status = %d, want 400; body=%s", conflict.Code, conflict.Body.String())
		}
		if rr := doJSONRequest(t, handler, http.MethodPost, base, map[string]any{"Hide": "true"}, token); rr.Code != http.StatusBadRequest {
			t.Fatalf("string Hide status = %d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})
}
