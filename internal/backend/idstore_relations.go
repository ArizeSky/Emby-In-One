package backend

import (
	"sort"
	"strings"
)

// Relations describe physical ownership, independently of display winners and
// virtual aliases. A server can hold several copies of the same episode/series.
type resourceRelationKey struct {
	kind, serverID, resourceID string
}

// The first edge lives inline. Only shared resources allocate an extra map.
// Presence and durability are independent even when several batches overlap.
type resourceParentSet struct {
	first   string
	extra   map[string]bool
	durable bool
}

func (p resourceParentSet) lookup(id string) (present, durable bool) {
	if id == p.first {
		return true, p.durable
	}
	durable, present = p.extra[id]
	return
}

func (p resourceParentSet) each(yield func(string) bool) {
	if !yield(p.first) {
		return
	}
	for id := range p.extra {
		if !yield(id) {
			return
		}
	}
}

func internRelationKind(kind string) string {
	switch kind {
	case "season":
		return "season"
	case "source":
		return "source"
	case "session":
		return "session"
	case "source-session":
		return "source-session"
	case "session-source":
		return "session-source"
	case "episode-series":
		return "episode-series"
	default:
		return kind
	}
}

func (s *IDStore) putRelationLocked(key resourceRelationKey, id string, durable bool) {
	if s.resourceParents == nil {
		s.resourceParents = make(map[resourceRelationKey]resourceParentSet)
	}
	key.kind = internRelationKind(key.kind)
	key.serverID = s.serverIDLocked(s.internServerLocked(key.serverID))
	p, ok := s.resourceParents[key]
	if !ok {
		p = resourceParentSet{first: id, durable: durable}
	} else if p.first == id {
		p.durable = p.durable || durable
	} else {
		if p.extra == nil {
			p.extra = make(map[string]bool)
		}
		p.extra[id] = p.extra[id] || durable
	}
	s.resourceParents[key] = p
}

func (s *IDStore) loadResourceRelations() error {
	s.resourceParents = make(map[resourceRelationKey]resourceParentSet)
	if s.db == nil {
		return nil
	}
	if err := s.db.exec(`CREATE TABLE IF NOT EXISTS id_resource_parents (
		kind TEXT NOT NULL, server_id TEXT NOT NULL, resource_id TEXT NOT NULL,
		parent_id TEXT NOT NULL, PRIMARY KEY(kind, server_id, resource_id, parent_id)
	)`); err != nil {
		return err
	}
	stmt, err := s.db.prepare(`SELECT kind, server_id, resource_id, parent_id FROM id_resource_parents`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	for {
		row, err := stmt.step()
		if err != nil || !row {
			return err
		}
		key := resourceRelationKey{stmt.columnText(0), stmt.columnText(1), stmt.columnText(2)}
		s.putRelationLocked(key, stmt.columnText(3), true)
	}
}

// resourceParentRow is one pending ownership edge of a write batch.
type resourceParentRow struct {
	kind       string
	serverID   string
	resourceID string
	parentID   string
}

const sqliteInsertResourceParent = `INSERT OR IGNORE INTO id_resource_parents
	(kind, server_id, resource_id, parent_id) VALUES (?, ?, ?, ?)`

func (s *IDStore) RegisterResourceParent(kind, serverID, resourceID, parentID string) {
	s.registerResourceParent(kind, serverID, resourceID, parentID, nil)
}

// registerResourceParent records one ownership edge. With a batch the durable row
// joins the batch transaction: a page registers an edge per episode, and each one
// used to cost its own commit. The edge is visible immediately, and a later
// registration retries it if the batch cannot make it durable. The unbatched
// path writes first and fails closed.
func (s *IDStore) registerResourceParent(kind, serverID, resourceID, parentID string, batch *idWriteBatch) {
	if resourceID == "" || parentID == "" || serverID == "" {
		return
	}
	key := resourceRelationKey{kind, serverID, resourceID}
	s.mu.RLock()
	_, known := s.relationLocked(key, parentID)
	s.mu.RUnlock()
	if known {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, durable := s.relationLocked(key, parentID)
	if durable {
		return
	}
	durable = s.db == nil
	if !durable {
		queued := batch != nil && batch.enqueueRelation(resourceParentRow{
			kind: kind, serverID: serverID, resourceID: resourceID, parentID: parentID,
		})
		if !queued {
			if err := s.db.writeParams(sqliteInsertResourceParent, kind, serverID, resourceID, parentID); err != nil {
				if s.logger != nil {
					s.logger.Warnf("idstore: resource ownership could not be persisted: %v", err)
				}
				return // Never expose a binding that will silently change on restart.
			}
			durable = true
		}
		// A queued edge is visible now but durable only at commit. A caller that
		// arrives while it is still pending re-queues (or writes) it itself, so no
		// response depends on another request's commit.
	}
	s.putRelationLocked(key, parentID, durable)
}

func (s *IDStore) relationLocked(key resourceRelationKey, id string) (present, durable bool) {
	p, ok := s.resourceParents[key]
	if !ok {
		return false, false
	}
	return p.lookup(id)
}

func (s *IDStore) resourceParentMatches(kind, serverID, resourceID, parentID string) (matches, known bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	parents, known := s.resourceParents[resourceRelationKey{kind, serverID, resourceID}]
	matches, _ = parents.lookup(parentID)
	return known && matches, known
}

func (s *IDStore) resourceParentIDs(kind, serverID, resourceID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	parents, ok := s.resourceParents[resourceRelationKey{kind, serverID, resourceID}]
	if !ok {
		return nil
	}
	if len(parents.extra) == 0 {
		return []string{parents.first}
	}
	ids := make([]string, 0, 1+len(parents.extra))
	for id := range parents.each {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// One aggregated PlaybackInfo has one public PlaySessionId but each source's
// upstream answer owns its own session. Never send the base copy's session to
// the server/copy chosen by the client.
func (s *IDStore) sessionForSource(publicSession, virtualItem, originalItem string, source *ResolvedID) (string, bool) {
	if publicSession == "" {
		return "", true
	}
	ids := s.resourceParentIDs("source-session", source.ServerID, publicSession+"|"+source.OriginalID)
	if len(ids) > 0 {
		return ids[0], len(ids) == 1
	}
	if session := s.ResolveVirtualID(publicSession); session != nil {
		parent, ok := s.ResourceItem(virtualItem, session, "session")
		return session.OriginalID, ok && session.ServerID == source.ServerID && parent == originalItem
	}
	return publicSession, true // Legacy clients may echo an upstream session.
}

// existingVirtualID returns the virtual id already mapped to this physical
// copy, or "" when none exists. Unlike GetOrCreateVirtualID it never mints a
// mapping or touches a write batch.
func (s *IDStore) existingVirtualID(originalID, serverID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.originalToVirtual[compositeKey(originalID, serverID)]
}

// PhysicalInstances includes verified historical aliases, preserving the
// requested ID's preferred copy. Original IDs alone are never alias evidence.
func (s *IDStore) PhysicalInstances(virtualID string) []AdditionalInstance {
	var instances []AdditionalInstance
	for _, alias := range s.AliasVirtualIDs(virtualID) {
		if resolved := s.ResolveVirtualID(alias); resolved != nil {
			instances = appendIfMissing(instances, AdditionalInstance{resolved.OriginalID, resolved.ServerID})
			for _, other := range resolved.OtherInstances {
				instances = appendIfMissing(instances, other)
			}
		}
	}
	return instances
}

// ResourceItem resolves a source/session to its exact physical item. Legacy
// unbound resources remain usable only when that server has one possible copy.
func (s *IDStore) ResourceItem(virtualItem string, resource *ResolvedID, kind string) (string, bool) {
	if resource == nil {
		return "", false
	}
	var candidates, matched []string
	known := false
	for _, inst := range s.PhysicalInstances(virtualItem) {
		if inst.ServerID != resource.ServerID {
			continue
		}
		candidates = append(candidates, inst.OriginalID)
		owns, registered := s.resourceParentMatches(kind, inst.ServerID, resource.OriginalID, inst.OriginalID)
		known = known || registered
		if owns || !registered && kind == "source" && (resource.OriginalID == inst.OriginalID || resource.OriginalID == "mediasource_"+inst.OriginalID) {
			matched = append(matched, inst.OriginalID)
		}
	}
	if len(matched) == 1 {
		return matched[0], true
	}
	if len(matched) == 0 && !known && len(candidates) == 1 {
		return candidates[0], true
	}
	return "", false
}

// Register before rewriting IDs: these edges must always contain original IDs.
//
// batch may be nil. When the caller already owns a write batch for this operation the
// edges join its commit instead of each costing their own fsync; a page registers one
// edge per episode, so an unbatched list pays one commit per item.
func registerResponseRelations(item map[string]any, serverID string, store *IDStore, batch *idWriteBatch) {
	id, _ := item["Id"].(string)
	series, _ := item["SeriesId"].(string)
	if item["Type"] == "Episode" {
		store.registerResourceParent("episode-series", serverID, id, series, batch)
	}
	if item["Type"] == "Season" {
		store.registerResourceParent("season", serverID, id, series, batch)
	}
	if season, _ := item["SeasonId"].(string); season != "" {
		store.registerResourceParent("season", serverID, season, series, batch)
	}
	for _, source := range asItems(map[string]any{"Items": item["MediaSources"]}) {
		sourceID, _ := source["Id"].(string)
		store.registerResourceParent("source", serverID, sourceID, id, batch)
	}
}

// A deterministic representative is used only to group verified aliases; it is
// not a new client-facing ID and does not rewrite existing watch records.
func (s *IDStore) aliasGroupID(id string) string {
	group := id
	for _, alias := range s.AliasVirtualIDs(id) {
		if strings.Compare(alias, group) < 0 {
			group = alias
		}
	}
	return group
}
