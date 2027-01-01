package backend

import "time"

// Handoff concurrency slots (plan §A1).
//
// The external-player flow shares the existing concurrent-playback capacity with
// the Web and native protocols. Capacity is still counted per {userID, serverID}
// — one unit means one user playing on one upstream — so a user who switches from
// the Web player to an external player does not consume two units, and other
// users still see the unit while the external player holds it.
//
// A handoff slot is stored separately from a stream unit because its lifecycle is
// different: it is claimed by an HTTP GET before the upstream is opened
// (pre-occupation), confirmed only once a readable media response exists, and
// kept for a short reconnect grace after the last GET instead of being driven by
// Sessions heartbeats. `activeCountLocked` counts the union of the two key sets,
// so the same key is never counted twice.
const handoffReconnectGrace = playbackHeartbeatTimeout

// handoffSlot is one user+server capacity unit held by an active handoff link.
//
// HandoffID is the sole holder: several range requests of the same link share
// it, while another link on the same user and server is rejected with 429. Refs
// counts the in-flight GETs; a confirmed slot whose last GET ended survives for
// handoffReconnectGrace so a player can resume after a short network drop.
//
// Retired marks a slot whose link was explicitly revoked. It keeps counting only
// while range reads are still in flight; the last Release drops it without the
// reconnect grace, and Confirm/Touch never revive it, so a revoked link cannot
// be resumed by a player that reconnects after the revocation.
type handoffSlot struct {
	HandoffID    string
	LastActivity time.Time
	Confirmed    bool
	Refs         int
	Retired      bool
}

// live reports whether the slot still occupies capacity. An unconfirmed slot
// with no in-flight reference is released immediately: no media ever played, so
// the failed attempt must not keep the unit. A retired slot with no in-flight
// read is gone: revoked links get no reconnect grace.
func (s *handoffSlot) live(now time.Time) bool {
	if s == nil {
		return false
	}
	if s.Refs > 0 {
		return true
	}
	if s.Retired || !s.Confirmed {
		return false
	}
	return now.Sub(s.LastActivity) < handoffReconnectGrace
}

// beginHandoffRead claims or reuses the capacity unit of one handoff link before
// the upstream request is opened. It returns a lease that belongs to this read
// only; another link on the same user and server is refused while the holder is
// live. maxConcurrent <= 0 keeps the documented exemption (admin or no limit) and
// returns an untracked lease.
func (l *PlaybackLimiter) beginHandoffRead(key streamKey, handoffID string, maxConcurrent int) (*handoffReadLease, bool) {
	if l == nil || handoffID == "" {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	l.pruneHandoffsLocked(now)
	if maxConcurrent <= 0 {
		return &handoffReadLease{limiter: l, key: key, handoffID: handoffID}, true
	}
	if slot := l.handoffs[key]; slot != nil {
		if slot.HandoffID != handoffID {
			// Another link of this user and server already holds the unit.
			return nil, false
		}
		if slot.Retired {
			// The link behind this slot was revoked. Hand the request to the
			// ticket store for the terminal error instead of claiming capacity or
			// touching the retired slot; an in-flight read of the revoked link is
			// still counted by its own lease.
			return &handoffReadLease{limiter: l, key: key, handoffID: handoffID}, true
		}
		slot.Refs++
		slot.LastActivity = now
		return &handoffReadLease{limiter: l, key: key, handoffID: handoffID, slot: slot, tracked: true}, true
	}
	// No handoff slot: an existing stream unit for this key is already counted, so
	// the handoff reuses that unit instead of adding one. Only a key with no unit
	// at all has to pass the capacity check.
	stream := l.dropExpiredLocked(key, now)
	mediaStream := l.liveMediaStreamLocked(key, now)
	if stream == nil && mediaStream == nil && l.activeCountLocked(key.ServerID, now) >= maxConcurrent {
		return nil, false
	}
	slot := &handoffSlot{HandoffID: handoffID, LastActivity: now, Refs: 1}
	l.handoffs[key] = slot
	return &handoffReadLease{limiter: l, key: key, handoffID: handoffID, slot: slot, tracked: true}, true
}

// revokeHandoff retires the capacity slot of one explicitly revoked link. The
// slot is matched by the same streamKey and HandoffID; a request that names the
// previous link's id after the slot was replaced is a no-op. In-flight reads keep
// counting while they run, but the last Release drops the retired slot at once
// (no reconnect grace) and Confirm/Touch can never bring it back. This is what
// releases the unit after a revoke without disturbing the concurrent Web player
// unit or another link's slot.
func (l *PlaybackLimiter) revokeHandoff(key streamKey, handoffID string) bool {
	if l == nil || handoffID == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	slot := l.handoffs[key]
	if slot == nil || slot.HandoffID != handoffID {
		return false
	}
	slot.Retired = true
	if slot.Refs == 0 {
		delete(l.handoffs, key)
	}
	return true
}

// pruneHandoffsLocked drops slots whose reconnect grace elapsed. Callers hold
// l.mu.
func (l *PlaybackLimiter) pruneHandoffsLocked(now time.Time) {
	for key, slot := range l.handoffs {
		if slot.live(now) {
			continue
		}
		delete(l.handoffs, key)
	}
}

// liveHandoffLocked returns the live handoff slot of key, if any. Callers hold
// l.mu.
func (l *PlaybackLimiter) liveHandoffLocked(key streamKey, now time.Time) *handoffSlot {
	slot := l.handoffs[key]
	if slot == nil || !slot.live(now) {
		return nil
	}
	return slot
}

// handoffReadLease is the per-read capacity reference. Its terminal operations
// verify the exact slot they acquired, so a late failure, cancellation or finish
// cannot delete another request's or the next link's occupation.
type handoffReadLease struct {
	limiter   *PlaybackLimiter
	key       streamKey
	handoffID string
	slot      *handoffSlot
	tracked   bool
	released  bool
}

// Confirm records that a readable media response was obtained. Only a confirmed
// slot survives the last GET (for the reconnect grace); an unconfirmed slot is
// released as soon as the last attempt ends.
func (l *handoffReadLease) Confirm() {
	if l == nil || !l.tracked || l.released {
		return
	}
	l.limiter.mu.Lock()
	defer l.limiter.mu.Unlock()
	if l.limiter.handoffs[l.key] != l.slot || l.slot.Retired {
		return
	}
	l.slot.Confirmed = true
	l.slot.LastActivity = time.Now()
}

// Touch refreshes throttled transfer activity so a long read keeps its capacity
// and its reconnect grace. A retired slot is never renewed.
func (l *handoffReadLease) Touch() {
	if l == nil || !l.tracked || l.released {
		return
	}
	l.limiter.mu.Lock()
	defer l.limiter.mu.Unlock()
	if l.limiter.handoffs[l.key] != l.slot || l.slot.Retired {
		return
	}
	l.slot.LastActivity = time.Now()
}

// Release ends this read reference. The lease is a no-op after the first call.
func (l *handoffReadLease) Release() bool {
	if l == nil || l.limiter == nil || l.released {
		return false
	}
	l.released = true
	if !l.tracked {
		return true
	}
	l.limiter.mu.Lock()
	defer l.limiter.mu.Unlock()
	// A stale lease must never mutate a slot it no longer owns: the slot may have
	// expired and been replaced by another link of the same user and server.
	if l.limiter.handoffs[l.key] != l.slot {
		return false
	}
	if l.slot.Refs > 0 {
		l.slot.Refs--
	}
	if l.slot.Refs == 0 {
		// A retired slot ends with its last in-flight read: no reconnect grace.
		if l.slot.Retired || !l.slot.Confirmed {
			delete(l.limiter.handoffs, l.key)
			return true
		}
		l.slot.LastActivity = time.Now()
	}
	return true
}
