package backend

import (
	"net/http"
	"testing"
)

// The tests in this file are the acceptance cases of the independent delivery
// review (docs/six-delivery-review-2026-11-18.md, R2/R3/R4/R5). Each one failed
// before the corresponding fix: a late stop of an older admission wrote over a
// newer playback, an ambiguous same-device replay was attributed to the live
// attempt, two verified aliases kept independent ownership records, and a failed
// final position was tombstoned instead of staying retryable.

// R2: A admitted, B admitted, B confirmed, A confirmed. A never owned the item,
// so A's stop must close A and write nothing.
func TestProgressOwnerRejectsLateOlderStartStop(t *testing.T) {
	tr := newSessionEventTracker()
	old := playbackSessionIdentity{SessionID: "old", PlaySessionID: "p1"}
	newer := playbackSessionIdentity{SessionID: "new", PlaySessionID: "p2"}
	late := tr.AdmitStart("u", "item", old, "")
	live := tr.AdmitStart("u", "item", newer, "")
	tr.ConfirmStart(live)
	tr.ConfirmStart(late)

	writes := 0
	accepted := tr.WithCommit("u", "item", progressOwnerEvent{Kind: playbackEventStopped, Identity: old}, func() bool { writes++; return true })
	if accepted || writes != 0 {
		t.Fatalf("older start completed late, then its stop overwrote the newer owner: accepted=%v writes=%d", accepted, writes)
	}

	// The live attempt still writes: closing the stale one must not disarm it.
	tr.WithCommit("u", "item", progressOwnerEvent{Kind: playbackEventProgress, Identity: newer}, func() bool { writes++; return true })
	if writes != 1 {
		t.Fatalf("the live attempt lost its own progress after the stale stop: writes=%d", writes)
	}
}

// R3: one device, two replays (play-1 then play-2). A late stop that carries only
// the shared SessionId is compatible with both attempts, so it must be refused
// instead of being attributed to the current owner.
func TestProgressOwnerRejectsAmbiguousReplayStop(t *testing.T) {
	tr := newSessionEventTracker()
	first := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play-1"}
	second := playbackSessionIdentity{SessionID: "device", PlaySessionID: "play-2"}
	tr.ConfirmStart(tr.AdmitStart("u", "item", first, ""))
	tr.ConfirmStart(tr.AdmitStart("u", "item", second, ""))

	writes := 0
	accepted := tr.WithCommit("u", "item", progressOwnerEvent{Kind: playbackEventStopped, Identity: playbackSessionIdentity{SessionID: "device"}}, func() bool { writes++; return true })
	if accepted || writes != 0 {
		t.Fatalf("ambiguous old stop wrote into the new replay: accepted=%v writes=%d", accepted, writes)
	}

	// An unambiguous identity still owns its own progress.
	tr.WithCommit("u", "item", progressOwnerEvent{Kind: playbackEventProgress, Identity: second}, func() bool { writes++; return true })
	if writes != 1 {
		t.Fatalf("the identified live attempt lost its progress: writes=%d", writes)
	}
}

// R4: two verified aliases of one media item are one logical item. The family is
// resolved by the tracker itself, so a merge that happens after both starts still
// leaves one record and one owner.
func TestProgressOwnerSharesOneAliasFamily(t *testing.T) {
	tr := newSessionEventTracker()
	tr.identities = openIDStoreAt(t, t.TempDir())
	x := tr.identities.GetOrCreateVirtualID("x", "server")
	y := tr.identities.GetOrCreateVirtualID("y", "server")

	first := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: "play-a"}
	second := playbackSessionIdentity{SessionID: "device-b", PlaySessionID: "play-b"}
	tr.ConfirmStart(tr.AdmitStart("u", x, first, ""))
	tr.ConfirmStart(tr.AdmitStart("u", y, second, ""))
	tr.identities.AssociateAdditionalInstance(x, "y", "server")

	writes := 0
	if tr.WithCommit("u", x, progressOwnerEvent{Kind: playbackEventProgress, Identity: first}, func() bool { writes++; return true }) {
		t.Fatal("an older playback of a verified alias wrote over the newer playback of its sibling")
	}
	if writes != 0 {
		t.Fatalf("stale alias progress reached the store: writes=%d", writes)
	}
	if !tr.WithCommit("u", y, progressOwnerEvent{Kind: playbackEventProgress, Identity: second}, func() bool { writes++; return true }) {
		t.Fatal("the newer playback of the alias family lost its own progress")
	}
}

// R5: a failed final-position write stays retryable and is reported as a failure;
// the retry is bounded.
func TestProgressOwnerRetriesFailedFinalPosition(t *testing.T) {
	tr := newSessionEventTracker()
	identity := playbackSessionIdentity{SessionID: "s", PlaySessionID: "p"}
	tr.ConfirmStart(tr.AdmitStart("u", "item", identity, ""))
	ev := progressOwnerEvent{Kind: playbackEventStopped, Identity: identity}

	if got := tr.WithCommitOutcome("u", "item", ev, func() bool { return false }); got != progressCommitWriteFailed {
		t.Fatalf("a failed final position must be reported as a retryable write failure, got %v", got)
	}
	writes := 0
	if got := tr.WithCommitOutcome("u", "item", ev, func() bool { writes++; return true }); got != progressCommitWritten || writes != 1 {
		t.Fatalf("transient final-position write failure cannot be retried: outcome=%v writes=%d", got, writes)
	}
	if got := tr.WithCommitOutcome("u", "item", ev, func() bool { writes++; return true }); got != progressCommitIgnored || writes != 1 {
		t.Fatalf("a committed stop must not write twice: outcome=%v writes=%d", got, writes)
	}
}

// R5: the retry is bounded. After maxFinalWriteAttempts the attempt closes and the
// drop is counted, so a broken store cannot pin the item's ownership forever.
func TestProgressOwnerBoundsFailedFinalRetries(t *testing.T) {
	tr := newSessionEventTracker()
	identity := playbackSessionIdentity{SessionID: "s", PlaySessionID: "p"}
	tr.ConfirmStart(tr.AdmitStart("u", "item", identity, ""))
	ev := progressOwnerEvent{Kind: playbackEventStopped, Identity: identity}

	for attempt := 1; attempt <= maxFinalWriteAttempts; attempt++ {
		want := progressCommitWriteFailed
		if attempt == maxFinalWriteAttempts {
			want = progressCommitFinalAbandoned
		}
		if got := tr.WithCommitOutcome("u", "item", ev, func() bool { return false }); got != want {
			t.Fatalf("attempt %d: outcome = %v, want %v", attempt, got, want)
		}
	}
	if got := tr.finalWriteAbandons(); got != 1 {
		t.Fatalf("the bounded retry drop was not counted: abandoned=%d", got)
	}
	if got := tr.WithCommitOutcome("u", "item", ev, func() bool { return true }); got != progressCommitFinalAbandoned {
		t.Fatalf("the closed attempt lost its terminal write failure: outcome=%v", got)
	}
}

// R4 through the real handlers: the two published IDs the ID store verified as
// one item share one ownership record, so the older playback cannot write over
// the newer one on its sibling ID.
func TestProgressOwnerAliasFamilyThroughHandlers(t *testing.T) {
	f := newProgressOwnerApp(t, progressOwnerUpstream(t))
	f.app.IDStore.AssociateAdditionalInstance(f.itemX, "item-y", f.serverID)
	first := playbackSessionIdentity{SessionID: "device-a", PlaySessionID: "play-a"}
	second := playbackSessionIdentity{SessionID: "device-b", PlaySessionID: "play-b"}
	f.reserveAndBind(t, f.itemX, first.PlaySessionID)
	f.started(t, f.itemX, first, 100)
	f.reserveAndBind(t, f.itemY, second.PlaySessionID)
	f.started(t, f.itemY, second, 200)

	before := f.storedPosition(t, f.itemX)
	f.progress(t, f.itemX, first, 900)
	if got := f.storedPosition(t, f.itemX); got != before {
		t.Fatalf("old session wrote after a newer start on its verified alias: %d -> %d", before, got)
	}
	f.stopped(t, f.itemY, second, 95000)
	for _, id := range []string{f.itemX, f.itemY} {
		row, err := f.app.WatchStore.GetProgress(f.userID, id)
		if err != nil || row == nil || !row.Played {
			t.Fatalf("completion missing on alias %s: row=%v err=%v", id, row, err)
		}
	}
}

// R12 through the real user route: an explicit "mark played" on a series must
// reach the visible episodes, not only the container row the overlay never reads.
func TestContainerMarkPlayedAppliesToEpisodes(t *testing.T) {
	fixture := newProgressOwnerApp(t, progressOwnerUpstream(t))
	h := &episodeTestHarness{t: t, app: fixture.app, store: fixture.app.EpisodeInventory, idStore: fixture.app.IDStore, watch: fixture.app.WatchStore, client: fixture.app.Upstream.Clients()[0]}
	h.now = h.store.clock()
	series := countHarnessSeries(t, h, "series-1", []int{1, 2}, "season-1")

	response := doJSONRequest(t, fixture.handler, http.MethodPost, "/Users/"+fixture.userID+"/Items/"+series+"/UserData", map[string]any{"Played": true}, fixture.token)
	if response.Code != http.StatusNoContent && response.Code != http.StatusOK {
		t.Fatalf("mark-played: status=%d body=%s", response.Code, response.Body.String())
	}
	result := countSeries(t, h, fixture.userID, series)
	if !result.Known || result.Unplayed != 0 || result.Total != 2 {
		t.Fatalf("mark-played returned success but the visible episodes do not follow it: %+v", result)
	}

	// Unmarking is the same decision in the other direction.
	response = doJSONRequest(t, fixture.handler, http.MethodPost, "/Users/"+fixture.userID+"/Items/"+series+"/UserData", map[string]any{"Played": false}, fixture.token)
	if response.Code != http.StatusNoContent && response.Code != http.StatusOK {
		t.Fatalf("unmark-played: status=%d body=%s", response.Code, response.Body.String())
	}
	result = countSeries(t, h, fixture.userID, series)
	if !result.Known || result.Unplayed != 2 {
		t.Fatalf("unmark-played returned success but the episodes stay played: %+v", result)
	}
}
