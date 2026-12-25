package backend

// All access to stored copies, including their durability, uses IDStore.mu.
func (s *IDStore) additionalIndexLocked(entry *idEntry, pair AdditionalInstance) int {
	if len(entry.others) == 0 {
		return -1
	}
	if len(entry.others) > 2 {
		server, ok := s.lookupServerLocked(pair.ServerID)
		if !ok {
			return -1
		}
		for i := range entry.others {
			if entry.others[i].server == server && entry.others[i].OriginalID == pair.OriginalID {
				return i
			}
		}
		return -1
	}
	for i := range entry.others {
		if entry.others[i].OriginalID == pair.OriginalID && s.serverIDLocked(entry.others[i].server) == pair.ServerID {
			return i
		}
	}
	return -1
}

func ownsStoredPairLocked(entry *idEntry, originalID string, server serverNumber) bool {
	if entry.server == server && entry.OriginalID == originalID {
		return true
	}
	for i := range entry.others {
		if entry.others[i].server == server && entry.others[i].OriginalID == originalID {
			return true
		}
	}
	return false
}

func (s *IDStore) ensureAdditionalLocked(entry *idEntry, pair AdditionalInstance) (int, bool) {
	if i := s.additionalIndexLocked(entry, pair); i >= 0 {
		return i, false
	}
	entry.others = append(entry.others, storedInstance{OriginalID: pair.OriginalID, server: s.internServerLocked(pair.ServerID)})
	return len(entry.others) - 1, true
}

func (entry *idEntry) markAdditionalDurable(i int) {
	if !entry.others[i].durable {
		entry.others[i].durable = true
		entry.durableCount++
	}
}

// Convert into caller-owned storage. Never expose the internal slice.
func (s *IDStore) appendAdditionalLocked(dst []AdditionalInstance, entry *idEntry) []AdditionalInstance {
	if dst == nil && len(entry.others) > 0 {
		dst = make([]AdditionalInstance, 0, len(entry.others))
	}
	for _, other := range entry.others {
		dst = append(dst, AdditionalInstance{OriginalID: other.OriginalID, ServerID: s.serverIDLocked(other.server)})
	}
	return dst
}

func (s *IDStore) ownsPairLocked(entry *idEntry, pair AdditionalInstance) bool {
	return (entry.OriginalID == pair.OriginalID && s.serverIDLocked(entry.server) == pair.ServerID) || s.additionalIndexLocked(entry, pair) >= 0
}

// Callers check primary durability separately, including after a session promotion.
func (s *IDStore) pairDurableLocked(entry *idEntry, pair AdditionalInstance) bool {
	if entry.OriginalID == pair.OriginalID && s.serverIDLocked(entry.server) == pair.ServerID {
		return true
	}
	i := s.additionalIndexLocked(entry, pair)
	return i >= 0 && (s.db == nil || entry.others[i].durable)
}

func (s *IDStore) additionalRowLocked(id string, entry *idEntry, i int) idBatchRow {
	other := entry.others[i]
	return idBatchRow{additional: true, additionalIndex: int32(i), virtualID: id, originalID: other.OriginalID, serverID: s.serverIDLocked(other.server)}
}

func (s *IDStore) persistAdditionalLocked(virtualID string, entry *idEntry, i int, batch *idWriteBatch) {
	if batch.defersMappings() || s.db == nil || entry.others[i].durable {
		return
	}
	row := s.additionalRowLocked(virtualID, entry, i)
	if batch != nil && batch.enqueue(row) {
		return
	}
	if err := s.db.writeParams(sqliteInsertAdditionalInstance, virtualID, row.originalID, row.serverID); err != nil {
		s.logPersistFailure(row, err)
		return
	}
	entry.markAdditionalDurable(i)
}

func (s *IDStore) AssociateAdditionalInstance(virtualID, originalID, serverID string) {
	s.associateAdditionalInstance(virtualID, originalID, serverID, nil)
}

func (s *IDStore) associateAdditionalInstance(virtualID, originalID, serverID string, batch *idWriteBatch) bool {
	if virtualID == "" || originalID == "" {
		return false
	}
	pair := AdditionalInstance{OriginalID: originalID, ServerID: serverID}
	key := compositeKey(originalID, serverID)
	s.mu.RLock()
	entry := s.virtualToOriginal[virtualID]
	known := entry != nil && s.canReusePairLocked(entry, pair, batch) &&
		s.originalToVirtual[key] == virtualID && containsString(s.originalIDToVirtual[originalID], virtualID)
	s.mu.RUnlock()
	if known {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.virtualToOriginal[virtualID]
	if !ok || s.separatedLocked(virtualID, s.originalToVirtual[key]) {
		return false
	}
	// An additional row only means something while the primary row exists: load
	// drops additional instances whose virtual ID has no primary mapping. So the
	// entry's own primary row goes out with the same batch (or before this returns).
	s.persistEntryLocked(virtualID, batch)
	if entry.OriginalID == originalID && s.serverIDLocked(entry.server) == serverID {
		return true
	}
	i, changed := s.ensureAdditionalLocked(entry, pair)
	s.persistAdditionalLocked(virtualID, entry, i, batch)
	s.originalToVirtual[key] = virtualID
	if !containsString(s.originalIDToVirtual[originalID], virtualID) {
		s.originalIDToVirtual[originalID] = append(s.originalIDToVirtual[originalID], virtualID)
		changed = true
	}
	if changed {
		s.bumpAliasFamiliesLocked(s.pairHoldersLocked([]string{virtualID}, originalID))
	}
	return true
}

func appendIfMissing(instances []AdditionalInstance, candidate AdditionalInstance) []AdditionalInstance {
	for _, instance := range instances {
		if instance.OriginalID == candidate.OriginalID && instance.ServerID == candidate.ServerID {
			return instances
		}
	}
	return append(instances, candidate)
}
