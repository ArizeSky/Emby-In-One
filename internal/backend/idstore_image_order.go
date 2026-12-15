package backend

import "container/list"

// Only stores with a strict resident limit track write order. Load newest
// first at the front; subsequent writes append at the back. Reads do not
// refresh a hint's lifetime. All mutations are under IDStore.mu.
type imageSourceOrder struct {
	limit     int
	keys      list.List
	positions map[string]*list.Element
}

func newImageSourceOrder(limit int) *imageSourceOrder {
	return &imageSourceOrder{limit: limit, positions: make(map[string]*list.Element)}
}

func (s *IDStore) removeImageLocked(key string) {
	delete(s.imageSources, key)
	if o := s.imageOrder; o != nil {
		if e := o.positions[key]; e != nil {
			o.keys.Remove(e)
			delete(o.positions, key)
		}
	}
}

func (s *IDStore) touchImageLocked(key string) {
	o := s.imageOrder
	if o == nil || o.limit <= 0 {
		return
	}
	if e := o.positions[key]; e != nil {
		o.keys.MoveToBack(e)
		return
	}
	for o.keys.Len() >= o.limit {
		front := o.keys.Front()
		if front == nil {
			break
		}
		s.removeImageLocked(front.Value.(string))
	}
	o.positions[key] = o.keys.PushBack(key)
}

// The resident subset cannot enumerate all durable hints, especially after
// switching profiles. Prune SQLite independently at the normal GC interval.
func (s *IDStore) pruneBoundedImagesLocked(cutoff int64, limit int) (int, error) {
	removed := 0
	err := s.db.withWriteTx(func() error {
		if err := s.db.execParams("DELETE FROM image_sources WHERE updated_at < ?", cutoff); err != nil {
			return err
		}
		removed = s.db.changes()
		if limit > 0 {
			if err := s.db.execParams("DELETE FROM image_sources WHERE rowid IN (SELECT rowid FROM image_sources ORDER BY updated_at DESC,rowid DESC LIMIT -1 OFFSET ?)", limit); err != nil {
				return err
			}
			removed += s.db.changes()
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for key, entry := range s.imageSources {
		if entry.UpdatedAt.UnixMilli() < cutoff {
			s.removeImageLocked(key)
		}
	}
	for limit > 0 && len(s.imageSources) > limit {
		front := s.imageOrder.keys.Front()
		if front == nil {
			break
		}
		s.removeImageLocked(front.Value.(string))
	}
	return removed, nil
}
