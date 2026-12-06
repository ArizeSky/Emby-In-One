package backend

import (
	"fmt"
)

func (a *App) originalItemForBinding(binding playbackIdentityBinding) (string, bool) {
	if binding.OriginalItemID != "" {
		for _, inst := range a.IDStore.PhysicalInstances(binding.VirtualItemID) {
			if inst.ServerID == binding.ServerID && inst.OriginalID == binding.OriginalItemID {
				return binding.OriginalItemID, true
			}
		}
		return "", false
	}
	return a.IDStore.ResourceItem(binding.VirtualItemID, &ResolvedID{ServerID: binding.ServerID, OriginalID: binding.SourceID}, "source")
}

// A response may contain multiple media sources. Freeze each source into its own
// candidate while still pending; the credential-free identity/auth snapshot is
// identical to the one used before that upstream PlaybackInfo call.
func (s *playbackIdentityStore) setPendingSource(attempt string, owner playbackIdentityOwner, source string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, err := s.entryForOwnerLocked(attempt, owner, s.now())
	if err != nil {
		return err
	}
	if entry.state != playbackIdentityPending || entry.sourceID != "" && entry.sourceID != source {
		return fmt.Errorf("%w: candidate source frozen", ErrPlaybackIdentityInvalid)
	}
	entry.sourceID = source
	return nil
}

func (a *App) claimStrictPlaybackSlot(reqCtx *RequestContext, binding playbackIdentityBinding) error {
	if a.PlaybackLimiter == nil {
		return nil
	}
	a.PlaybackLimiter.BindReservationPlaySession(binding.SlotReservation, binding.AttemptID)
	identity := playbackSessionIdentityFromPlaySessionID(binding.AttemptID)
	if !a.ensurePlaybackSlot(reqCtx, binding.ServerID, binding.SlotReservation.serverID, binding.VirtualItemID, identity) {
		return &strictPlaybackError{Status: 429, Kind: "playback-concurrency-limit", Message: "已达到最大同时播放数限制"}
	}
	return nil
}

func (s *playbackIdentityStore) setPendingReservation(attempt string, owner playbackIdentityOwner, reservation playbackSlotReservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, err := s.entryForOwnerLocked(attempt, owner, s.now())
	if err != nil {
		return err
	}
	if entry.state != playbackIdentityPending {
		return ErrPlaybackIdentityInvalid
	}
	entry.slotReservation = reservation
	return nil
}
