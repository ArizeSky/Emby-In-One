package backend

import (
	"testing"
)

// R1 acceptance: one refresh task's requesting-user set is shared by the queue
// goroutine (enqueue merges a second requester) and the refresh goroutine (which
// asks whether any of those users may still read the source). Every access goes
// through the task's own lock and the refresh iterates an immutable snapshot, so a
// long interleaving stays race-free. Run with -race:
//
//	go test -race -run '^TestEpisodeInventoryRefreshTaskUsersRaceFree$' ./internal/backend
func TestEpisodeInventoryRefreshTaskUsersRaceFree(t *testing.T) {
	h := newEpisodeTestHarness(t)
	refresher := newEpisodeInventoryRefresher(h.app)
	defer refresher.close()
	key := episodeInventoryKey{ServerID: h.client.ID, SeriesOriginalID: "series-1", ViewHash: h.viewHash()}
	task := &episodeInventoryRefreshTask{key: key}
	task.addUser("nonexistent")
	refresher.byKey[key.String()] = task

	start, done := make(chan struct{}), make(chan struct{})
	go func() {
		close(start)
		defer close(done)
		for i := 0; i < 5000; i++ {
			h.app.anyAllowedLocalUser(task.userSnapshot(), key.ServerID)
		}
	}()
	<-start
	for i := 0; i < 5000; i++ {
		refresher.enqueue("nonexistent", key)
	}
	<-done
}
