package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Multi-server cross-linked alias family (same pattern produced by registerSeriesFamilies):
// Entry A primary (epA,sA) other (epB,sB); Entry B primary (epB,sB) other (epA,sA).
// Rebuild must succeed, preserve each entry's own rows, and keep SQLite consistent.
func TestRebuildDatabaseSucceedsWithCrossLinkedAliasFamilies(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a", "server-b")
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Close()

	idsA := ids.GetOrCreateVirtualID("epA", "server-a")
	idsB := ids.GetOrCreateVirtualID("epB", "server-b")
	ids.AssociateAdditionalInstance(idsA, "epB", "server-b")
	ids.AssociateAdditionalInstance(idsB, "epA", "server-a")

	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{idsA, idsB} {
		if err := watch.RecordProgress(&WatchProgress{
			ProxyUserID: "u1", VirtualItemID: v, ServerID: "server-a", OriginalItemID: "epA",
			ItemType: "Episode", PositionTicks: 1234, Played: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Also write alias-favorite rows (server_id='' original='') like SetFavoriteAliases does.
	if err := watch.SetFavoriteAliases("u1", []string{idsA, idsB}, true); err != nil {
		t.Fatal(err)
	}

	res, err := ids.RebuildDatabase()
	if err != nil {
		t.Fatalf("RebuildDatabase failed on cross-linked aliases: %v", err)
	}
	if !res.Vacuumed {
		t.Fatal("expected vacuum to succeed")
	}

	// Both distinct virtual entries must be preserved with distinct new IDs in SQLite.
	stmt, err := ids.DB().prepare(`SELECT virtual_id FROM id_mappings ORDER BY virtual_id`)
	if err != nil {
		t.Fatal(err)
	}
	var newIDs []string
	for {
		has, err := stmt.step()
		if err != nil || !has {
			break
		}
		newIDs = append(newIDs, stmt.columnText(0))
	}
	stmt.finalize()
	if len(newIDs) != 2 || newIDs[0] == newIDs[1] {
		t.Fatalf("expected 2 distinct new primary mappings, got %v", newIDs)
	}
	if newIDs[0] == idsA || newIDs[1] == idsA || newIDs[0] == idsB || newIDs[1] == idsB {
		t.Fatalf("virtual IDs were not reminted: %v", newIDs)
	}
	if ids.ResolveVirtualID(idsA) != nil || ids.ResolveVirtualID(idsB) != nil {
		t.Fatal("old virtual IDs still resolve after rebuild")
	}
	for _, nid := range newIDs {
		resolved := ids.ResolveVirtualID(nid)
		if resolved == nil || resolved.OriginalID == "" {
			t.Fatalf("new virtual ID %s does not resolve", nid)
		}
		if got, _ := watch.GetProgress("u1", nid); got == nil {
			t.Fatalf("watch progress lost for new virtual ID %s", nid)
		}
	}
}

// Orphan rows referencing long-gone virtual IDs must not block RebuildDatabase.
func TestRebuildDatabaseToleratesOrphanStateRows(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Close()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newLocalMediaListsStore(ids.DB(), nil); err != nil {
		t.Fatal(err)
	}
	if err := watch.RecordProgress(&WatchProgress{
		ProxyUserID: "u1", VirtualItemID: "deadbeefdeadbeefdeadbeefdeadbeef", ServerID: "server-gone",
		OriginalItemID: "missing-orig", ItemType: "Movie", PositionTicks: 999,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ids.DB().withWriteTx(func() error {
		return ids.DB().execParams(`INSERT INTO local_media_list_entries (id, list_id, item_virtual_id, ordinal) VALUES ('e-orphan', 'l1', 'deadbeefdeadbeefdeadbeefdeadbeef', 0)`)
	}); err != nil {
		t.Fatal(err)
	}
	vid := ids.GetOrCreateVirtualID("live-item", "server-a")
	if err := watch.RecordProgress(&WatchProgress{
		ProxyUserID: "u1", VirtualItemID: vid, ServerID: "server-a", OriginalItemID: "live-item", PositionTicks: 777,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := ids.RebuildDatabase(); err != nil {
		t.Fatalf("orphan rows blocked rebuild: %v", err)
	}
	newVid := ids.existingVirtualID("live-item", "server-a")
	if newVid == "" || newVid == vid {
		t.Fatalf("live mapping not reminted: %q", newVid)
	}
	if got, _ := watch.GetProgress("u1", newVid); got == nil || got.PositionTicks != 777 {
		t.Fatalf("live progress lost due to orphan row: %#v", got)
	}
}

// rebuildActive must never leak on early returns (client cancel, invalid rows),
// and repeated commit() calls must be idempotent and never over-decrement.
func TestRebuildActiveNeverLeaksOrOverDecrements(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Close()

	// Double commit on one batch must only decrement once.
	b := ids.beginWriteBatch()
	b.GetOrCreateVirtualID("item-1", "server-a")
	if err := b.commit(); err != nil {
		t.Fatal(err)
	}
	if err := b.commit(); err != nil {
		t.Fatal(err)
	}

	// Simulate a concurrent new batch opened around the second commit.
	b2 := ids.beginWriteBatch()
	if ids.rebuildActive != 1 {
		t.Fatalf("rebuildActive = %d, want 1", ids.rebuildActive)
	}

	// Start rebuild in background: it should block until b2 commits, and NOT earlier.
	done := make(chan error, 1)
	go func() {
		_, err := ids.RebuildDatabase()
		done <- err
	}()
	select {
	case err := <-done:
		_ = b2.commit()
		t.Fatalf("RebuildDatabase finished while a batch was still open (over-decrement): %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	// Leak scenario: simulate an early-return caller that never committed —
	// with our defer fix it commits on return. Verify b2.commit releases rebuild.
	_ = b2.commit()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RebuildDatabase failed after batch commit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RebuildDatabase deadlocked after all batches committed")
	}
}

// Rebuild preserves client_preferences (DisplayPreferences library targets and HomeSections).
func TestRebuildDatabasePreservesClientPreferences(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Close()
	prefs, err := newClientPreferencesStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	libID := ids.GetOrCreateVirtualID("lib-1", "server-a")
	body := map[string]any{
		"HomeSections": []any{
			map[string]any{"Type": "library", "LibraryId": libID},
		},
	}
	raw, _ := json.Marshal(body)
	_, err = prefs.Patch("u1", clientPreferenceNamespaceDisplay, libID, "Emby Web", func(existing []byte, found bool) ([]byte, error) {
		return raw, nil
	})
	if err != nil {
		// Fallback direct insert if Patch signature differs
		if err := ids.DB().withWriteTx(func() error {
			return ids.DB().execParams(`INSERT INTO client_preferences (user_id, namespace, target_id, client, json, revision, updated_at) VALUES ('u1', 'displaypreferences', ?, 'Emby Web', ?, 1, 1)`, libID, string(raw))
		}); err != nil {
			t.Fatalf("seed client_preferences: %v (patch err: %v)", err, err)
		}
	}

	if _, err := ids.RebuildDatabase(); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	newLib := ids.existingVirtualID("lib-1", "server-a")
	rec, err := prefs.Get("u1", clientPreferenceNamespaceDisplay, newLib, "Emby Web")
	if err != nil || rec == nil {
		t.Fatalf("client_preferences row not found under new library ID %s: %v", newLib, err)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.JSON, &got); err != nil {
		t.Fatal(err)
	}
	sections := got["HomeSections"].([]any)
	first := sections[0].(map[string]any)
	if first["LibraryId"] != newLib {
		t.Fatalf("HomeSections LibraryId = %v, want %s", first["LibraryId"], newLib)
	}
}

// Provenance matching accepts canonicalized scheme case without altering delivered URL bytes.
func TestExternalHandoffMatchesUppercaseSchemeProvenance(t *testing.T) {
	raw := "HTTPS://cdn.example/video.mkv?sig=abc%2Fdef"
	prov := newResourceQueryProvenance(resourceQueryProvenancePlaybackInfo, raw, "secret-token")
	if prov == nil || !prov.matches(parseClientResourceTarget(raw)) {
		t.Fatal("provenance failed to match canonicalized URL")
	}
}

// Verify redirect probe 400/405 fallback goes through EIO relay (forwardStream).
func TestProxyStreamRedirectProbe400RelaysBytes(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-media"))
	}))
	defer origin.Close()

	store, err := NewIDStore(t.TempDir(), nil, "srv")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := store.GetOrCreateVirtualID("item1", "srv")
	cfg := UpstreamConfig{ID: "srv", PlaybackMode: "redirect", FollowRedirects: true}
	client := &UpstreamClient{
		ID: "srv", BaseURL: origin.URL, StreamBaseURL: origin.URL, Online: true,
		AccessToken: "up-token", UserID: "up-user", Config: cfg,
		transport: origin.Client().Transport, httpClient: origin.Client(),
	}
	app := &App{
		IDStore: store, ConfigStore: &ConfigStore{config: &Config{Playback: PlaybackConfig{Mode: "redirect"}, Upstream: []UpstreamConfig{cfg}}},
		Upstream: &UpstreamPool{clients: []*UpstreamClient{client}}, StreamResources: newStreamResourceStore(),
	}
	r := httptest.NewRequest("GET", "/Videos/"+id+"/stream.mkv", nil)
	r.SetPathValue("itemId", id)
	r.SetPathValue("rest", "stream.mkv")
	r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, &RequestContext{ProxyUser: &tokenInfo{UserID: "u1", Role: "admin"}}))
	w := httptest.NewRecorder()
	app.proxyStream(w, r, videoStreamRoute)
	if w.Code != http.StatusOK || w.Body.String() != "ok-media" {
		t.Fatalf("expected relayed media on probe 400, got status=%d body=%q location=%q", w.Code, w.Body.String(), w.Header().Get("Location"))
	}
}

// Full handler path: cancelling a request mid-fanout used to leak rebuildActive
// (library_image.go early return without commit) and deadlock the next rebuild.
func TestCancelledTaxonomyRequestDoesNotLeakRebuildSlot(t *testing.T) {
	app := &App{
		IDStore:     nil,
		ConfigStore: &ConfigStore{config: &Config{Playback: PlaybackConfig{Mode: "proxy"}}},
	}
	ids, err := NewIDStore(t.TempDir(), nil, "srv")
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Close()
	app.IDStore = ids
	// Build a client pointing to an unreachable local port that returns immediately with error.
	client := &UpstreamClient{ID: "srv", BaseURL: "http://127.0.0.1:1", Online: true, UserID: "u", AccessToken: "tok"}
	app.Upstream = &UpstreamPool{clients: []*UpstreamClient{client}}

	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest("GET", "/Genres", nil).WithContext(ctx)
	r = r.WithContext(context.WithValue(r.Context(), requestContextKey{}, &RequestContext{ProxyUser: &tokenInfo{UserID: "u1", Role: "admin"}}))
	cancel() // abandoned request triggers finishLowProfileFanOut == false

	w := httptest.NewRecorder()
	app.handleLibraryTaxonomy(w, r, "Genres")

	done := make(chan error, 1)
	go func() {
		_, err := ids.RebuildDatabase()
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RebuildDatabase failed after cancelled taxonomy request: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RebuildDatabase deadlocked after cancelled taxonomy request leaked rebuildActive")
	}
}

func TestRedirectProbeRejectionFallsBackToProxy(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusNotImplemented, http.StatusRequestEntityTooLarge} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "" {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()
		client := newPlaybackHandoffTestClient(upstream.URL, nil)
		client.Config = UpstreamConfig{PlaybackMode: "redirect", FollowRedirects: true}
		w := httptest.NewRecorder()
		r := newPlaybackHandoffTestRequest("proxy.example")
		handled, fallback := (&App{}).writePlaybackHandoffOrProxy(w, r, client, upstream.URL+"/Videos/item/stream.mkv", "redirect", upstreamHandoff)
		if handled || !fallback {
			t.Fatalf("status %d: handled=%v fallback=%v, want proxy fallback", status, handled, fallback)
		}
	}
}

func TestRebuildMergesAliasWatchRowsWithoutPKCollision(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a", "server-b")
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Close()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	u := "user-merge"
	ins := func(vid string, ticks int64, played int, fav int) {
		if err := ids.DB().withWriteTx(func() error {
			return ids.DB().execParams(`INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, original_item_id, position_ticks, played, is_favorite) VALUES (?, ?, 'server-a', 'orig', ?, ?, ?)`, u, vid, ticks, played, fav)
		}); err != nil {
			t.Fatal(err)
		}
	}
	ins("vid-alpha", 100, 0, 1)
	ins("vid-beta", 500, 1, 0)
	err = ids.DB().withWriteTx(func() error {
		_, err := rekeyPersistentIDStateInTransactionWithOptions(ids.DB(), []idRebuildStateMapping{
			{OldVirtualID: "vid-alpha", ServerID: "server-a", OriginalID: "orig", NewVirtualID: "vid-beta", Primary: true},
			{OldVirtualID: "vid-beta", ServerID: "server-a", OriginalID: "orig2", NewVirtualID: "vid-beta", Primary: true},
		}, true)
		return err
	})
	if err != nil {
		t.Fatalf("tolerant merge failed: %v", err)
	}
	got, err := watch.GetProgress(u, "vid-beta")
	if err != nil || got == nil {
		t.Fatalf("merged row missing: %#v %v", got, err)
	}
	if got.PositionTicks != 500 || got.Played != true || got.IsFavorite != true {
		t.Fatalf("merged fields wrong: ticks=%d played=%v fav=%v", got.PositionTicks, got.Played, got.IsFavorite)
	}
}
func TestRebuildCrossLinkedAliasesSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	ids, err := NewIDStore(dir, nil, "server-a", "server-b")
	if err != nil {
		t.Fatal(err)
	}
	idsA := ids.GetOrCreateVirtualID("epA", "server-a")
	idsB := ids.GetOrCreateVirtualID("epB", "server-b")
	ids.AssociateAdditionalInstance(idsA, "epB", "server-b")
	ids.AssociateAdditionalInstance(idsB, "epA", "server-a")
	if _, err := ids.RebuildDatabase(); err != nil {
		t.Fatal(err)
	}
	if err := ids.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewIDStore(dir, nil, "server-a", "server-b")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	// Both physical items must resolve to non-empty virtual IDs after restart,
	// and no duplicate-primary insertion error may occur on subsequent commits.
	gotA := reopened.GetOrCreateVirtualID("epA", "server-a")
	gotB := reopened.GetOrCreateVirtualID("epB", "server-b")
	if gotA == "" || gotB == "" || reopened.ResolveVirtualID(gotA) == nil {
		t.Fatalf("reopened virtual IDs do not resolve: %q %q", gotA, gotB)
	}
}
