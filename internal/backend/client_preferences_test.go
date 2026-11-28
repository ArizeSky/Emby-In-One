package backend

// Handler and persistence regressions for the client preference routes
// (execution package A steps 2 and 3): DisplayPreferences and UserSettings are
// answered from the local account/client context, validated strictly, scoped per
// user and per client, pruned against hidden libraries, never forwarded upstream,
// and read back unchanged after a restart — including a database written before
// the preference table existed.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// startClientPreferencesApp starts one App in a caller-owned data directory so a
// test can close it and start another App against the same files.
func startClientPreferencesApp(t *testing.T, dir, config string) (*App, http.Handler) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(config), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir data dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	app, err := NewApp()
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	return app, app.Handler()
}

// compatPostRaw sends a request with an explicit Content-Type, for the payload
// type contract.
func compatPostRaw(t *testing.T, handler http.Handler, target, contentType, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("X-Emby-Token", token)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func TestClientPreferencesRouteAndScope(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		before := f.upstreamHits()
		displayTarget := "/DisplayPreferences/usersettings?Client=emby&UserId=" + f.user.ID
		userSettingsTarget := "/UserSettings/" + f.user.ID

		// DisplayPreferences default is an object with a dictionary
		// CustomPrefs, served private/no-store.
		rr := doClientCompatRequest(t, f.handler, http.MethodGet, displayTarget, f.userToken, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("DisplayPreferences GET status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if cache := rr.Header().Get("Cache-Control"); !strings.Contains(cache, "no-store") || !strings.Contains(cache, "private") {
			t.Fatalf("DisplayPreferences Cache-Control = %q, want private, no-store", cache)
		}
		payload := compatDecode(t, rr.Body.Bytes())
		if payload["Id"] != "usersettings" || payload["Client"] != "emby" {
			t.Fatalf("DisplayPreferences identity = %#v", payload)
		}
		if _, ok := payload["CustomPrefs"].(map[string]any); !ok {
			t.Fatalf("DisplayPreferences CustomPrefs default = %#v, want object", payload["CustomPrefs"])
		}

		// A UserId that is another local account is a self-contradictory
		// restatement of the authenticated identity.
		crossQuery := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/DisplayPreferences/usersettings?Client=emby&UserId="+f.other.ID, f.userToken, nil)
		if crossQuery.Code != http.StatusBadRequest {
			t.Fatalf("DisplayPreferences cross-user UserId status = %d, want 400", crossQuery.Code)
		}
		// A user path that names another account is someone else's resource.
		crossPath := doClientCompatRequest(t, f.handler, http.MethodGet, "/UserSettings/"+f.other.ID, f.userToken, nil)
		if crossPath.Code != http.StatusForbidden {
			t.Fatalf("UserSettings cross-user path status = %d, want 403", crossPath.Code)
		}

		// UserSettings default is a dictionary: empty HomeSections array and
		// empty Screensaver/Playback objects.
		settingsRR := doClientCompatRequest(t, f.handler, http.MethodGet, userSettingsTarget, f.userToken, nil)
		if settingsRR.Code != http.StatusOK {
			t.Fatalf("UserSettings GET status = %d, body=%s", settingsRR.Code, settingsRR.Body.String())
		}
		settings := compatDecode(t, settingsRR.Body.Bytes())
		sections, ok := settings["HomeSections"].([]any)
		if !ok || len(sections) != 0 {
			t.Fatalf("UserSettings HomeSections default = %#v, want []", settings["HomeSections"])
		}
		if _, ok := settings["Screensaver"].(map[string]any); !ok {
			t.Fatalf("UserSettings Screensaver default = %#v, want object", settings["Screensaver"])
		}
		if _, ok := settings["Playback"].(map[string]any); !ok {
			t.Fatalf("UserSettings Playback default = %#v, want object", settings["Playback"])
		}

		// A virtual library target must resolve for this account; an unknown
		// item-like target is not a global name.
		libraryVirtual := f.app.IDStore.GetOrCreateVirtualID("lib-1", f.serverA)
		libraryTarget := "/DisplayPreferences/" + libraryVirtual + "?Client=emby&UserId=" + f.user.ID
		libraryRR := doClientCompatRequest(t, f.handler, http.MethodGet, libraryTarget, f.userToken, nil)
		if libraryRR.Code != http.StatusOK {
			t.Fatalf("library DisplayPreferences status = %d, body=%s", libraryRR.Code, libraryRR.Body.String())
		}
		unknownTarget := "/DisplayPreferences/" + strings.Repeat("0", 32) + "?Client=emby&UserId=" + f.user.ID
		unknownRR := doClientCompatRequest(t, f.handler, http.MethodGet, unknownTarget, f.userToken, nil)
		if unknownRR.Code != http.StatusNotFound {
			t.Fatalf("unknown DisplayPreferences target status = %d, want 404", unknownRR.Code)
		}
		// Hiding the library makes the same target invisible (not found, the
		// same answer a hidden library gives everywhere else).
		if err := f.app.HiddenLibraries.SetServerHidden(f.user.ID, f.serverA, []string{"lib-1"}); err != nil {
			t.Fatalf("hide library: %v", err)
		}
		hiddenRR := doClientCompatRequest(t, f.handler, http.MethodGet, libraryTarget, f.userToken, nil)
		if hiddenRR.Code != http.StatusNotFound {
			t.Fatalf("hidden library DisplayPreferences status = %d, want 404", hiddenRR.Code)
		}
		if err := f.app.HiddenLibraries.SetServerHidden(f.user.ID, f.serverA, nil); err != nil {
			t.Fatalf("clear hidden library: %v", err)
		}

		// Full write and read-back.
		fullWrite := map[string]any{
			"SortBy":            "DateCreated",
			"SortOrder":         "Descending",
			"ViewType":          "movies",
			"RememberIndexing":  true,
			"PrimaryImageWidth": 240,
			"CustomPrefs":       map[string]any{"layout": "grid"},
			"ClientSpecific":    "keep",
		}
		writeRR := doClientCompatRequest(t, f.handler, http.MethodPost, displayTarget, f.userToken, fullWrite)
		if writeRR.Code != http.StatusOK || writeRR.Body.Len() != 0 {
			t.Fatalf("DisplayPreferences POST status = %d body=%q, want empty 200", writeRR.Code, writeRR.Body.String())
		}
		readBack := compatDecode(t, doClientCompatRequest(t, f.handler, http.MethodGet, displayTarget, f.userToken, nil).Body.Bytes())
		if readBack["SortBy"] != "DateCreated" || readBack["SortOrder"] != "Descending" || readBack["ViewType"] != "movies" {
			t.Fatalf("DisplayPreferences read-back = %#v", readBack)
		}
		if readBack["RememberIndexing"] != true {
			t.Fatalf("DisplayPreferences RememberIndexing = %#v", readBack["RememberIndexing"])
		}
		if prefs, _ := readBack["CustomPrefs"].(map[string]any); prefs["layout"] != "grid" {
			t.Fatalf("DisplayPreferences CustomPrefs = %#v", readBack["CustomPrefs"])
		}
		if readBack["ClientSpecific"] != "keep" {
			t.Fatalf("bounded client-specific field was lost: %#v", readBack)
		}

		// Partial merge keeps sibling CustomPrefs entries.
		partialRR := doClientCompatRequest(t, f.handler, http.MethodPost, "/DisplayPreferences/usersettings/Partial?Client=emby&UserId="+f.user.ID, f.userToken,
			map[string]any{"CustomPrefs": map[string]any{"density": "compact"}, "SortBy": "SortName"})
		if partialRR.Code != http.StatusOK {
			t.Fatalf("DisplayPreferences partial status = %d, body=%s", partialRR.Code, partialRR.Body.String())
		}
		merged := compatDecode(t, doClientCompatRequest(t, f.handler, http.MethodGet, displayTarget, f.userToken, nil).Body.Bytes())
		mergedPrefs, _ := merged["CustomPrefs"].(map[string]any)
		if mergedPrefs["layout"] != "grid" || mergedPrefs["density"] != "compact" {
			t.Fatalf("partial CustomPrefs merge = %#v", mergedPrefs)
		}
		if merged["SortBy"] != "SortName" {
			t.Fatalf("partial SortBy = %#v", merged["SortBy"])
		}

		// The same user and target under another client name is a separate row.
		otherClient := compatDecode(t, doClientCompatRequest(t, f.handler, http.MethodGet,
			"/DisplayPreferences/usersettings?Client=other&UserId="+f.user.ID, f.userToken, nil).Body.Bytes())
		if otherClient["SortBy"] != nil {
			t.Fatalf("another client inherited SortBy: %#v", otherClient["SortBy"])
		}
		// Another user does not inherit the row either.
		otherUser := compatDecode(t, doClientCompatRequest(t, f.handler, http.MethodGet,
			"/DisplayPreferences/usersettings?Client=emby&UserId="+f.other.ID, f.otherToken, nil).Body.Bytes())
		if otherUser["SortBy"] != nil {
			t.Fatalf("another user inherited SortBy: %#v", otherUser["SortBy"])
		}

		// Validation: wrong enum, wrong nested type, wrong payload type.
		badEnum := doClientCompatRequest(t, f.handler, http.MethodPost, displayTarget, f.userToken,
			map[string]any{"SortOrder": "Sideways"})
		if badEnum.Code != http.StatusBadRequest {
			t.Fatalf("invalid SortOrder status = %d, want 400", badEnum.Code)
		}
		badPrefs := doClientCompatRequest(t, f.handler, http.MethodPost, displayTarget, f.userToken,
			map[string]any{"CustomPrefs": []any{"nope"}})
		if badPrefs.Code != http.StatusBadRequest {
			t.Fatalf("invalid CustomPrefs status = %d, want 400", badPrefs.Code)
		}
		unsupportedType := compatPostRaw(t, f.handler, displayTarget, "text/xml", "<prefs/>", f.userToken)
		if unsupportedType.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("unsupported Content-Type status = %d, want 415", unsupportedType.Code)
		}
		arrayToPatch := doClientCompatRequest(t, f.handler, http.MethodPost, displayTarget, f.userToken, []any{"nope"})
		if arrayToPatch.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("array full write status = %d, want 415", arrayToPatch.Code)
		}

		// UserSettings full write in the documented array form, with a layout
		// entry naming a visible library.
		homeSections := []any{
			"RecentlyAdded",
			map[string]any{"LibraryId": libraryVirtual, "Name": "custom-row"},
		}
		fullSettings := []map[string]any{
			{"Key": "HomeSections", "Value": homeSections},
			{"Key": "Screensaver", "Value": map[string]any{"Mode": "backdrop"}},
		}
		settingsWrite := doClientCompatRequest(t, f.handler, http.MethodPost, userSettingsTarget, f.userToken, fullSettings)
		if settingsWrite.Code != http.StatusOK {
			t.Fatalf("UserSettings full POST status = %d, body=%s", settingsWrite.Code, settingsWrite.Body.String())
		}
		saved := compatDecode(t, doClientCompatRequest(t, f.handler, http.MethodGet, userSettingsTarget, f.userToken, nil).Body.Bytes())
		if got, _ := saved["HomeSections"].([]any); len(got) != 2 {
			t.Fatalf("UserSettings HomeSections = %#v, want 2 entries", saved["HomeSections"])
		}
		if screensaver, _ := saved["Screensaver"].(map[string]any); screensaver["Mode"] != "backdrop" {
			t.Fatalf("UserSettings Screensaver = %#v", saved["Screensaver"])
		}

		// Partial write merges and leaves sibling fields intact.
		partialSettings := doClientCompatRequest(t, f.handler, http.MethodPost, userSettingsTarget+"/Partial", f.userToken,
			map[string]any{"Playback": map[string]any{"IntroSkip": true}})
		if partialSettings.Code != http.StatusOK {
			t.Fatalf("UserSettings partial status = %d, body=%s", partialSettings.Code, partialSettings.Body.String())
		}
		afterPartial := compatDecode(t, doClientCompatRequest(t, f.handler, http.MethodGet, userSettingsTarget, f.userToken, nil).Body.Bytes())
		if playback, _ := afterPartial["Playback"].(map[string]any); playback["IntroSkip"] != true {
			t.Fatalf("UserSettings partial Playback = %#v", afterPartial["Playback"])
		}
		if got, _ := afterPartial["HomeSections"].([]any); len(got) != 2 {
			t.Fatalf("partial UserSettings lost HomeSections: %#v", afterPartial["HomeSections"])
		}

		// Losing access to the library prunes the stored layout entry on read.
		if err := f.app.HiddenLibraries.SetServerHidden(f.user.ID, f.serverA, []string{"lib-1"}); err != nil {
			t.Fatalf("hide library: %v", err)
		}
		pruned := compatDecode(t, doClientCompatRequest(t, f.handler, http.MethodGet, userSettingsTarget, f.userToken, nil).Body.Bytes())
		if got, _ := pruned["HomeSections"].([]any); len(got) != 1 {
			t.Fatalf("hidden library reference was not pruned: %#v", pruned["HomeSections"])
		}
		if err := f.app.HiddenLibraries.SetServerHidden(f.user.ID, f.serverA, nil); err != nil {
			t.Fatalf("clear hidden library: %v", err)
		}

		// Storage unavailable: reads and writes both fail explicitly.
		savedStore := f.app.ClientPreferences
		f.app.ClientPreferences = nil
		unavailableRead := doClientCompatRequest(t, f.handler, http.MethodGet, displayTarget, f.userToken, nil)
		if unavailableRead.Code != http.StatusServiceUnavailable {
			t.Fatalf("unavailable store read status = %d, want 503", unavailableRead.Code)
		}
		unavailableWrite := doClientCompatRequest(t, f.handler, http.MethodPost, displayTarget, f.userToken,
			map[string]any{"SortBy": "SortName"})
		if unavailableWrite.Code != http.StatusServiceUnavailable {
			t.Fatalf("unavailable store write status = %d, want 503", unavailableWrite.Code)
		}
		f.app.ClientPreferences = savedStore

		// Account deletion removes the account's preference rows.
		if rr := doClientCompatRequest(t, f.handler, http.MethodPost,
			"/DisplayPreferences/emby?Client=emby&UserId="+f.other.ID, f.otherToken, map[string]any{"SortBy": "SortName"}); rr.Code != http.StatusOK {
			t.Fatalf("seed other user preferences status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if record, err := savedStore.Get(f.other.ID, clientPreferenceNamespaceDisplay, "emby", "emby"); err != nil || record == nil {
			t.Fatalf("other user's preference row missing before delete: record=%#v err=%v", record, err)
		}
		deleteRR := doAuthJSON(t, f.handler, http.MethodDelete, "/admin/api/users/"+f.other.ID, nil, f.adminToken)
		if deleteRR.Code != http.StatusOK {
			t.Fatalf("delete user status = %d, body=%s", deleteRR.Code, deleteRR.Body.String())
		}
		if record, err := savedStore.Get(f.other.ID, clientPreferenceNamespaceDisplay, "emby", "emby"); err != nil || record != nil {
			t.Fatalf("preference row survived account deletion: record=%#v err=%v", record, err)
		}

		// None of the preference traffic reached an upstream.
		if hits := f.upstreamHits(); hits != before {
			t.Fatalf("preference handlers caused %d upstream request(s), want 0", hits-before)
		}
	})
}

func TestClientPreferencesPatchAndRestart(t *testing.T) {
	upstream := newCompatClientUpstream("Prefs", "prefs-user")
	server := upstream.start(t)
	config := compatAppConfig("prefs-restart", 5000, server.URL)
	dir := t.TempDir()

	app, handler := startClientPreferencesApp(t, dir, config)
	adminToken := loginToken(t, handler, "secret")
	user, userToken := compatCreateUser(t, app, handler, adminToken, "prefs-restart-user", nil)
	displayTarget := "/DisplayPreferences/usersettings?Client=emby&UserId=" + user.ID
	settingsTarget := "/UserSettings/" + user.ID

	if rr := doClientCompatRequest(t, handler, http.MethodPost, displayTarget, userToken,
		map[string]any{"SortBy": "DateCreated", "CustomPrefs": map[string]any{"layout": "grid"}}); rr.Code != http.StatusOK {
		t.Fatalf("seed DisplayPreferences status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if rr := doClientCompatRequest(t, handler, http.MethodPost, settingsTarget, userToken, map[string]any{
		"HomeSections": []any{"RecentlyAdded"},
		"Playback":     map[string]any{"IntroSkip": true},
	}); rr.Code != http.StatusOK {
		t.Fatalf("seed UserSettings status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if err := app.Close(); err != nil {
		t.Fatalf("close first app: %v", err)
	}

	// Simulate a database written before the preference table existed: startup
	// must add the table without disturbing the other stores.
	// NewApp 的默认数据目录是工作目录下的 data/，不是工作目录本身；模拟旧库时
	// 必须清掉真正的表，否则重启后读到的仍是旧行。
	db, err := openSQLite(filepath.Join(dir, "data", "mappings.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := db.exec(`DROP TABLE IF EXISTS client_preferences`); err != nil {
		t.Fatalf("drop preference table: %v", err)
	}
	if err := closeSQLite(db); err != nil {
		t.Fatalf("close database: %v", err)
	}

	app2, handler2 := startClientPreferencesApp(t, dir, config)
	if app2.ClientPreferences == nil {
		t.Fatalf("ClientPreferences store was not recreated on the old database")
	}
	// The dropped rows are gone, so the client sees valid defaults again.
	recreated := doClientCompatRequest(t, handler2, http.MethodGet, displayTarget, userToken, nil)
	if recreated.Code != http.StatusOK {
		t.Fatalf("old-database DisplayPreferences GET status = %d, body=%s", recreated.Code, recreated.Body.String())
	}
	if payload := compatDecode(t, recreated.Body.Bytes()); payload["SortBy"] != nil {
		t.Fatalf("old-database read returned a value that should be gone: %#v", payload)
	}
	// Save again on the recreated table (full display setting, partial display
	// preference, partial user settings).
	if rr := doClientCompatRequest(t, handler2, http.MethodPost, displayTarget, userToken,
		map[string]any{"SortBy": "DateCreated"}); rr.Code != http.StatusOK {
		t.Fatalf("rewrite DisplayPreferences status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if rr := doClientCompatRequest(t, handler2, http.MethodPost, "/DisplayPreferences/usersettings/Partial?Client=emby&UserId="+user.ID, userToken,
		map[string]any{"CustomPrefs": map[string]any{"layout": "list"}}); rr.Code != http.StatusOK {
		t.Fatalf("partial DisplayPreferences status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if rr := doClientCompatRequest(t, handler2, http.MethodPost, settingsTarget+"/Partial", userToken,
		map[string]any{"Playback": map[string]any{"IntroSkip": true, "AutoPlay": true}}); rr.Code != http.StatusOK {
		t.Fatalf("partial UserSettings status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if err := app2.Close(); err != nil {
		t.Fatalf("close second app: %v", err)
	}

	// A second restart reads the committed values back; the revision advanced
	// for every write of the same key on the recreated table (full write then
	// partial write = revision 2).
	app3, handler3 := startClientPreferencesApp(t, dir, config)
	defer func() { _ = app3.Close() }()
	readBack := compatDecode(t, doClientCompatRequest(t, handler3, http.MethodGet, displayTarget, userToken, nil).Body.Bytes())
	if readBack["SortBy"] != "DateCreated" {
		t.Fatalf("restart read SortBy = %#v", readBack["SortBy"])
	}
	prefs, _ := readBack["CustomPrefs"].(map[string]any)
	if prefs["layout"] != "list" {
		t.Fatalf("restart read CustomPrefs = %#v", prefs)
	}
	settings := compatDecode(t, doClientCompatRequest(t, handler3, http.MethodGet, settingsTarget, userToken, nil).Body.Bytes())
	playback, _ := settings["Playback"].(map[string]any)
	if playback["IntroSkip"] != true || playback["AutoPlay"] != true {
		t.Fatalf("restart read Playback = %#v", settings["Playback"])
	}
	record, err := app3.ClientPreferences.Get(user.ID, clientPreferenceNamespaceDisplay, "usersettings", "emby")
	if err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if record == nil || record.Revision < 2 {
		t.Fatalf("stored revision = %#v, want at least 2", record)
	}
	storedPayload := compatDecode(t, record.JSON)
	if prefs, _ := storedPayload["CustomPrefs"].(map[string]any); prefs["layout"] != "list" {
		t.Fatalf("stored JSON lost the partial merge: %s", readBackBody(record.JSON))
	}
}

// readBackBody exposes stored JSON as text for a failure message.
func readBackBody(raw []byte) string { return string(raw) }

// TestClientPreferencesSurviveOfflineUpstream proves preference reads and
// writes are local state: taking every upstream down must not turn a stored
// layout into an error or a default.
func TestClientPreferencesSurviveOfflineUpstream(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		displayTarget := "/DisplayPreferences/usersettings?Client=emby&UserId=" + f.user.ID
		settingsTarget := "/UserSettings/" + f.user.ID
		if rr := doClientCompatRequest(t, f.handler, http.MethodPost, displayTarget, f.userToken,
			map[string]any{"SortBy": "DateCreated", "CustomPrefs": map[string]any{"layout": "grid"}}); rr.Code != http.StatusOK {
			t.Fatalf("seed DisplayPreferences status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if rr := doClientCompatRequest(t, f.handler, http.MethodPost, settingsTarget, f.userToken,
			map[string]any{"Playback": map[string]any{"IntroSkip": true}}); rr.Code != http.StatusOK {
			t.Fatalf("seed UserSettings status = %d, body=%s", rr.Code, rr.Body.String())
		}

		// Both synthetic upstreams go away.
		f.upstreamA.server.Close()
		f.upstreamB.server.Close()

		display := doClientCompatRequest(t, f.handler, http.MethodGet, displayTarget, f.userToken, nil)
		if display.Code != http.StatusOK {
			t.Fatalf("offline DisplayPreferences status = %d, body=%s", display.Code, display.Body.String())
		}
		displayPayload := compatDecode(t, display.Body.Bytes())
		if displayPayload["SortBy"] != "DateCreated" {
			t.Fatalf("offline DisplayPreferences SortBy = %#v", displayPayload["SortBy"])
		}
		if prefs, _ := displayPayload["CustomPrefs"].(map[string]any); prefs["layout"] != "grid" {
			t.Fatalf("offline DisplayPreferences CustomPrefs = %#v", displayPayload["CustomPrefs"])
		}
		settings := doClientCompatRequest(t, f.handler, http.MethodGet, settingsTarget, f.userToken, nil)
		if settings.Code != http.StatusOK {
			t.Fatalf("offline UserSettings status = %d, body=%s", settings.Code, settings.Body.String())
		}
		settingsPayload := compatDecode(t, settings.Body.Bytes())
		if playback, _ := settingsPayload["Playback"].(map[string]any); playback["IntroSkip"] != true {
			t.Fatalf("offline UserSettings Playback = %#v", settingsPayload["Playback"])
		}
		// A key that was never written still answers the typed default.
		fresh := compatDecode(t, doClientCompatRequest(t, f.handler, http.MethodGet,
			"/DisplayPreferences/usersettings?Client=fresh&UserId="+f.user.ID, f.userToken, nil).Body.Bytes())
		if _, ok := fresh["CustomPrefs"].(map[string]any); !ok {
			t.Fatalf("offline fresh DisplayPreferences = %#v", fresh)
		}
	})
}

// TestClientPreferencesStorePersistence proves the store itself round-trips and
// replaces rows under one key, independent of the HTTP layer.
func TestClientPreferencesStorePersistence(t *testing.T) {
	withTempApp(t, func(app *App, handler http.Handler) {
		if app.ClientPreferences == nil {
			t.Fatalf("ClientPreferences store missing with a usable database")
		}
		store := app.ClientPreferences
		const (
			userID = "user-1"
			ns     = clientPreferenceNamespaceDisplay
			target = "emby"
			client = "emby"
		)
		if record, err := store.Get(userID, ns, target, client); err != nil || record != nil {
			t.Fatalf("empty store Get = (%#v, %v), want (nil, nil)", record, err)
		}
		first, err := store.Replace(userID, ns, target, client, []byte(`{"a":1}`))
		if err != nil {
			t.Fatalf("Replace: %v", err)
		}
		if first.Revision != 1 {
			t.Fatalf("first revision = %d, want 1", first.Revision)
		}
		second, err := store.Replace(userID, ns, target, client, []byte(`{"a":2}`))
		if err != nil {
			t.Fatalf("second Replace: %v", err)
		}
		if second.Revision != 2 {
			t.Fatalf("second revision = %d, want 2", second.Revision)
		}
		patched, err := store.Patch(userID, ns, target, client, func(old []byte, found bool) ([]byte, error) {
			if !found {
				t.Fatalf("Patch did not see the existing row")
			}
			var payload map[string]any
			if err := json.Unmarshal(old, &payload); err != nil {
				return nil, err
			}
			payload["b"] = 3
			return json.Marshal(payload)
		})
		if err != nil {
			t.Fatalf("Patch: %v", err)
		}
		if patched.Revision != 3 {
			t.Fatalf("patched revision = %d, want 3", patched.Revision)
		}
		stored, err := store.Get(userID, ns, target, client)
		if err != nil || stored == nil {
			t.Fatalf("Get after Patch = (%#v, %v)", stored, err)
		}
		payload := compatDecode(t, stored.JSON)
		if payload["a"] != float64(2) || payload["b"] != float64(3) {
			t.Fatalf("patched payload = %#v", payload)
		}
		if err := store.DeleteUser(userID); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		if record, err := store.Get(userID, ns, target, client); err != nil || record != nil {
			t.Fatalf("Get after DeleteUser = (%#v, %v)", record, err)
		}
	})
}

// TestClientPreferencesMergeOutsideWriteLock 固定“Partial 合并回调不得在 SQLite 写
// 事务内执行”的锁顺序修复：UserSettings 的 HomeSections 规范化会调用 IDStore，而
// IDStore 会先拿自己的 mutex、再写同一个 SQLite；回调若在写事务里执行就形成
// 「SQLite 写锁 → IDStore.mu」与「IDStore.mu → SQLite 写锁」的反序等待。这里在
// 回调内尝试立即获取同一连接的写锁：能拿到才说明回调运行在事务之外。旧实现会
// 一直等不到，用 goroutine + 超时报成断言而不是让整个测试挂住。
func TestClientPreferencesMergeOutsideWriteLock(t *testing.T) {
	withTempApp(t, func(app *App, _ http.Handler) {
		store := app.ClientPreferences
		if store == nil {
			t.Fatalf("ClientPreferences store missing with a usable database")
		}
		const (
			userID     = "lock-order-user"
			target     = clientPreferenceUserSettingsTarget
			clientName = clientPreferenceUserSettingsClient
		)
		if _, err := store.Replace(userID, clientPreferenceNamespaceUser, target, clientName,
			[]byte(`{"Playback":{"IntroSkip":true}}`)); err != nil {
			t.Fatalf("seed preference row: %v", err)
		}
		patched, err := store.Patch(userID, clientPreferenceNamespaceUser, target, clientName,
			func(old []byte, found bool) ([]byte, error) {
				if !found {
					return nil, fmt.Errorf("patch did not see the seeded row")
				}
				acquired := make(chan struct{})
				go func() {
					_ = store.db.withWriteLock(func() error { return nil })
					close(acquired)
				}()
				select {
				case <-acquired:
				case <-time.After(3 * time.Second):
					return nil, fmt.Errorf("merge callback ran while holding the SQLite write lock")
				}
				var payload map[string]any
				if err := json.Unmarshal(old, &payload); err != nil {
					return nil, err
				}
				payload["Playback"] = map[string]any{"IntroSkip": false}
				return json.Marshal(payload)
			})
		if err != nil {
			t.Fatalf("Patch: %v", err)
		}
		if patched.Revision != 2 {
			t.Fatalf("patched revision = %d, want 2", patched.Revision)
		}
		stored, err := store.Get(userID, clientPreferenceNamespaceUser, target, clientName)
		if err != nil || stored == nil {
			t.Fatalf("Get after Patch = (%#v, %v)", stored, err)
		}
		payload := compatDecode(t, stored.JSON)
		if playback, _ := payload["Playback"].(map[string]any); playback["IntroSkip"] != false {
			t.Fatalf("patched payload = %#v", payload)
		}
	})
}

// TestClientPreferencesPatchRetriesAndRerunsMerge 证明乐观并发实现的两点：写到一半
// 被另一笔 Replace 抢先时不会覆盖它，而是重新读最新行、重跑合并回调；因此同键并发
// Partial 的字段都能保留（旧实现把合并放在写事务里，甚至无法在回调期间完成另一笔写）。
func TestClientPreferencesPatchRetriesAndRerunsMerge(t *testing.T) {
	withTempApp(t, func(app *App, _ http.Handler) {
		store := app.ClientPreferences
		if store == nil {
			t.Fatalf("ClientPreferences store missing with a usable database")
		}
		const (
			userID     = "retry-user"
			target     = clientPreferenceUserSettingsTarget
			clientName = clientPreferenceUserSettingsClient
		)
		if _, err := store.Replace(userID, clientPreferenceNamespaceUser, target, clientName,
			[]byte(`{"count":1,"seed":true}`)); err != nil {
			t.Fatalf("seed preference row: %v", err)
		}
		mergeStarted := make(chan struct{})
		replaced := make(chan error, 1)
		go func() {
			<-mergeStarted
			_, err := store.Replace(userID, clientPreferenceNamespaceUser, target, clientName,
				[]byte(`{"count":2,"concurrent":true}`))
			replaced <- err
		}()
		calls := 0
		patched, err := store.Patch(userID, clientPreferenceNamespaceUser, target, clientName,
			func(old []byte, found bool) ([]byte, error) {
				calls++
				if calls == 1 {
					// 在合并回调与 CAS 写回之间插入一笔并发写入，模拟同键竞争。
					close(mergeStarted)
					select {
					case replaceErr := <-replaced:
						if replaceErr != nil {
							return nil, replaceErr
						}
					case <-time.After(5 * time.Second):
						return nil, fmt.Errorf("concurrent Replace did not finish; merge callback likely holds the SQLite write lock")
					}
				}
				var payload map[string]any
				if err := json.Unmarshal(old, &payload); err != nil {
					return nil, err
				}
				payload["mergedByCall"] = calls
				return json.Marshal(payload)
			})
		if err != nil {
			t.Fatalf("Patch: %v", err)
		}
		if calls < 2 {
			t.Fatalf("merge callback ran %d time(s); want a retry on the newer revision", calls)
		}
		if patched.Revision != 3 {
			t.Fatalf("patched revision = %d, want 3", patched.Revision)
		}
		stored, err := store.Get(userID, clientPreferenceNamespaceUser, target, clientName)
		if err != nil || stored == nil {
			t.Fatalf("Get after Patch = (%#v, %v)", stored, err)
		}
		payload := compatDecode(t, stored.JSON)
		if payload["concurrent"] != true || payload["count"] != float64(2) {
			t.Fatalf("retry did not merge on the newer row: %#v", payload)
		}
		if _, stale := payload["seed"]; stale {
			t.Fatalf("retry merged on the stale row: %#v", payload)
		}
		if payload["mergedByCall"] != float64(calls) {
			t.Fatalf("retry merge result = %#v, want mergedByCall=%d", payload, calls)
		}
	})
}

// TestClientPreferencesConcurrentPartialAndCatalogIDWrites 复现审查中的并发场景：
// 一边是带库引用的 UserSettings Partial 保存（合并回调会调用 IDStore 解析虚拟库
// ID），一边是目录侧同时为新物理 ID 创建映射（IDStore 先持自己的 mutex 再写同一
// SQLite）。修复前存在锁序反转；测试用 channel + 超时证明两边都能结算，并检查
// 并发 Partial 的字段合并没有互相覆盖。
func TestClientPreferencesConcurrentPartialAndCatalogIDWrites(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		libraryVirtual := f.app.IDStore.GetOrCreateVirtualID("concurrent-library", f.serverA)
		settingsTarget := "/UserSettings/" + f.user.ID
		partialTarget := settingsTarget + "/Partial"

		type outcome struct {
			kind string
			code int
			body string
			err  error
		}
		const rounds = 4
		results := make(chan outcome, rounds*2+1)
		var workers sync.WaitGroup
		for round := 0; round < rounds; round++ {
			round := round
			workers.Add(2)
			go func() {
				defer workers.Done()
				rr := doClientCompatRequest(t, f.handler, http.MethodPost, partialTarget, f.userToken, map[string]any{
					"HomeSections": []any{map[string]any{"LibraryId": libraryVirtual, "Name": "concurrent-row"}},
				})
				results <- outcome{kind: "partial-home", code: rr.Code, body: rr.Body.String()}
			}()
			go func() {
				defer workers.Done()
				id := f.app.IDStore.GetOrCreateVirtualID(fmt.Sprintf("concurrent-catalog-%d", round), f.serverA)
				if id == "" {
					results <- outcome{kind: "catalog-id", err: fmt.Errorf("empty virtual ID")}
					return
				}
				if resolved := f.app.IDStore.ResolveVirtualID(id); resolved == nil || resolved.ServerID != f.serverA {
					results <- outcome{kind: "catalog-id", err: fmt.Errorf("mapping %q resolved to %#v", id, resolved)}
					return
				}
				results <- outcome{kind: "catalog-id", code: http.StatusOK}
			}()
		}
		// 另一字段的 Partial 与 HomeSections 并发：修复后最终行必须同时保留两者。
		workers.Add(1)
		go func() {
			defer workers.Done()
			rr := doClientCompatRequest(t, f.handler, http.MethodPost, partialTarget, f.userToken, map[string]any{
				"Playback": map[string]any{"IntroSkip": true},
			})
			results <- outcome{kind: "partial-playback", code: rr.Code, body: rr.Body.String()}
		}()
		done := make(chan struct{})
		go func() {
			workers.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			t.Fatalf("concurrent partial saves and catalog ID writes did not settle after 60s (lock-order deadlock?)")
		}
		close(results)
		for res := range results {
			if res.err != nil {
				t.Fatalf("%s failed: %v", res.kind, res.err)
			}
			if res.code != http.StatusOK {
				t.Fatalf("%s status = %d, want 200 (body=%s)", res.kind, res.code, res.body)
			}
		}
		settingsRR := doClientCompatRequest(t, f.handler, http.MethodGet, settingsTarget, f.userToken, nil)
		if settingsRR.Code != http.StatusOK {
			t.Fatalf("read back settings: status=%d body=%s", settingsRR.Code, settingsRR.Body.String())
		}
		settings := compatDecode(t, settingsRR.Body.Bytes())
		if playback, _ := settings["Playback"].(map[string]any); playback["IntroSkip"] != true {
			t.Fatalf("concurrent partial saves lost Playback: %#v", settings["Playback"])
		}
		if sections, _ := settings["HomeSections"].([]any); len(sections) != 1 {
			t.Fatalf("concurrent HomeSections partial = %#v, want the single saved row", settings["HomeSections"])
		}
	})
}
