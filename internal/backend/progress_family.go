package backend

// lockFamily pins the IDStore family through the local change. The lock
// order is IDStore, tracker, WatchStore, SQLite.
func (t *progressOwnerTracker) lockFamily() func() {
	var finishRebuildOperation func()
	if t.identities != nil {
		finishRebuildOperation = t.identities.beginRebuildOperation()
		t.identities.mu.RLock()
	}
	t.mu.Lock()
	return func() {
		t.mu.Unlock()
		if t.identities != nil {
			t.identities.mu.RUnlock()
		}
		if finishRebuildOperation != nil {
			finishRebuildOperation()
		}
	}
}

// familyLocked returns the canonical representative first, then the rest of
// the family. Production callers hold the IDStore identity lease.
func (t *progressOwnerTracker) familyLocked(itemID string) []string {
	if t.identities == nil {
		return nil
	}
	aliases := t.identities.aliasVirtualIDsLocked(itemID)
	minimum := 0
	for i := 1; i < len(aliases); i++ {
		if aliases[i] < aliases[minimum] {
			minimum = i
		}
	}
	aliases[0], aliases[minimum] = aliases[minimum], aliases[0]
	return aliases
}
