package backend

// Watch party event bus: the bounded per-room replay ring, the per-connection
// send queue and the subscription lifecycle. The HTTP SSE handler
// (watch_room_events.go) only turns these events into frames; all mutations stay
// under watchRoomStore.mu.

import (
	"encoding/json"
)

func (r *watchRoom) eventWindowStart() uint64 {
	if r.eventSeq < watchRoomEventRing {
		return 1
	}
	return r.eventSeq - watchRoomEventRing + 1
}

// watchRoomEvent is one serialized entry of the bounded replay ring. The data
// is immutable once published, so a replay cannot race a later mutation.
type watchRoomEvent struct {
	Seq  uint64
	Type string
	Data []byte
}

// Event type names are the frozen SSE contract.
const (
	watchRoomEventSnapshot   = "snapshot"
	watchRoomEventTransition = "transition"
	watchRoomEventMember     = "member"
	watchRoomEventClosed     = "closed"
)

// watchRoomSubscriber is one attached SSE connection. ch and done are closed by
// the store (under its lock); the handler only reads them.
type watchRoomSubscriber struct {
	memberID string
	ch       chan watchRoomEvent
	done     chan struct{}
	removed  bool
	lastSeq  uint64
}

// publishLocked appends one event to the replay ring and fans it out. A slow
// subscriber is dropped instead of blocking the room; it reconnects and gets a
// snapshot/replay.
func (s *watchRoomStore) publishLocked(room *watchRoom, eventType string, extra map[string]any) {
	nowMs := s.nowMs()
	room.eventSeq++
	payload := map[string]any{
		"type":         eventType,
		"eventSeq":     room.eventSeq,
		"roomId":       room.id,
		"revision":     room.revision,
		"sourceEpoch":  room.sourceEpoch,
		"serverTimeMs": nowMs,
		"snapshot":     room.snapshot(s.bootID, nowMs),
	}
	for key, value := range extra {
		payload[key] = value
	}
	data, err := json.Marshal(payload)
	if err != nil {
		// The payload only holds basic types; a marshal failure is a
		// programming error and must not take the room down.
		data = []byte(`{"type":"error"}`)
	}
	event := watchRoomEvent{Seq: room.eventSeq, Type: eventType, Data: data}
	room.events = append(room.events, event)
	if len(room.events) > watchRoomEventRing {
		room.events = room.events[len(room.events)-watchRoomEventRing:]
	}
	var dropped []*watchRoomSubscriber
	for sub := range room.subscribers {
		select {
		case sub.ch <- event:
		default:
			s.dropSubscriberLocked(room, sub)
			dropped = append(dropped, sub)
		}
	}
	// Slow-consumer teardown happens after the fan-out: the member-disconnect
	// event it may publish has a later sequence than the event just delivered,
	// so a remaining client never sees them out of order.
	for _, sub := range dropped {
		s.noteConnectionClosedLocked(room, sub.memberID, "slow-consumer", nowMs)
	}
}

// dropSubscriberLocked removes a connection reference. The channel is closed so
// the SSE handler leaves its loop; a later detach is a no-op.
func (s *watchRoomStore) dropSubscriberLocked(room *watchRoom, sub *watchRoomSubscriber) {
	if sub.removed {
		return
	}
	sub.removed = true
	delete(room.subscribers, sub)
	close(sub.ch)
	close(sub.done)
}

// AttachSubscriber registers one SSE connection. Replay and registration happen
// in the same lock, so no event can slide between the snapshot and the live
// stream. requestedSeq is the client's Last-Event-ID (0 when absent).
func (s *watchRoomStore) AttachSubscriber(roomID string, identity watchRoomIdentity, requestedSeq uint64) (watchRoomSubscription, error) {
	if !s.isEnabled() {
		return watchRoomSubscription{}, errWatchRoomDisabled
	}
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	room, member, err := s.memberRoomLocked(roomID, identity)
	if err != nil {
		return watchRoomSubscription{}, err
	}
	member.Connections++
	member.LastSeenMs = nowMs
	s.revalidateGateLocked(room, nowMs)
	room.lastActivityMs = nowMs
	if member.Owner && room.hostGraceUntilMs > 0 {
		// The host came back inside the grace window: keep the paused anchor and
		// lift the deadline. The host can then resume with an explicit Play.
		room.hostGraceUntilMs = 0
		room.revision++
		s.publishLocked(room, watchRoomEventMember, map[string]any{"member": room.memberDTO(member), "reason": "host-reconnected"})
	}
	windowStart := room.eventWindowStart()
	sub := &watchRoomSubscriber{memberID: member.ID, ch: make(chan watchRoomEvent, watchRoomSubscriberQueue), done: make(chan struct{})}
	subscription := watchRoomSubscription{
		MemberID: member.ID,
		Events:   sub.ch,
		Done:     sub.done,
		BootID:   s.bootID,
		server:   s,
		roomID:   room.id,
		sub:      sub,
	}
	switch {
	case requestedSeq == 0:
		// No Last-Event-ID: the client has no state, hand it a snapshot first.
		subscription.Snapshot = room.snapshotEventData(s.bootID, nowMs)
		sub.lastSeq = room.eventSeq
	case requestedSeq > room.eventSeq:
		// A sequence from a previous process (boot ID changed) or a client clock
		// artefact: it cannot be positioned in this room's stream.
		subscription.Snapshot = room.snapshotEventData(s.bootID, nowMs)
		sub.lastSeq = room.eventSeq
	case requestedSeq+1 < windowStart:
		// The gap is outside the bounded replay window.
		subscription.Snapshot = room.snapshotEventData(s.bootID, nowMs)
		sub.lastSeq = room.eventSeq
	default:
		for _, event := range room.events {
			if event.Seq > requestedSeq {
				subscription.Replay = append(subscription.Replay, event)
				sub.lastSeq = event.Seq
			}
		}
	}
	// LastSeq is the sequence the handler has already accounted for: the
	// synthetic snapshot id, or the last replayed event id.
	subscription.LastSeq = sub.lastSeq
	room.subscribers[sub] = struct{}{}
	return subscription, nil
}

// watchRoomSubscription is one live SSE attachment. Snapshot, when set, is the
// synthetic snapshot event the handler must write before Events.
type watchRoomSubscription struct {
	MemberID string
	LastSeq  uint64
	Snapshot json.RawMessage
	Replay   []watchRoomEvent
	Events   <-chan watchRoomEvent
	Done     <-chan struct{}
	BootID   string

	server *watchRoomStore
	roomID string
	sub    *watchRoomSubscriber
}

// Detach removes the connection reference and updates the member's online state.
// It is idempotent: a connection already dropped by the store does nothing.
func (s *watchRoomSubscription) Detach() {
	if s == nil || s.server == nil {
		return
	}
	s.server.detachSubscriber(s.roomID, s.sub)
}

func (s *watchRoomStore) detachSubscriber(roomID string, sub *watchRoomSubscriber) {
	if sub == nil {
		return
	}
	nowMs := s.nowMs()
	s.mu.Lock()
	defer s.mu.Unlock()
	if sub.removed {
		return
	}
	room := s.rooms[roomID]
	if room == nil {
		// The room is already gone; only the channel still needs closing so the
		// handler can leave its loop.
		sub.removed = true
		close(sub.ch)
		close(sub.done)
		return
	}
	s.dropSubscriberLocked(room, sub)
	room.lastActivityMs = nowMs
	s.noteConnectionClosedLocked(room, sub.memberID, "disconnected", nowMs)
}

// noteConnectionClosedLocked updates the member after one connection reference
// went away. A member that is no longer online is no longer ready: its buffered
// attempt may be gone, and the readiness gate must not keep a booked Play alive.
// A host that loses its last connection pauses the room at the same anchor.
func (s *watchRoomStore) noteConnectionClosedLocked(room *watchRoom, memberID, reason string, nowMs int64) {
	member := room.members[memberID]
	if member == nil {
		return
	}
	if member.Connections > 0 {
		member.Connections--
	}
	member.LastSeenMs = nowMs
	room.lastActivityMs = nowMs
	if member.Connections > 0 {
		return
	}
	member.Ready = false
	member.AttemptID = ""
	room.revision++
	s.revalidateGateLocked(room, nowMs)
	if member.Owner {
		s.pauseForHostLossLocked(room, nowMs)
	}
	s.publishLocked(room, watchRoomEventMember, map[string]any{"member": room.memberDTO(member), "reason": reason})
}
