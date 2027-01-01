package backend

import (
	"sort"
	"time"
)

// Read-only view of the concurrent-playback capacity units for the admin panel.
//
// Snapshot never mutates limiter state: it does not prune expired units, does
// not touch heartbeats and does not resolve claims. Expired units are skipped
// in the result with the same liveness predicates capacity counting uses
// (streamEntry.expired, handoffSlot.live), so the panel shows exactly what
// activeCountLocked counts at that instant.
//
// Session identities (SessionId/PlaySessionId) and handoff link IDs are not
// exposed. The panel only needs to know whether a unit has a live claim, not
// the identifiers a client would use to act on it.

// playbackUnitState is the lifecycle phase of one session unit as shown to an
// administrator.
const (
	playbackUnitPlaying   = "playing"   // a live claim holds the unit
	playbackUnitReserved  = "reserved"  // PlaybackInfo reserved it; the attempt has not started
	playbackUnitTakeover  = "takeover"  // a new negotiation is pending while the previous attempt is carried
	playbackUnitUnclaimed = "unclaimed" // counted by heartbeat/stream touches without a live claim
)

// playbackUnitSnapshot describes one counted {user, server} capacity unit.
type playbackUnitSnapshot struct {
	UserID   string
	ServerID string
	// Session is set when a Web/native session unit is counted for the key.
	Session *playbackSessionUnitSnapshot
	// Handoff is set when an external-player link holds a live slot for the key.
	Handoff *playbackHandoffUnitSnapshot
	// MediaStream is set when actual media delivery is in flight or within its
	// reconnect grace for the key.
	MediaStream *playbackMediaStreamUnitSnapshot
}

type playbackSessionUnitSnapshot struct {
	ItemID        string
	State         string
	LastHeartbeat time.Time
	ExpiresAt     time.Time
}

type playbackHandoffUnitSnapshot struct {
	Confirmed    bool
	InFlight     int
	LastActivity time.Time
	// ExpiresAt is zero while reads are in flight: the slot stays counted until
	// the last read ends, then gets the reconnect grace.
	ExpiresAt time.Time
}

type playbackMediaStreamUnitSnapshot struct {
	ItemID       string
	Confirmed    bool
	InFlight     int
	LastActivity time.Time
	// ExpiresAt is zero while reads are in flight: the slot stays counted until
	// the last response ends, then gets the reconnect grace.
	ExpiresAt time.Time
}

// Snapshot returns the live capacity units at the limiter's current time,
// ordered by server then user. The returned values are copies.
func (l *PlaybackLimiter) Snapshot() ([]playbackUnitSnapshot, time.Time) {
	if l == nil {
		return nil, time.Now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clockNow()
	units := make(map[streamKey]*playbackUnitSnapshot)
	unitFor := func(key streamKey) *playbackUnitSnapshot {
		unit := units[key]
		if unit == nil {
			unit = &playbackUnitSnapshot{UserID: key.UserID, ServerID: key.ServerID}
			units[key] = unit
		}
		return unit
	}
	for key, entry := range l.streams {
		if entry == nil || entry.expired(now) {
			continue
		}
		unitFor(key).Session = &playbackSessionUnitSnapshot{
			ItemID:        entry.ItemID,
			State:         entry.adminState(now),
			LastHeartbeat: entry.LastHeartbeat,
			ExpiresAt:     entry.liveUntil(),
		}
	}
	for key, slot := range l.handoffs {
		if !slot.live(now) {
			continue
		}
		handoff := &playbackHandoffUnitSnapshot{
			Confirmed:    slot.Confirmed,
			InFlight:     slot.Refs,
			LastActivity: slot.LastActivity,
		}
		if slot.Refs == 0 {
			handoff.ExpiresAt = slot.LastActivity.Add(handoffReconnectGrace)
		}
		unitFor(key).Handoff = handoff
	}
	for key, slot := range l.mediaStreams {
		if !slot.live(now) {
			continue
		}
		mediaStream := &playbackMediaStreamUnitSnapshot{
			ItemID:       slot.ItemID,
			Confirmed:    slot.Confirmed,
			InFlight:     slot.Refs,
			LastActivity: slot.LastActivity,
		}
		if slot.Refs == 0 {
			mediaStream.ExpiresAt = slot.LastActivity.Add(mediaStreamReconnectGrace)
		}
		unitFor(key).MediaStream = mediaStream
	}
	result := make([]playbackUnitSnapshot, 0, len(units))
	for _, unit := range units {
		result = append(result, *unit)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].ServerID != result[j].ServerID {
			return result[i].ServerID < result[j].ServerID
		}
		return result[i].UserID < result[j].UserID
	})
	return result, now
}

// adminState classifies a live entry without changing it. Callers hold l.mu.
func (e *streamEntry) adminState(now time.Time) string {
	switch {
	case e.Reserved && now.Before(e.pendingUntil) && !e.carryHeartbeat.IsZero():
		return playbackUnitTakeover
	case e.Reserved:
		return playbackUnitReserved
	case e.liveClaim():
		return playbackUnitPlaying
	default:
		return playbackUnitUnclaimed
	}
}
