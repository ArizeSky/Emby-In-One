package backend

import "time"

// mediaStreamReconnectGrace keeps a confirmed media delivery counted between
// short requests such as HLS segments or range reads. It uses the same window
// as the existing playback heartbeat so every capacity holder has one expiry
// contract.
const mediaStreamReconnectGrace = playbackHeartbeatTimeout

// mediaStreamSlot is one user+server capacity unit held by actual media
// delivery. It is separate from streamEntry because delivery has a different
// lifecycle: an open response keeps the unit counted regardless of session
// events, and a confirmed response keeps it for a short reconnect window after
// the last byte is written. activeCountLocked counts the union of session,
// handoff and media-delivery slots, so one user on one upstream still consumes
// one unit even when several of those paths are active together.
type mediaStreamSlot struct {
	ItemID       string
	LastActivity time.Time
	Confirmed    bool
	Refs         int
	// Retired marks delivery explicitly ended by a verified Stopped event. An
	// open response keeps counting until it closes, but no reconnect grace is
	// kept and stale activity can never revive the slot.
	Retired bool
}

func (s *mediaStreamSlot) live(now time.Time) bool {
	if s == nil {
		return false
	}
	if s.Refs > 0 {
		return true
	}
	if s.Retired {
		return false
	}
	return s.Confirmed && now.Before(s.LastActivity.Add(mediaStreamReconnectGrace))
}

// beginMediaStreamRead admits one actual media GET and returns its lease. The
// request is counted from admission through the end of the response so a slow
// or long-running transfer cannot lose its slot while it is still delivering
// bytes. A request that never delivers a byte is removed when its lease is
// released.
//
// maxConcurrent <= 0 is the limiter's untracked mode. Callers that want
// unlimited servers recorded in Current Playback pass playbackTrackingCap, just
// as the PlaybackInfo and handoff paths do.
func (l *PlaybackLimiter) beginMediaStreamRead(userID, serverID, itemID string, maxConcurrent int) (*mediaStreamReadLease, bool) {
	if l == nil || userID == "" || serverID == "" {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if maxConcurrent <= 0 {
		return &mediaStreamReadLease{limiter: l}, true
	}

	now := l.clockNow()
	key := streamKey{UserID: userID, ServerID: serverID}
	if slot := l.mediaStreams[key]; slot != nil {
		if !slot.live(now) {
			delete(l.mediaStreams, key)
		} else if slot.Retired {
			// A previous playback was explicitly stopped. Its still-open
			// response keeps occupying capacity, but this new request cannot
			// join or revive it.
			return nil, false
		} else {
			slot.Refs++
			slot.LastActivity = now
			if itemID != "" {
				slot.ItemID = itemID
			}
			return &mediaStreamReadLease{
				limiter: l,
				key:     key,
				slot:    slot,
				tracked: true,
			}, true
		}
	}

	// A live session unit or handoff link for this same user and upstream
	// already counts the one capacity unit. The delivery path joins it rather
	// than rejecting the account against its own occupation.
	session := l.dropExpiredLocked(key, now)
	handoff := l.liveHandoffLocked(key, now)
	if session == nil && handoff == nil && l.activeCountLocked(serverID, now) >= maxConcurrent {
		return nil, false
	}

	slot := &mediaStreamSlot{
		ItemID:       itemID,
		LastActivity: now,
		Refs:         1,
	}
	l.mediaStreams[key] = slot
	return &mediaStreamReadLease{
		limiter: l,
		key:     key,
		slot:    slot,
		tracked: true,
	}, true
}

// mediaStreamReadLease is one admitted media GET. Activity is called only after
// media data was written to the client; Release removes an unconfirmed attempt
// immediately or starts the reconnect grace for a confirmed one.
type mediaStreamReadLease struct {
	limiter  *PlaybackLimiter
	key      streamKey
	slot     *mediaStreamSlot
	tracked  bool
	released bool
}

// Activity records that this response delivered media data and refreshes its
// liveness. A stale lease can never touch a replacement slot.
func (l *mediaStreamReadLease) Activity() {
	if l == nil || l.limiter == nil || !l.tracked || l.released {
		return
	}
	l.limiter.mu.Lock()
	defer l.limiter.mu.Unlock()
	if l.limiter.mediaStreams[l.key] != l.slot || l.slot.Retired {
		return
	}
	l.slot.Confirmed = true
	l.slot.LastActivity = l.limiter.clockNow()
}

// Release ends this request's reference. It is idempotent and matches the exact
// slot acquired by this lease, so a late cancellation cannot remove a later
// request's occupation.
func (l *mediaStreamReadLease) Release() bool {
	if l == nil || l.limiter == nil || l.released {
		return false
	}
	l.released = true
	if !l.tracked {
		return true
	}
	l.limiter.mu.Lock()
	defer l.limiter.mu.Unlock()
	if l.limiter.mediaStreams[l.key] != l.slot {
		return false
	}
	if l.slot.Refs > 0 {
		l.slot.Refs--
	}
	if l.slot.Refs == 0 {
		if l.slot.Retired || !l.slot.Confirmed {
			delete(l.limiter.mediaStreams, l.key)
			return true
		}
		l.slot.LastActivity = l.limiter.clockNow()
	}
	return true
}

// retireMediaStreamLocked gives an explicitly ended playback no reconnect
// grace. Reads already in flight still hold the unit until their responses end.
// Callers hold l.mu.
func (l *PlaybackLimiter) retireMediaStreamLocked(key streamKey, itemID string) bool {
	slot := l.mediaStreams[key]
	if slot == nil {
		return false
	}
	if itemID != "" && slot.ItemID != "" && itemID != slot.ItemID {
		return false
	}
	slot.Retired = true
	if slot.Refs == 0 {
		delete(l.mediaStreams, key)
	}
	return true
}

// liveMediaStreamLocked reports whether actual delivery already counts this
// key. Other admission paths use it to join an existing unit instead of
// rejecting the same account against its own occupation. Callers hold l.mu.
func (l *PlaybackLimiter) liveMediaStreamLocked(key streamKey, now time.Time) *mediaStreamSlot {
	slot := l.mediaStreams[key]
	if slot == nil || !slot.live(now) {
		return nil
	}
	return slot
}

// pruneMediaStreamsLocked drops delivery slots whose reconnect grace elapsed.
// Callers hold l.mu.
func (l *PlaybackLimiter) pruneMediaStreamsLocked(now time.Time) {
	for key, slot := range l.mediaStreams {
		if !slot.live(now) {
			delete(l.mediaStreams, key)
		}
	}
}
