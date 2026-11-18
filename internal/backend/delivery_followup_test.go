package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReviewSecondShowRoundMustBindSeries(t *testing.T) {
	u := newSeriesIdentityUpstream("user-a")
	for _, id := range []string{"a", "b"} {
		u.series[id] = map[string]any{"Id": id, "Type": "Series", "Name": id}
		for n := 1; n <= 2; n++ {
			u.episodes[id] = append(u.episodes[id], map[string]any{"Id": id + intToString(n), "Name": id + intToString(n), "Type": "Episode", "SeriesId": id, "ParentIndexNumber": 1, "IndexNumber": n})
		}
	}
	srv := u.start(t)
	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(a *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		server := a.Upstream.Clients()[0].ID
		va, vb := a.IDStore.GetOrCreateVirtualID("a", server), a.IDStore.GetOrCreateVirtualID("b", server)
		pa, pb := "/Shows/"+va+"/Episodes", "/Shows/"+vb+"/Episodes"
		first := doJSONRequest(t, handler, "GET", pa+"?Limit=1", nil, token)
		if first.Code != 200 {
			t.Fatal(first.Body.String())
		}
		round, _ := browseItemsPayload(t, first.Body.Bytes())["EioBrowseId"].(string)
		if round == "" {
			t.Fatal("no round")
		}
		wrong := doJSONRequest(t, handler, "GET", pb+"?Limit=1&EioBrowseId="+round, nil, token)
		if wrong.Code != 409 {
			t.Errorf("series B accepted series A's explicit round: status=%d body=%s", wrong.Code, wrong.Body.String())
		}
		second := doJSONRequest(t, handler, "GET", pb+"?Limit=1", nil, token)
		if second.Code != 200 {
			t.Fatal(second.Body.String())
		}
		continued := doJSONRequest(t, handler, "GET", pa+"?Limit=1&StartIndex=1", nil, token)
		if continued.Code != 200 {
			t.Fatal(continued.Body.String())
		}
		items := asItems(browseItemsPayload(t, continued.Body.Bytes()))
		if len(items) != 1 || itemText(items[0], "Name") != "a2" {
			t.Errorf("implicit continuation of A should return a2: %s", continued.Body.String())
		}
	})
}

func TestReviewSecondAliasMembershipInvalidatesRound(t *testing.T) {
	u := newBrowseUpstream("user-a")
	srv := u.start(t)
	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(a *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		server := a.Upstream.Clients()[0].ID
		original, other := "m1", "m2"
		v1, v2 := a.IDStore.GetOrCreateVirtualID(original, server), a.IDStore.GetOrCreateVirtualID(other, server)
		if v1 > v2 {
			original, other, v1 = other, original, v2
		}
		u.setList([]map[string]any{browseMovie(original, "Known")})
		path := "/Users/" + a.Auth.ProxyUserID() + "/Items?Limit=1"
		first := doJSONRequest(t, handler, "GET", path, nil, token)
		if first.Code != 200 {
			t.Fatal(first.Body.String())
		}
		round, _ := browseItemsPayload(t, first.Body.Bytes())["EioBrowseId"].(string)
		a.IDStore.AssociateAdditionalInstance(v1, other, server)
		continued := doJSONRequest(t, handler, "GET", path+"&EioBrowseId="+round, nil, token)
		if continued.Code != 409 {
			t.Fatalf("a relevant family gained a member but kept its representative, round still accepted: status=%d body=%s", continued.Code, continued.Body.String())
		}
	})
}

func TestReviewSecondOfflineUndiscoveredPeerIsUnknown(t *testing.T) {
	h := newEpisodeTestHarness(t)
	series := countHarnessSeries(t, h, "series-1", []int{1}, "season-1")
	peer := &UpstreamClient{ID: "server-b", BaseURL: h.upstream.server.URL, httpClient: h.client.httpClient}
	peer.setOnline("test-token-b", "user-b")
	peer.setOffline("test outage")
	h.app.Upstream.clients = append(h.app.Upstream.clients, peer)
	if result := countSeries(t, h, "user-1", series); result.Known {
		t.Fatalf("offline authorized peer has no discovery evidence but count is exact: %+v", result)
	}
}

func TestReviewSecondContainerWriteNeedsSourceRangeProof(t *testing.T) {
	var writes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users/AuthenticateByName" {
			writeJSON(w, http.StatusOK, map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/UserData") {
			writes.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	withTempAppConfig(t, dualUpstreamConfig(upstream.URL, progressOwnerUpstream(t)), func(a *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := watchUserID(t, a, "child")
		h := &episodeTestHarness{t: t, app: a, store: a.EpisodeInventory, idStore: a.IDStore, watch: a.WatchStore, client: a.Upstream.Clients()[0], now: a.EpisodeInventory.clock()}
		series := countHarnessSeries(t, h, "series-1", []int{1}, "season-1")
		response := doJSONRequest(t, handler, "POST", "/Users/"+userID+"/Items/"+series+"/UserData", map[string]any{"Played": true}, token)
		if response.Code != 502 || !strings.Contains(response.Body.String(), "watch-container-write-failed") || writes.Load() != 0 {
			t.Fatalf("bulk write before discovery: status=%d upstream writes=%d body=%s", response.Code, writes.Load(), response.Body.String())
		}
		row, err := a.WatchStore.GetProgress(userID, h.episodeVirtual("ep-01", h.client.ID))
		if err != nil || row != nil {
			t.Fatalf("unproven bulk operation changed a local episode: row=%v err=%v", row, err)
		}
	})
}

func TestReviewSecondUnresolvedContainerTypeCannotSucceed(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	series := f.app.IDStore.GetOrCreateVirtualID("new-series-without-inventory", f.serverID)
	response := doJSONRequest(t, f.handler, "POST", "/Users/"+f.userID+"/Items/"+series+"/UserData", map[string]any{"Played": true}, f.token)
	if response.Code != 502 {
		t.Fatalf("unresolved container type fell through to a successful leaf write: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestReviewSecondStrictStopRetryPersistsAfterRecovery(t *testing.T) {
	var stops atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			writeJSON(w, http.StatusOK, map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case "/Sessions/Playing/Stopped":
			stops.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer upstream.Close()
	f := newProgressOwnerApp(t, upstream.URL)
	client := f.app.Upstream.ClientByID(f.serverID)
	snapshot := identitySnapshot{Source: "custom", Headers: http.Header{"User-Agent": {"SecondReviewFixture/1.0"}, "X-Emby-Client": {"SecondReviewFixture"}, "X-Emby-Device-Id": {"second-review"}}}
	auth := client.authSnapshot()
	client.setOnlineWithIdentity(auth.AccessToken, auth.UserID, snapshot)
	auth = client.authSnapshot()
	owner := newPlaybackIdentityOwner(f.userID, f.token)
	binding, err := f.app.PlaybackIdentities.reserve(playbackAttemptRequest{Owner: owner, ServerID: f.serverID, VirtualItemID: f.itemX, SourceID: "src", Identity: snapshot, Principal: auth.Compatibility.Principal, ConfigRevision: auth.Compatibility.ConfigRevision})
	if err != nil {
		t.Fatal(err)
	}
	binding, err = f.app.PlaybackIdentities.activate(binding.AttemptID, owner, "ps-review")
	if err != nil {
		t.Fatal(err)
	}
	capability := f.app.issuePlaybackCapability(binding.AttemptID, f.token)
	if capability == "" {
		t.Fatal("no capability")
	}
	body := map[string]any{"ItemId": f.itemX, "PlaySessionId": "ps-review", "EioAttemptId": binding.AttemptID, "PositionTicks": 900, "RunTimeTicks": 100000}
	send := func(suffix string) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "/eio/playback/v1/"+binding.AttemptID+"/Sessions/Playing"+suffix+"?api_key="+url.QueryEscape(capability), bytes.NewReader(payload))
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	if started := send(""); started.Code != 204 {
		t.Fatalf("start failed: %d %s", started.Code, started.Body.String())
	}
	body["PositionTicks"] = 9000
	db := f.app.IDStore.DB()
	if err := db.exec(`CREATE TRIGGER review_fail_stop BEFORE UPDATE ON user_watch_progress BEGIN SELECT RAISE(ABORT, 'review write rejection'); END;`); err != nil {
		t.Fatal(err)
	}
	first := send("/Stopped")
	if first.Code != 502 {
		t.Fatalf("first stop should fail: %d %s", first.Code, first.Body.String())
	}
	if err := db.exec(`DROP TRIGGER review_fail_stop`); err != nil {
		t.Fatal(err)
	}
	// The retry body cannot change the original pending final position.
	body["PositionTicks"] = 19000
	retry := send("/Stopped")
	position := f.storedPosition(t, f.itemX)
	if retry.Code != 204 || position != 9000 {
		t.Fatalf("strict retry acknowledged without saving final position: status=%d stored=%d want=9000 body=%s", retry.Code, position, retry.Body.String())
	}
	if got := stops.Load(); got != 1 {
		t.Fatalf("retry sent another upstream stop: %d", got)
	}
}

func TestReviewSecondExpiredImplicitParentRoundCannotRebuild(t *testing.T) {
	u := newBrowseUpstream("user-a")
	u.setList([]map[string]any{browseMovie("m1", "First"), browseMovie("m2", "Second")})
	srv := u.start(t)
	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(a *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		parent := a.IDStore.GetOrCreateVirtualID("library", a.Upstream.Clients()[0].ID)
		path := "/Users/" + a.Auth.ProxyUserID() + "/Items?ParentId=" + parent + "&Limit=1"
		first := doJSONRequest(t, handler, "GET", path, nil, token)
		if first.Code != 200 {
			t.Fatal(first.Body.String())
		}
		a.catalogBrowse.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
		continued := doJSONRequest(t, handler, "GET", path+"&StartIndex=1", nil, token)
		if continued.Code != 409 {
			t.Fatalf("expired implicit round silently rebuilt at a nonzero offset: status=%d body=%s", continued.Code, continued.Body.String())
		}
	})
}

func TestReviewSecondFailedStopDoesNotAcceptProgress(t *testing.T) {
	tr := newSessionEventTracker()
	identity := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play"}
	tr.ConfirmStart(tr.AdmitStart("u", "item", identity, ""))
	if tr.WithCommitOutcome("u", "item", progressOwnerEvent{Kind: playbackEventStopped, Identity: identity}, func() bool { return false }) != progressCommitWriteFailed {
		t.Fatal("stop should fail")
	}
	writes := 0
	accepted := tr.WithCommit("u", "item", progressOwnerEvent{Kind: playbackEventProgress, Identity: identity}, func() bool { writes++; return true })
	if accepted || writes != 0 {
		t.Fatalf("late Progress resurrected a stopped attempt while its final position was pending: accepted=%v writes=%d", accepted, writes)
	}
}

func TestReviewSecondAliasMergeCannotSlipPastCommit(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	tr := f.app.sessionEvents
	old, newer := playbackSessionIdentity{SessionID: "a", PlaySessionID: "pa"}, playbackSessionIdentity{SessionID: "b", PlaySessionID: "pb"}
	tr.ConfirmStart(tr.AdmitStart(f.userID, f.itemX, old, ""))
	tr.ConfirmStart(tr.AdmitStart(f.userID, f.itemY, newer, ""))
	// The real commit callback must run while IDStore holds a read lease.
	// TryLock checks the exact point where the ownership decision becomes a write.
	event := progressOwnerEvent{Kind: playbackEventProgress, Identity: old}
	if !tr.WithCommit(f.userID, f.itemX, event, func() bool {
		if f.app.IDStore.mu.TryLock() {
			f.app.IDStore.mu.Unlock()
			t.Error("a concurrent alias writer could acquire IDStore during the progress commit")
		}
		return true
	}) {
		t.Fatal("the current owner should write before the merge")
	}
	f.app.IDStore.AssociateAdditionalInstance(f.itemX, "item-y", f.serverID)
	if tr.WithCommit(f.userID, f.itemX, event, func() bool { return true }) {
		t.Fatal("after the merge the older owner still committed")
	}
}

func TestReviewSecondDiscoveryMatchesWholeFamily(t *testing.T) {
	aUp, bUp, cUp := newSeriesIdentityUpstream("user-a"), newSeriesIdentityUpstream("user-b"), newSeriesIdentityUpstream("user-c")
	aUp.series["sa"] = map[string]any{"Id": "sa", "Type": "Series", "Name": "Same", "ProviderIds": map[string]any{"Tmdb": "42"}}
	bUp.series["sb"] = map[string]any{"Id": "sb", "Type": "Series", "Name": "Same", "ProviderIds": map[string]any{"Tmdb": "42", "Tvdb": "99"}}
	cUp.discovered = []map[string]any{{"Id": "sc", "Type": "Series", "Name": "Same", "ProviderIds": map[string]any{"Tvdb": "99"}}}
	sa, sb, sc := aUp.start(t), bUp.start(t), cUp.start(t)
	config := dualUpstreamConfig(sa.URL, sb.URL) + fmt.Sprintf("  - name: C\n    url: %q\n    username: u3\n    password: p3\n", sc.URL)
	withTempAppConfig(t, config, func(a *App, _ http.Handler) {
		serverA, serverB, serverC := seriesIdentityServerID(t, a, "user-a"), seriesIdentityServerID(t, a, "user-b"), seriesIdentityServerID(t, a, "user-c")
		virtual := a.IDStore.GetOrCreateVirtualID("sa", serverA)
		a.IDStore.AssociateAdditionalInstance(virtual, "sb", serverB)
		result := a.ensureSeriesRouteIdentity(context.Background(), seriesIdentityAdminContext(), virtual, newCatalogRequestBudget())
		found := false
		for _, copy := range a.IDStore.PhysicalInstances(virtual) {
			if copy.ServerID == serverC && copy.OriginalID == "sc" {
				found = true
			}
		}
		if !found {
			t.Fatalf("candidate matches the verified B member without any family conflict, yet discovery drops it: result=%+v queries=%v", result, cUp.discoveryQueries())
		}
	})
}

func TestReviewSecondInventoryCannotPublishUnpersistedIDs(t *testing.T) {
	h := newEpisodeTestHarness(t)
	key := h.publish("series-1", singleEpisodeFixture())
	before, ok, err := h.store.head(key)
	if err != nil || !ok {
		t.Fatalf("prior inventory: found=%v err=%v", ok, err)
	}
	if err := h.idStore.DB().exec(`CREATE TRIGGER review_fail_mapping BEFORE INSERT ON id_mappings BEGIN SELECT RAISE(ABORT, 'review mapping rejection'); END;`); err != nil {
		t.Fatal(err)
	}
	rows := []map[string]any{{"Id": "new-ep", "Type": "Episode", "SeriesId": "series-1", "SeasonId": "season-1", "ParentIndexNumber": 1, "IndexNumber": 1}}
	instance := seriesInstance{OriginalID: "series-1", ServerID: h.client.ID, Client: h.client}
	if published, reason := h.app.publishScannedEpisodeInventory(instance, url.Values{}, rows); published || reason != "store" {
		t.Fatalf("inventory published or misclassified a failed mapping: published=%v reason=%s", published, reason)
	}
	after, ok, err := h.store.head(key)
	if err != nil || !ok || after.ActiveGeneration != before.ActiveGeneration {
		t.Fatalf("failed ID write replaced active inventory: before=%d after=%d found=%v err=%v", before.ActiveGeneration, after.ActiveGeneration, ok, err)
	}
	if err := h.idStore.DB().exec(`DROP TRIGGER review_fail_mapping`); err != nil {
		t.Fatal(err)
	}
	if published, reason := h.app.publishScannedEpisodeInventory(instance, url.Values{}, rows); !published {
		t.Fatalf("recovered inventory could not retry its pending mapping: %s", reason)
	}
}

func TestReviewSecondLegacyInventoryWithLostMappingIsUnknown(t *testing.T) {
	h := newEpisodeTestHarness(t)
	key := episodeInventoryKey{ServerID: h.client.ID, SeriesOriginalID: "series-1", ViewHash: h.viewHash()}
	entries := h.entriesFor(key, singleEpisodeFixture())
	entries[0].VirtualItemID = "unpersisted-public-id"
	if _, err := h.store.publish(episodeInventoryPublish{Key: key, Entries: entries, Now: h.now}); err != nil {
		t.Fatal(err)
	}
	series := h.seriesVirtual(key.SeriesOriginalID, key.ServerID)
	if got := countSeries(t, h, "user-1", series); got.Known || got.Reason != "inventory-identity-unconfirmed" {
		t.Fatalf("old directory without a usable ID still counted: %+v", got)
	}
}
