package backend

// AliasGeneration reports the current alias-family generation. A caller that
// records it before computing a digest from the store may skip recomputing that
// digest while the generation is unchanged: every mutation that can alter a
// family bumps it after the change, under the write lock.
func (s *IDStore) AliasGeneration() uint64 {
	if s == nil {
		return 0
	}
	return s.aliasGen.Load()
}

// aliasChangeLogLimit bounds the per-family change log. A reader whose recorded
// generation predates the oldest retained event is answered "changed".
const aliasChangeLogLimit = 4096

// aliasChange records which virtual ids one generation step touched. A nil ids
// list means the step may have touched any family (an index rebuild).
type aliasChange struct {
	gen uint64
	ids []string
}

// bumpAliasGenerationLocked marks a possible change to any alias family. The
// caller holds the write lock.
func (s *IDStore) bumpAliasGenerationLocked() {
	s.recordAliasChangeLocked(nil)
}

// bumpAliasFamiliesLocked marks a change confined to the families of ids. Every
// edge an alias family gains or loses joins an id in this list to the family,
// before or after the change, so a family that moved contains one of them.
func (s *IDStore) bumpAliasFamiliesLocked(ids []string) {
	if ids == nil {
		ids = []string{}
	}
	s.recordAliasChangeLocked(ids)
}

func (s *IDStore) recordAliasChangeLocked(ids []string) {
	gen := s.aliasGen.Add(1)
	if len(s.aliasChanges) >= aliasChangeLogLimit {
		drop := len(s.aliasChanges) - aliasChangeLogLimit + 1
		s.aliasChangeFloor = s.aliasChanges[drop-1].gen
		s.aliasChanges = append(s.aliasChanges[:0], s.aliasChanges[drop:]...)
	}
	s.aliasChanges = append(s.aliasChanges, aliasChange{gen: gen, ids: ids})
}

// pairHoldersLocked lists every entry that may share a physical copy with
// originalID: the index of entries by original id.
func (s *IDStore) pairHoldersLocked(ids []string, originalID string) []string {
	return append(ids, s.originalIDToVirtual[originalID]...)
}

// AliasFamiliesChangedSince reports whether any alias family of ids may have
// changed after generation gen. It is exact enough to replace a generation
// comparison: unrelated families moving does not count, but a rebuild, a log
// that no longer reaches back to gen, or any touched id inside the current
// family of one of ids does.
func (s *IDStore) AliasFamiliesChangedSince(gen uint64, ids []string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.aliasGen.Load() == gen {
		return false
	}
	if gen < s.aliasChangeFloor {
		return true
	}
	touched := map[string]bool{}
	for i := len(s.aliasChanges) - 1; i >= 0 && s.aliasChanges[i].gen > gen; i-- {
		change := s.aliasChanges[i]
		if change.ids == nil {
			return true
		}
		for _, id := range change.ids {
			touched[id] = true
		}
	}
	if len(touched) == 0 {
		return false
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		for _, member := range browseAliasFamilyLocked(s, id) {
			seen[member] = true
			if touched[member] {
				return true
			}
		}
	}
	return false
}

// pairHeldLocked reports whether an existing entry already holds the physical
// pair, as its primary or as an additional instance.
func (s *IDStore) pairHeldLocked(originalID, serverID string) bool {
	pair := AdditionalInstance{OriginalID: originalID, ServerID: serverID}
	for _, candidate := range s.originalIDToVirtual[originalID] {
		entry := s.virtualToOriginal[candidate]
		if entry == nil {
			continue
		}
		if entry.OriginalID == originalID && s.serverIDLocked(entry.server) == serverID {
			return true
		}
		for _, instance := range entry.OtherInstances {
			if instance == pair {
				return true
			}
		}
	}
	return false
}
