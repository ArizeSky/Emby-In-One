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

// bumpAliasGenerationLocked marks a possible alias-family change. The caller
// holds the write lock.
func (s *IDStore) bumpAliasGenerationLocked() {
	s.aliasGen.Add(1)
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
		if entry.OriginalID == originalID && entry.ServerID == serverID {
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
