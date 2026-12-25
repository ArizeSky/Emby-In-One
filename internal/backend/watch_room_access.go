package backend

import (
	"reflect"
	"time"
)

type watchRoomAccess int

const (
	watchAccessUnknown watchRoomAccess = iota
	watchAccessValid
	watchAccessRevoked
	watchRoomAccessGrace = 5 * time.Minute
)

// HiddenForRequest publishes immutable maps, so retaining this reference
// captures the exact settings for which visibility was established.
type watchRoomPolicy struct {
	maxRating    int
	blockUnrated bool
	hidden       map[string]map[string]struct{}
}

func (a *App) watchRoomPolicy(req *RequestContext, session *parentalReadSession) watchRoomPolicy {
	return watchRoomPolicy{session.maxRating, session.blockUnrated, a.hiddenLibrariesFor(req)}
}

func (p watchRoomPolicy) equal(other watchRoomPolicy) bool {
	return p.maxRating == other.maxRating && p.blockUnrated == other.blockUnrated && reflect.DeepEqual(p.hidden, other.hidden)
}

func (m *watchRoomMember) accessExpired(nowMs int64) bool {
	return !m.unknownSince.IsZero() && nowMs >= m.unknownSince.Add(watchRoomAccessGrace).UnixMilli()
}

// Store the deadline on the membership so reconnecting or alternating GET
// and SSE cannot renew it. A late result cannot authorize a different source.
func (s *watchRoomStore) applyAccess(roomID string, identity watchRoomIdentity, epoch uint64, status watchRoomAccess, policy watchRoomPolicy) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, member, err := s.memberRoomLocked(roomID, identity)
	if err != nil || room.sourceEpoch != epoch {
		return true
	}
	now := s.clock.Now()
	if !member.accessExpired(now.UnixMilli()) {
		switch status {
		case watchAccessValid:
			member.unknownSince = time.Time{}
			member.policy = policy
			return false
		case watchAccessUnknown:
			if member.policy.equal(policy) {
				if member.unknownSince.IsZero() {
					member.unknownSince = now
				}
				return false
			}
		}
	}
	s.removeMemberLocked(room, member, "access-revoked", now.UnixMilli())
	return true
}
