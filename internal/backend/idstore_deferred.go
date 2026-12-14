package backend

import (
	"net/http"
	"reflect"
	"slices"
)

func (b *idWriteBatch) defersMappings() bool {
	return b != nil && b.deferred
}

func (s *IDStore) persistNewEntryLocked(id string, entry *idEntry, batch *idWriteBatch) {
	if batch.defersMappings() {
		return
	}
	if s.db == nil {
		entry.persisted = true
		return
	}
	row := idBatchRow{virtualID: id, originalID: entry.OriginalID, serverID: entry.ServerID, kind: entry.Kind, lastSeen: entry.lastSeen.Load()}
	if batch != nil && batch.enqueue(row) {
		return
	}
	if err := s.db.writeParams(sqliteInsertIDMapping, id, row.originalID, row.serverID, row.kind, row.lastSeen); err != nil {
		s.logPersistFailure(row, err)
		return
	}
	entry.persisted = true
	entry.lastSeenPersisted = row.lastSeen
}

func (s *IDStore) canReusePairLocked(entry *idEntry, pair AdditionalInstance, batch *idWriteBatch) bool {
	if batch.defersMappings() {
		return (entry.OriginalID == pair.OriginalID && entry.ServerID == pair.ServerID) ||
			slices.Contains(entry.OtherInstances, pair)
	}
	return entry.persisted && s.pairDurableLocked(entry, pair)
}

func (s *IDStore) hasPendingInstancesLocked(entry *idEntry) bool {
	return s.db != nil && len(entry.OtherInstances) > len(entry.durableOthers)
}

// An ordinary caller can encounter candidates another request registered in
// deferred mode. Its response needs those copies even if it names the primary.
func (s *IDStore) persistPendingInstancesLocked(id string, entry *idEntry, batch *idWriteBatch) {
	if batch.defersMappings() || !s.hasPendingInstancesLocked(entry) {
		return
	}
	if batch != nil && batch.enqueue(idBatchRow{virtualID: id}) {
		return // commitBatch writes all live pending copies of each touched ID.
	}
	for _, pair := range entry.OtherInstances {
		s.persistAdditionalLocked(id, entry, pair, batch)
	}
}

// persistEmitted submits only identities referenced by the outgoing JSON page.
// commitBatch rechecks each live primary and all its instances under the write
// lock, including copies promoted or removed since this read.
func (s *IDStore) persistEmitted(value any) error {
	if s == nil {
		return nil
	}
	batch := s.beginWriteBatch()
	s.mu.RLock()
	seen := make(map[string]bool)
	visitPayloadStrings(reflect.ValueOf(value), func(id string) {
		entry := s.virtualToOriginal[id]
		if entry != nil && (!entry.persisted || s.hasPendingInstancesLocked(entry)) && !seen[id] {
			seen[id] = true
			batch.enqueue(idBatchRow{virtualID: id})
		}
	})
	s.mu.RUnlock()
	return batch.commit()
}

// Rewritten DTOs and local overlays can use both typed and interface slices
// and maps. Trickplay uses a media source ID as a JSON object key.
func visitPayloadStrings(v reflect.Value, visit func(string)) {
	switch v.Kind() {
	case reflect.Interface:
		visitPayloadStrings(v.Elem(), visit)
	case reflect.String:
		visit(v.String())
	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			visitPayloadStrings(it.Key(), visit)
			visitPayloadStrings(it.Value(), visit)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			visitPayloadStrings(v.Index(i), visit)
		}
	}
}

func (a *App) persistPageOrUnavailable(w http.ResponseWriter, page any) bool {
	if err := a.IDStore.persistEmitted(page); err != nil {
		w.Header().Del("X-EIO-Results-Incomplete")
		a.writeCatalogBrowseBusy(w, "page-mapping-persistence")
		return false
	}
	return true
}
