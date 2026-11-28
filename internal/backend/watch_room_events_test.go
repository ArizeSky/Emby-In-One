package backend

// Handler-level tests for the periodic re-validation of a live watch party SSE
// connection (execution ticket I2: continuous authorization). A library hidden or
// a parental ceiling tightened after the stream opened must remove the member on
// the next re-check tick, while the other members keep the room. The tests use
// the shared fake-upstream App.Handler fixture: no real upstream, browser or
// production server is involved.

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// watchRoomLiveStream opens the SSE connection for one member and consumes the
// initial snapshot, so a later read observes only re-validation effects.
func watchRoomLiveStream(t *testing.T, server *httptest.Server, token, roomID string) *watchRoomSSEReader {
	t.Helper()
	stream := openWatchRoomSSE(t, server.URL, token, roomID, "")
	if event, ok := stream.next(); !ok || event.event != "snapshot" {
		t.Fatalf("first SSE event = %#v, want snapshot", event)
	}
	return stream
}

// waitWatchRoomStreamClosed proves the handler itself ended the connection: a
// revoked member must not keep receiving room state after the re-check.
func waitWatchRoomStreamClosed(t *testing.T, stream *watchRoomSSEReader) {
	t.Helper()
	done := make(chan bool, 1)
	go func() {
		_, ok := stream.next()
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("expected the server to close the revoked member's stream")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("re-validation did not close the revoked member's stream")
	}
}

// assertWatchRoomMemberRemoved waits for the unified removal path to land: the
// removed member can no longer read the room, and the host's snapshot no longer
// lists it.
func assertWatchRoomMemberRemoved(t *testing.T, f *watchRoomFixture, hostToken, guestToken, roomID, guestMemberID string) {
	t.Helper()
	waitForCondition(t, 3*time.Second, func() bool {
		rr := doAuthJSON(t, f.handler, http.MethodGet, "/eio/watch/v1/Rooms/"+roomID, nil, guestToken)
		return rr.Code == http.StatusNotFound
	}, "removed member can no longer read the room")
	members, _ := f.roomSnapshot(t, hostToken, roomID)["members"].([]any)
	if len(members) != 1 {
		t.Fatalf("host snapshot members = %d, want only the host", len(members))
	}
	listed, _ := members[0].(map[string]any)
	if playbackStringField(listed, "memberId") == guestMemberID {
		t.Fatalf("removed member still listed in the host snapshot: %#v", listed)
	}
}

// TestWatchRoomSSERevalidateHiddenLibrary proves that hiding the frozen source's
// library while the guest's stream is open removes that guest on the next
// re-check, while the host keeps the room.
func TestWatchRoomSSERevalidateHiddenLibrary(t *testing.T) {
	withWatchRoomFixture(t, true, func(t *testing.T, f *watchRoomFixture) {
		server := httptest.NewServer(f.handler)
		t.Cleanup(server.Close)
		aliceToken, _ := f.createWatchRoomUser(t, "alice", nil)
		bobToken, bobID := f.createWatchRoomUser(t, "bob", nil)
		roomID, invite, _, _ := f.mustCreateRoom(t, aliceToken, f.itemA, f.srcA)
		bobMember, _ := f.mustJoinRoom(t, bobToken, roomID, invite)
		// Only the re-check period is shortened; the production default (20s)
		// stays untouched.
		f.app.watchRoomSSERevalidate = 25 * time.Millisecond

		stream := watchRoomLiveStream(t, server, bobToken, roomID)
		// The guest can still read the room before the policy change.
		if rr := doAuthJSON(t, f.handler, http.MethodGet, "/eio/watch/v1/Rooms/"+roomID, nil, bobToken); rr.Code != http.StatusOK {
			t.Fatalf("guest room read before tightening: status=%d body=%s", rr.Code, rr.Body.String())
		}

		hide := doAuthJSON(t, f.handler, http.MethodPut, "/admin/api/users/"+bobID,
			map[string]any{"hiddenLibraries": map[string]any{f.serverID: []string{"library-1"}}}, f.adminToken)
		if hide.Code != http.StatusOK {
			t.Fatalf("hide library for guest: status=%d body=%s", hide.Code, hide.Body.String())
		}

		waitWatchRoomStreamClosed(t, stream)
		assertWatchRoomMemberRemoved(t, f, aliceToken, bobToken, roomID, bobMember)
	})
}

// TestWatchRoomSSERevalidateParentalCeiling proves that lowering the guest's
// parental ceiling while the stream is open removes that guest on the next
// re-check. The request's parental session was captured when the stream opened,
// so this fails unless the re-check rebuilds it from the live user record.
func TestWatchRoomSSERevalidateParentalCeiling(t *testing.T) {
	withWatchRoomFixture(t, true, func(t *testing.T, f *watchRoomFixture) {
		server := httptest.NewServer(f.handler)
		t.Cleanup(server.Close)
		aliceToken, _ := f.createWatchRoomUser(t, "alice", nil)
		bobToken, bobID := f.createWatchRoomUser(t, "bob", nil)
		// Movie A is rated PG (score 5); the room is created before the ceiling
		// is tightened so join-time validation passes unrestricted.
		roomID, invite, _, _ := f.mustCreateRoom(t, aliceToken, f.itemA, f.srcA)
		bobMember, _ := f.mustJoinRoom(t, bobToken, roomID, invite)
		f.app.watchRoomSSERevalidate = 25 * time.Millisecond

		stream := watchRoomLiveStream(t, server, bobToken, roomID)

		tighten := doAuthJSON(t, f.handler, http.MethodPut, "/admin/api/users/"+bobID,
			map[string]any{"maxParentalRating": 1}, f.adminToken)
		if tighten.Code != http.StatusOK {
			t.Fatalf("tighten parental ceiling: status=%d body=%s", tighten.Code, tighten.Body.String())
		}

		waitWatchRoomStreamClosed(t, stream)
		assertWatchRoomMemberRemoved(t, f, aliceToken, bobToken, roomID, bobMember)
	})
}
