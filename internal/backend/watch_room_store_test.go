package backend

// Store-level tests for the watch party MVP. The clock is injected and advanced
// manually, so every scheduled transition, host grace window and expiry is
// deterministic; no test sleeps or touches a real upstream.

import (
	"strconv"
	"sync"
	"testing"
	"time"
)

type fakeWatchRoomClock struct {
	mu      sync.Mutex
	current time.Time
}

func (c *fakeWatchRoomClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *fakeWatchRoomClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.current = c.current.Add(d)
	c.mu.Unlock()
}

func newFakeWatchRoomClock() *fakeWatchRoomClock {
	return &fakeWatchRoomClock{current: time.Unix(1700000000, 0)}
}

func testWatchRoomSource() watchRoomSource {
	return watchRoomSource{
		VirtualItemID:        "vitem-a",
		VirtualMediaSourceID: "vsource-a",
		ServerID:             "srv-a",
		OriginalItemID:       "movie-a",
		OriginalSourceID:     "src-a",
		RuntimeTicks:         int64(3600 * 10000000),
		ItemName:             "Movie A",
		MediaSourceName:      "1080p",
	}
}

func testWatchRoomIdentity(userID string) watchRoomIdentity {
	return newWatchRoomIdentity(userID, userID, "token-"+userID)
}

func newTestWatchRoomStore(t *testing.T) (*watchRoomStore, *fakeWatchRoomClock) {
	t.Helper()
	clock := newFakeWatchRoomClock()
	store := newWatchRoomStoreWithClock(clock, func() bool { return true })
	t.Cleanup(store.Close)
	return store, clock
}

func mustCreateWatchRoom(t *testing.T, store *watchRoomStore, userID string) watchRoomCreateResult {
	t.Helper()
	result, err := store.Create(testWatchRoomIdentity(userID), testWatchRoomSource(), 5*10000000)
	if err != nil {
		t.Fatalf("create room for %q: %v", userID, err)
	}
	return result
}

func mustJoinWatchRoom(t *testing.T, store *watchRoomStore, result watchRoomCreateResult, userID string) watchRoomJoinResult {
	t.Helper()
	joined, err := store.Join(result.RoomID, result.Invite, testWatchRoomIdentity(userID), result.Snapshot.SourceEpoch)
	if err != nil {
		t.Fatalf("join room as %q: %v", userID, err)
	}
	return joined
}

// TestWatchRoomStoreInviteAndRejoin covers the short-lived invite, the
// idempotent same-session rejoin and the fact that a rejoin consumes no seat.
func TestWatchRoomStoreInviteAndRejoin(t *testing.T) {
	store, clock := newTestWatchRoomStore(t)
	owner := testWatchRoomIdentity("alice")
	created := mustCreateWatchRoom(t, store, "alice")
	if created.Invite == "" {
		t.Fatal("create returned no invite")
	}
	if created.Snapshot.Phase != "waiting" || created.Snapshot.Revision == 0 {
		t.Fatalf("unexpected initial snapshot: %#v", created.Snapshot)
	}
	if created.Snapshot.Item.ItemID != "vitem-a" || created.Snapshot.Item.MediaSourceID != "vsource-a" {
		t.Fatalf("snapshot item = %#v", created.Snapshot.Item)
	}
	if _, err := store.Join(created.RoomID, "wrong-invite", testWatchRoomIdentity("bob"), created.Snapshot.SourceEpoch); err != errWatchRoomInviteInvalid {
		t.Fatalf("wrong invite error = %v, want invite invalid", err)
	}
	guest := mustJoinWatchRoom(t, store, created, "bob")
	rejoined, err := store.Join(created.RoomID, created.Invite, testWatchRoomIdentity("bob"), created.Snapshot.SourceEpoch)
	if err != nil {
		t.Fatalf("rejoin: %v", err)
	}
	if rejoined.MemberID != guest.MemberID {
		t.Fatalf("rejoin member = %q, want %q", rejoined.MemberID, guest.MemberID)
	}
	if len(rejoined.Snapshot.Members) != 2 {
		t.Fatalf("rejoin added a member: %#v", rejoined.Snapshot.Members)
	}

	// The invite is short-lived: a later account cannot use it.
	clock.Advance(watchRoomInviteTTL + time.Second)
	if _, err := store.Join(created.RoomID, created.Invite, testWatchRoomIdentity("carol"), created.Snapshot.SourceEpoch); err != errWatchRoomInviteInvalid {
		t.Fatalf("expired invite error = %v, want invite invalid", err)
	}
	// The owner's identity still sees the room; a stranger does not.
	if _, err := store.Snapshot(created.RoomID, owner); err != nil {
		t.Fatalf("owner snapshot: %v", err)
	}
	if _, err := store.Snapshot(created.RoomID, testWatchRoomIdentity("mallory")); err != errWatchRoomNotFound {
		t.Fatalf("stranger snapshot error = %v, want not found", err)
	}
}

// TestWatchRoomStoreCapacity covers per-room members, the one-room-per-account
// rule and the global room cap.
func TestWatchRoomStoreCapacity(t *testing.T) {
	store, _ := newTestWatchRoomStore(t)
	created := mustCreateWatchRoom(t, store, "alice")
	// The host counts as one of the eight seats.
	for i := 0; i < watchRoomMaxMembers-1; i++ {
		mustJoinWatchRoom(t, store, created, "guest-"+intString(i))
	}
	if _, err := store.Join(created.RoomID, created.Invite, testWatchRoomIdentity("overflow"), created.Snapshot.SourceEpoch); err != errWatchRoomMemberCapacity {
		t.Fatalf("ninth member error = %v, want member capacity", err)
	}
	// An account already in a room cannot join another one.
	second := mustCreateWatchRoom(t, store, "dave")
	if _, err := store.Join(second.RoomID, second.Invite, testWatchRoomIdentity("guest-0"), second.Snapshot.SourceEpoch); err != errWatchRoomAlreadyInRoom {
		t.Fatalf("second-room join error = %v, want already-in-room", err)
	}
	// The global cap is 128 rooms; the two rooms above count.
	for i := 2; i < watchRoomMaxRooms; i++ {
		mustCreateWatchRoom(t, store, "owner-"+intString(i))
	}
	if _, err := store.Create(testWatchRoomIdentity("late"), testWatchRoomSource(), 0); err != errWatchRoomCapacity {
		t.Fatalf("room overflow error = %v, want capacity", err)
	}
}

// TestWatchRoomStoreStaleSource rejects readiness of an attempt belonging to a
// previous source epoch while accepting the current one.
func TestWatchRoomStoreStaleSource(t *testing.T) {
	store, _ := newTestWatchRoomStore(t)
	created := mustCreateWatchRoom(t, store, "alice")
	owner := testWatchRoomIdentity("alice")
	mustJoinWatchRoom(t, store, created, "bob")
	if _, err := store.SetReady(created.RoomID, owner, created.Snapshot.SourceEpoch, "attempt-old", true); err != nil {
		t.Fatalf("ready on current epoch: %v", err)
	}
	next := testWatchRoomSource()
	next.VirtualMediaSourceID = "vsource-b"
	next.OriginalSourceID = "src-b"
	relocked, err := store.relockSource(created.RoomID, owner, next)
	if err != nil {
		t.Fatalf("relock source: %v", err)
	}
	if relocked.SourceEpoch != created.Snapshot.SourceEpoch+1 {
		t.Fatalf("source epoch = %d, want %d", relocked.SourceEpoch, created.Snapshot.SourceEpoch+1)
	}
	for _, member := range relocked.Members {
		if member.Ready {
			t.Fatalf("member stayed ready across source epoch: %#v", member)
		}
	}
	readyCtx, err := store.ReadyContext(created.RoomID, owner)
	if err != nil {
		t.Fatalf("ready context: %v", err)
	}
	if readyCtx.SourceEpoch != relocked.SourceEpoch || readyCtx.Source.OriginalSourceID != "src-b" {
		t.Fatalf("ready context = %#v", readyCtx)
	}
	if _, err := store.SetReady(created.RoomID, owner, created.Snapshot.SourceEpoch, "attempt-old", true); err != errWatchRoomStaleSource {
		t.Fatalf("stale ready error = %v, want stale source", err)
	}
	if _, err := store.SetReady(created.RoomID, owner, readyCtx.SourceEpoch, "attempt-new", true); err != nil {
		t.Fatalf("ready on new epoch: %v", err)
	}
}

// TestWatchRoomStoreReadyGateSchedulesPlay covers the all-online-ready gate, the
// 1000ms lead, the revision-guarded commit and the withdrawal when a member
// un-readies before the transition.
func TestWatchRoomStoreReadyGateSchedulesPlay(t *testing.T) {
	store, clock := newTestWatchRoomStore(t)
	created := mustCreateWatchRoom(t, store, "alice")
	owner := testWatchRoomIdentity("alice")
	guestID := "bob"
	mustJoinWatchRoom(t, store, created, guestID)
	guest := testWatchRoomIdentity(guestID)
	if snapshot, err := store.SetReady(created.RoomID, owner, created.Snapshot.SourceEpoch, "attempt-host", true); err != nil {
		t.Fatalf("host ready: %v", err)
	} else if snapshot.Pending != nil {
		t.Fatalf("play scheduled before everyone is ready: %#v", snapshot.Pending)
	}
	snapshot, err := store.SetReady(created.RoomID, guest, created.Snapshot.SourceEpoch, "attempt-guest", true)
	if err != nil {
		t.Fatalf("guest ready: %v", err)
	}
	if snapshot.Pending == nil || snapshot.Pending.Kind != "play" {
		t.Fatalf("no scheduled play: %#v", snapshot.Pending)
	}
	lead := snapshot.Pending.AtServerTimeMs - clock.Now().UnixMilli()
	if lead != watchRoomPlayLeadMs {
		t.Fatalf("play lead = %dms, want %dms", lead, watchRoomPlayLeadMs)
	}
	clock.Advance(time.Duration(watchRoomPlayLeadMs-1) * time.Millisecond)
	store.reap()
	live, err := store.Snapshot(created.RoomID, owner)
	if err != nil {
		t.Fatalf("snapshot before commit: %v", err)
	}
	if live.Phase == "playing" {
		t.Fatal("play committed before its scheduled server time")
	}
	clock.Advance(2 * time.Millisecond)
	store.reap()
	live, err = store.Snapshot(created.RoomID, owner)
	if err != nil {
		t.Fatalf("snapshot after commit: %v", err)
	}
	if live.Phase != "playing" || !live.Timeline.Playing {
		t.Fatalf("room did not enter playing: %#v", live)
	}
	if live.Pending != nil {
		t.Fatalf("pending transition survived commit: %#v", live.Pending)
	}
	clock.Advance(2 * time.Second)
	live, err = store.Snapshot(created.RoomID, owner)
	if err != nil {
		t.Fatalf("snapshot while playing: %v", err)
	}
	// 5s initial position + ~2s elapsed.
	want := int64(5*10000000 + 2*10000000 - 10000)
	got := live.Timeline.PositionTicks
	if got < want-200000 || got > want+200000 {
		t.Fatalf("playing position = %d, want ~%d", got, want)
	}

	// A second room: an un-ready member withdraws the booked play.
	second := mustCreateWatchRoom(t, store, "carol")
	mustJoinWatchRoom(t, store, second, "dan")
	if _, err := store.SetReady(second.RoomID, testWatchRoomIdentity("carol"), second.Snapshot.SourceEpoch, "a1", true); err != nil {
		t.Fatalf("second host ready: %v", err)
	}
	scheduled, err := store.SetReady(second.RoomID, testWatchRoomIdentity("dan"), second.Snapshot.SourceEpoch, "a2", true)
	if err != nil || scheduled.Pending == nil {
		t.Fatalf("second play schedule: pending=%#v err=%v", scheduled.Pending, err)
	}
	withdrawn, err := store.SetReady(second.RoomID, testWatchRoomIdentity("dan"), second.Snapshot.SourceEpoch, "", false)
	if err != nil {
		t.Fatalf("guest un-ready: %v", err)
	}
	if withdrawn.Pending != nil {
		t.Fatalf("withdrawn room kept a booked transition: %#v", withdrawn.Pending)
	}
	clock.Advance(time.Second)
	store.reap()
	after, err := store.Snapshot(second.RoomID, testWatchRoomIdentity("carol"))
	if err != nil {
		t.Fatalf("withdrawn snapshot: %v", err)
	}
	if after.Phase == "playing" {
		t.Fatal("withdrawn transition still committed")
	}
}

// TestWatchRoomStoreCommandIdempotency covers the finite commandId cache, stale
// revisions, clamped seek targets and the revision-guarded commit of a pause.
func TestWatchRoomStoreCommandIdempotency(t *testing.T) {
	store, clock := newTestWatchRoomStore(t)
	created := mustCreateWatchRoom(t, store, "alice")
	owner := testWatchRoomIdentity("alice")
	mustJoinWatchRoom(t, store, created, "bob")
	guest := testWatchRoomIdentity("bob")
	if _, err := store.SetReady(created.RoomID, owner, created.Snapshot.SourceEpoch, "a-host", true); err != nil {
		t.Fatalf("host ready: %v", err)
	}
	// Guest not ready: a Play command is rejected with the retryable conflict and
	// does not consume the command id.
	current, err := store.Snapshot(created.RoomID, owner)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if current.Pending != nil {
		t.Fatalf("play already scheduled: %#v", current.Pending)
	}
	if _, err := store.Command(created.RoomID, owner, current.Revision, "cmd-play-1", "play", 0); err != errWatchRoomMemberNotReady {
		t.Fatalf("play before ready error = %v, want member-not-ready", err)
	}
	// A waiting-room seek moves the paused anchor immediately (no engine is
	// playing yet) and the target is clamped to the runtime.
	seeked, err := store.Command(created.RoomID, owner, current.Revision, "cmd-seek-1", "seek", 3600*10000000*2)
	if err != nil {
		t.Fatalf("waiting seek: %v", err)
	}
	if seeked.Timeline.PositionTicks != 3600*10000000 {
		t.Fatalf("seek target not clamped to runtime: %d", seeked.Timeline.PositionTicks)
	}
	replayed, err := store.Command(created.RoomID, owner, current.Revision, "cmd-seek-1", "seek", 3600*10000000*2)
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if replayed.Revision != seeked.Revision {
		t.Fatalf("idempotent replay advanced revision: %d → %d", seeked.Revision, replayed.Revision)
	}
	if _, err := store.Command(created.RoomID, owner, seeked.Revision, "cmd-seek-1", "seek", 1); err != errWatchRoomCommandConflict {
		t.Fatalf("different content for same command id error = %v, want conflict", err)
	}
	if _, err := store.Command(created.RoomID, owner, seeked.Revision-1, "cmd-seek-2", "seek", 1); err != errWatchRoomStaleRevision {
		t.Fatalf("stale revision error = %v, want stale revision", err)
	}
	// Everyone ready: the play transition is booked, then committed after the
	// lead; only then is the pause a real transport command.
	if _, err := store.SetReady(created.RoomID, guest, created.Snapshot.SourceEpoch, "a-guest", true); err != nil {
		t.Fatalf("guest ready: %v", err)
	}
	clock.Advance(time.Duration(watchRoomPlayLeadMs) * time.Millisecond)
	store.reap()
	playing, err := store.Snapshot(created.RoomID, owner)
	if err != nil || playing.Phase != "playing" {
		t.Fatalf("room not playing: phase=%q err=%v", playing.Phase, err)
	}
	pausedCmd, err := store.Command(created.RoomID, owner, playing.Revision, "cmd-pause-1", "pause", 0)
	if err != nil {
		t.Fatalf("host pause: %v", err)
	}
	if pausedCmd.Pending == nil || pausedCmd.Pending.Kind != "pause" {
		t.Fatalf("pause not scheduled: %#v", pausedCmd.Pending)
	}
	clock.Advance(time.Duration(watchRoomPauseLeadMs) * time.Millisecond)
	store.reap()
	paused, err := store.Snapshot(created.RoomID, owner)
	if err != nil {
		t.Fatalf("paused snapshot: %v", err)
	}
	if paused.Timeline.Playing || paused.Phase != "paused" {
		t.Fatalf("pause did not commit: %#v", paused)
	}
}

// TestWatchRoomStoreHostGrace covers the 30s reconnect window and the close that
// follows an expired window.
func TestWatchRoomStoreHostGrace(t *testing.T) {
	store, clock := newTestWatchRoomStore(t)
	created := mustCreateWatchRoom(t, store, "alice")
	owner := testWatchRoomIdentity("alice")
	mustJoinWatchRoom(t, store, created, "bob")
	subscription, err := store.AttachSubscriber(created.RoomID, owner, 0)
	if err != nil {
		t.Fatalf("attach host: %v", err)
	}
	if len(subscription.Snapshot) == 0 {
		t.Fatal("first subscription carried no snapshot")
	}
	subscription.Detach()
	grace, err := store.Snapshot(created.RoomID, owner)
	if err != nil {
		t.Fatalf("snapshot during grace: %v", err)
	}
	if grace.Phase != "paused" || grace.Timeline.Playing {
		t.Fatalf("host loss did not pause the room: %#v", grace)
	}
	if grace.HostGraceDeadlineServerTimeMs == 0 {
		t.Fatal("host grace deadline missing")
	}
	// Reconnect inside the window keeps the room alive at the paused anchor.
	clock.Advance(10 * time.Second)
	reconnected, err := store.AttachSubscriber(created.RoomID, owner, 0)
	if err != nil {
		t.Fatalf("host reconnect: %v", err)
	}
	back, err := store.Snapshot(created.RoomID, owner)
	if err != nil {
		t.Fatalf("snapshot after reconnect: %v", err)
	}
	if back.HostGraceDeadlineServerTimeMs != 0 {
		t.Fatalf("host grace not lifted on reconnect: %#v", back)
	}
	reconnected.Detach()
	clock.Advance(watchRoomHostGrace - time.Second)
	store.reap()
	if _, err := store.Snapshot(created.RoomID, owner); err != nil {
		t.Fatalf("room closed before the grace window expired: %v", err)
	}
	clock.Advance(2 * time.Second)
	store.reap()
	if _, err := store.Snapshot(created.RoomID, owner); err != errWatchRoomNotFound {
		t.Fatalf("expired host grace left the room open: %v", err)
	}
}

// TestWatchRoomStoreLeaveAndClose covers the unified removal path: a guest leave
// keeps the room, a host leave closes it, and stale identities see nothing.
func TestWatchRoomStoreLeaveAndClose(t *testing.T) {
	store, _ := newTestWatchRoomStore(t)
	created := mustCreateWatchRoom(t, store, "alice")
	owner := testWatchRoomIdentity("alice")
	mustJoinWatchRoom(t, store, created, "bob")
	if err := store.RemoveMember(created.RoomID, testWatchRoomIdentity("bob")); err != nil {
		t.Fatalf("guest leave: %v", err)
	}
	if alert, err := store.Snapshot(created.RoomID, owner); err != nil {
		t.Fatalf("owner snapshot after guest leave: %v", err)
	} else if len(alert.Members) != 1 {
		t.Fatalf("guest leave left %d members", len(alert.Members))
	}
	if err := store.RemoveMember(created.RoomID, testWatchRoomIdentity("bob")); err != errWatchRoomNotFound {
		t.Fatalf("repeated guest leave error = %v, want not found", err)
	}
	if err := store.CloseRoom(created.RoomID, testWatchRoomIdentity("bob")); err != errWatchRoomNotFound {
		t.Fatalf("non-member close error = %v, want not found", err)
	}
	if err := store.CloseRoom(created.RoomID, owner); err != nil {
		t.Fatalf("host close: %v", err)
	}
	if _, err := store.Snapshot(created.RoomID, owner); err != errWatchRoomNotFound {
		t.Fatalf("closed room snapshot error = %v, want not found", err)
	}
}

// TestWatchRoomStoreSlowSubscriber covers the bounded queue: a subscriber that
// falls behind is dropped (channel closed) instead of blocking the room, and its
// member connection reference is released.
func TestWatchRoomStoreSlowSubscriber(t *testing.T) {
	store, _ := newTestWatchRoomStore(t)
	created := mustCreateWatchRoom(t, store, "alice")
	owner := testWatchRoomIdentity("alice")
	subscription, err := store.AttachSubscriber(created.RoomID, owner, 0)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	for i := 0; i < watchRoomSubscriberQueue+8; i++ {
		_, _ = store.SetReady(created.RoomID, owner, created.Snapshot.SourceEpoch, "attempt-"+intString(i), i%2 == 0)
	}
	drained := 0
	for range subscription.Events {
		drained++
		if drained > watchRoomSubscriberQueue+8 {
			t.Fatal("dropped subscriber still receives events")
		}
	}
	if drained != watchRoomSubscriberQueue {
		t.Fatalf("drained %d queued events, want %d", drained, watchRoomSubscriberQueue)
	}
	// The dropped host connection counts as disconnected: the room paused.
	paused, err := store.Snapshot(created.RoomID, owner)
	if err != nil {
		t.Fatalf("snapshot after slow drop: %v", err)
	}
	if paused.Timeline.Playing {
		t.Fatalf("room kept playing after the host connection was dropped: %#v", paused.Timeline)
	}
}

func intString(value int) string { return strconv.Itoa(value) }
