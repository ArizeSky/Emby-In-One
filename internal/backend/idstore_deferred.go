package backend

import (
	"net/http"
	"reflect"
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
	row := s.primaryRowLocked(id, entry)
	if batch != nil && batch.enqueue(row) {
		return
	}
	if err := s.db.writeParams(sqliteInsertIDMapping, id, row.originalID, row.serverID, row.kind, row.lastSeen); err != nil {
		s.logPersistFailure(row, err)
		return
	}
	entry.markPersisted(row.lastSeen)
}

func (s *IDStore) canReusePairLocked(entry *idEntry, pair AdditionalInstance, batch *idWriteBatch) bool {
	if batch.defersMappings() {
		return s.ownsPairLocked(entry, pair)
	}
	return entry.persisted && s.pairDurableLocked(entry, pair)
}

func (s *IDStore) hasPendingInstancesLocked(entry *idEntry) bool {
	return s.db != nil && len(entry.others) > int(entry.durableCount)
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
	for i := range entry.others {
		s.persistAdditionalLocked(id, entry, i, batch)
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
	visitPayloadStrings(reflect.ValueOf(value), batch.collectPageImages, func(id string) {
		entry := s.virtualToOriginal[id]
		if entry != nil && !seen[id] {
			seen[id] = true
			if !entry.persisted || s.hasPendingInstancesLocked(entry) {
				batch.enqueue(idBatchRow{virtualID: id})
			}
			batch.collectPageRelations(s.serverIDLocked(entry.server), entry.OriginalID)
			for _, copy := range entry.others {
				batch.collectPageRelations(s.serverIDLocked(copy.server), copy.OriginalID)
			}
		}
	})
	s.mu.RUnlock()
	return batch.commit()
}

// Rewritten DTOs and local overlays can use both typed and interface slices
// and maps. Trickplay uses a media source ID as a JSON object key.
func visitPayloadStrings(v reflect.Value, images func(map[string]any), visit func(string)) {
	switch v.Kind() {
	case reflect.Interface:
		visitPayloadStrings(v.Elem(), images, visit)
	case reflect.String:
		visit(v.String())
	case reflect.Map:
		if item, ok := v.Interface().(map[string]any); ok {
			images(item)
		}
		it := v.MapRange()
		for it.Next() {
			visitPayloadStrings(it.Key(), images, visit)
			visitPayloadStrings(it.Value(), images, visit)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			visitPayloadStrings(v.Index(i), images, visit)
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

// The caller holds IDStore.mu for reading. Resolve ownership from the same
// physical keys registered before rewriting. No global scan or per-round
// pending index is needed, even when a frozen round is served much later.
func (b *idWriteBatch) collectPageRelations(server, original string) {
	for _, kind := range []string{"episode-series", "season", "source"} {
		key := resourceRelationKey{kind, server, original}
		if parents, ok := b.store.resourceParents[key]; ok {
			parents.each(func(parent string) bool {
				if _, durable := parents.lookup(parent); !durable {
					b.relations = append(b.relations, resourceParentRow{kind, server, original, parent})
				}
				return true
			})
		}
	}
}

func (b *idWriteBatch) collectPageImages(item map[string]any) {
	id, _ := item["Id"].(string)
	if id == "" || b.store.virtualToOriginal[id] == nil {
		return
	}
	collect := func(kind string, raw any) {
		tag, _ := raw.(string)
		if tag == "" {
			return
		}
		key := imageSourceKey(id, kind, tag)
		hint, ok := b.store.imageSources[key]
		if !ok || hint.persisted {
			return
		}
		if b.images == nil {
			b.images = make(map[string]imageSourceRow)
		}
		b.images[key] = imageSourceRowNow(id, kind, tag, hint.ServerID, hint.OriginalID, hint.UpdatedAt)
	}
	tags, _ := item["ImageTags"].(map[string]any)
	for kind, tag := range tags {
		collect(kind, tag)
	}
	backdrops, _ := item["BackdropImageTags"].([]any)
	for _, tag := range backdrops {
		collect("Backdrop", tag)
	}
}
