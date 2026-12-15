package backend

import "slices"

func (entry *idEntry) markAdditionalDurable(pair AdditionalInstance) {
	if entry.durableOthers == nil {
		entry.durableOthers = make(map[AdditionalInstance]struct{})
	}
	entry.durableOthers[pair] = struct{}{}
}

func (entry *idEntry) additionalDurable(pair AdditionalInstance) bool {
	_, ok := entry.durableOthers[pair]
	return ok
}

// Callers check primary durability separately, including after a session promotion.
func (s *IDStore) pairDurableLocked(entry *idEntry, pair AdditionalInstance) bool {
	if entry.OriginalID == pair.OriginalID && s.serverIDLocked(entry.server) == pair.ServerID {
		return true
	}
	if s.db == nil {
		return slices.Contains(entry.OtherInstances, pair)
	}
	return entry.additionalDurable(pair)
}

func (s *IDStore) persistAdditionalLocked(virtualID string, entry *idEntry, pair AdditionalInstance, batch *idWriteBatch) {
	if batch.defersMappings() || s.db == nil || entry.additionalDurable(pair) {
		return
	}
	row := idBatchRow{additional: true, virtualID: virtualID, originalID: pair.OriginalID, serverID: pair.ServerID}
	if batch != nil && batch.enqueue(row) {
		return
	}
	if err := s.db.writeParams(sqliteInsertAdditionalInstance, virtualID, pair.OriginalID, pair.ServerID); err != nil {
		s.logPersistFailure(row, err)
		return
	}
	entry.markAdditionalDurable(pair)
}

func (s *IDStore) AssociateAdditionalInstance(virtualID, originalID, serverID string) {
	s.associateAdditionalInstance(virtualID, originalID, serverID, nil)
}

func (s *IDStore) associateAdditionalInstance(virtualID, originalID, serverID string, batch *idWriteBatch) {
	if virtualID == "" || originalID == "" {
		return
	}
	pair := AdditionalInstance{OriginalID: originalID, ServerID: serverID}
	key := compositeKey(originalID, serverID)
	s.mu.RLock()
	entry := s.virtualToOriginal[virtualID]
	known := entry != nil && s.canReusePairLocked(entry, pair, batch) &&
		s.originalToVirtual[key] == virtualID && containsString(s.originalIDToVirtual[originalID], virtualID)
	s.mu.RUnlock()
	if known {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.virtualToOriginal[virtualID]
	if !ok {
		return
	}
	// An additional row only means something while the primary row exists: load
	// drops additional instances whose virtual ID has no primary mapping. So the
	// entry's own primary row goes out with the same batch (or before this returns).
	s.persistEntryLocked(virtualID, batch)
	if entry.OriginalID == originalID && s.serverIDLocked(entry.server) == serverID {
		return
	}
	pair.ServerID = s.serverIDLocked(s.internServerLocked(serverID))
	s.persistAdditionalLocked(virtualID, entry, pair, batch)
	before := len(entry.OtherInstances)
	entry.OtherInstances = appendIfMissing(entry.OtherInstances, pair)
	changed := len(entry.OtherInstances) != before
	s.originalToVirtual[key] = virtualID
	if !containsString(s.originalIDToVirtual[originalID], virtualID) {
		s.originalIDToVirtual[originalID] = append(s.originalIDToVirtual[originalID], virtualID)
		changed = true
	}
	if changed {
		s.bumpAliasFamiliesLocked(s.pairHoldersLocked([]string{virtualID}, originalID))
	}
}

func appendIfMissing(instances []AdditionalInstance, candidate AdditionalInstance) []AdditionalInstance {
	for _, instance := range instances {
		if instance.OriginalID == candidate.OriginalID && instance.ServerID == candidate.ServerID {
			return instances
		}
	}
	return append(instances, candidate)
}
