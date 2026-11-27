package backend

// Watch party snapshot DTOs and the one serialization path. A snapshot carries
// only virtual item/source ids, public member state and the authoritative
// anchor; physical ids, credentials, attempt ids and URLs never enter it.

import (
	"encoding/json"
	"sort"
	"strconv"
)

// memberDTO is the only member shape a client or SSE event ever sees: server
// assigned id, local display name, role and readiness. Account/session ids and
// attempt ids stay server-side.
func (r *watchRoom) memberDTO(member *watchRoomMember) map[string]any {
	return map[string]any{
		"memberId": member.ID,
		"name":     member.DisplayName,
		"owner":    member.Owner,
		"ready":    member.Ready,
		"online":   member.Connections > 0,
	}
}

func (r *watchRoom) pendingDTO() map[string]any {
	if r.pending == nil {
		return nil
	}
	return map[string]any{
		"kind":                r.pending.Kind,
		"atServerTimeMs":      r.pending.AtServerMs,
		"targetPositionTicks": r.pending.TargetPositionTicks,
		"revision":            r.pending.Revision,
	}
}

// Snapshot DTOs. They deliberately carry no upstream id, credential or URL:
// only the virtual item/source, public member state and the authoritative
// anchor are serialized.
type watchRoomSnapshot struct {
	RoomID                        string                `json:"roomId"`
	BootID                        string                `json:"bootId"`
	Revision                      uint64                `json:"revision"`
	SourceEpoch                   uint64                `json:"sourceEpoch"`
	EventSeq                      uint64                `json:"eventSeq"`
	Phase                         string                `json:"phase"`
	OwnerMemberID                 string                `json:"ownerMemberId"`
	Item                          watchRoomSnapshotItem `json:"item"`
	Timeline                      watchRoomSnapshotTime `json:"timeline"`
	Pending                       *watchRoomPendingDTO  `json:"pendingTransition"`
	Members                       []watchRoomMemberDTO  `json:"members"`
	HostGraceDeadlineServerTimeMs int64                 `json:"hostGraceDeadlineServerTimeMs,omitempty"`
	ItemName                      string                `json:"itemName,omitempty"`
	MediaSourceName               string                `json:"mediaSourceName,omitempty"`
	RuntimeTicks                  int64                 `json:"runtimeTicks"`
	ServerTimeMs                  int64                 `json:"serverTimeMs"`
}

type watchRoomSnapshotItem struct {
	ItemID        string `json:"itemId"`
	MediaSourceID string `json:"mediaSourceId"`
}

type watchRoomSnapshotTime struct {
	PositionTicks int64   `json:"positionTicks"`
	Rate          float64 `json:"rate"`
	Playing       bool    `json:"playing"`
	ServerTimeMs  int64   `json:"serverTimeMs"`
}

type watchRoomPendingDTO struct {
	Kind                string `json:"kind"`
	AtServerTimeMs      int64  `json:"atServerTimeMs"`
	TargetPositionTicks int64  `json:"targetPositionTicks"`
	Revision            uint64 `json:"revision"`
}

type watchRoomMemberDTO struct {
	MemberID string `json:"memberId"`
	Name     string `json:"name"`
	Owner    bool   `json:"owner"`
	Ready    bool   `json:"ready"`
	Online   bool   `json:"online"`
}

func (r *watchRoom) snapshot(bootID string, nowMs int64) watchRoomSnapshot {
	position := r.timeline.positionAt(nowMs, r.source.RuntimeTicks)
	ordered := make([]*watchRoomMember, 0, len(r.members))
	for _, member := range r.members {
		ordered = append(ordered, member)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Owner != ordered[j].Owner {
			return ordered[i].Owner
		}
		return ordered[i].JoinedOrder < ordered[j].JoinedOrder
	})
	members := make([]watchRoomMemberDTO, 0, len(ordered))
	for _, member := range ordered {
		members = append(members, watchRoomMemberDTO{
			MemberID: member.ID,
			Name:     member.DisplayName,
			Owner:    member.Owner,
			Ready:    member.Ready,
			Online:   member.Connections > 0 || nowMs-member.LastSeenMs <= watchRoomOnlineWindow.Milliseconds(),
		})
	}
	var pending *watchRoomPendingDTO
	if r.pending != nil {
		pending = &watchRoomPendingDTO{
			Kind:                r.pending.Kind,
			AtServerTimeMs:      r.pending.AtServerMs,
			TargetPositionTicks: r.pending.TargetPositionTicks,
			Revision:            r.pending.Revision,
		}
	}
	return watchRoomSnapshot{
		RoomID:        r.id,
		BootID:        bootID,
		Revision:      r.revision,
		SourceEpoch:   r.sourceEpoch,
		EventSeq:      r.eventSeq,
		Phase:         r.phase,
		OwnerMemberID: r.ownerMemberID,
		Item:          watchRoomSnapshotItem{ItemID: r.source.VirtualItemID, MediaSourceID: r.source.VirtualMediaSourceID},
		Timeline: watchRoomSnapshotTime{
			PositionTicks: position,
			Rate:          watchRoomRate,
			Playing:       r.timeline.Playing,
			ServerTimeMs:  nowMs,
		},
		Pending:                       pending,
		Members:                       members,
		HostGraceDeadlineServerTimeMs: r.hostGraceUntilMs,
		ItemName:                      r.source.ItemName,
		MediaSourceName:               r.source.MediaSourceName,
		RuntimeTicks:                  r.source.RuntimeTicks,
		ServerTimeMs:                  nowMs,
	}
}

// snapshotEventData is the synthetic first event for a connection that cannot
// be replayed inside the window (or that has no Last-Event-ID yet).
func (r *watchRoom) snapshotEventData(bootID string, nowMs int64) json.RawMessage {
	data, err := json.Marshal(map[string]any{
		"type":         watchRoomEventSnapshot,
		"eventSeq":     r.eventSeq,
		"roomId":       r.id,
		"revision":     r.revision,
		"sourceEpoch":  r.sourceEpoch,
		"serverTimeMs": nowMs,
		"snapshot":     r.snapshot(bootID, nowMs),
	})
	if err != nil {
		return json.RawMessage(`{"type":"error"}`)
	}
	return data
}

// watchRoomCreateResult / watchRoomJoinResult are the HTTP 201/200 payloads.
type watchRoomCreateResult struct {
	RoomID            string
	BootID            string
	MemberID          string
	Invite            string
	InviteExpiresAtMs int64
	Snapshot          watchRoomSnapshot
}

type watchRoomJoinResult struct {
	RoomID   string
	MemberID string
	Snapshot watchRoomSnapshot
}

// clampWatchRoomTicks keeps an integer tick position inside [0, runtime]. The
// runtime itself is bounded when the room is created.
func clampWatchRoomTicks(value, runtimeTicks int64) int64 {
	if value < 0 {
		return 0
	}
	if runtimeTicks > 0 && value > runtimeTicks {
		return runtimeTicks
	}
	if value > watchRoomMaxRuntimeTicks {
		return watchRoomMaxRuntimeTicks
	}
	return value
}

// safeWatchRoomName keeps display names bounded and single-line.
func safeWatchRoomName(name string) string {
	if name == "" {
		return "成员"
	}
	runes := []rune(name)
	if len(runes) > 40 {
		runes = runes[:40]
	}
	return string(runes)
}

// int64ToString keeps the fingerprint free of fmt formatting surprises.
func int64ToString(value int64) string { return strconv.FormatInt(value, 10) }
