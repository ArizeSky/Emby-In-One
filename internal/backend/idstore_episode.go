package backend

import (
	"slices"
	"sort"
)

// Only repaired families need durable negative evidence. A later sparse
// catalog, NextUp or detail result must not reconnect them through an alias.
type episodeSeparation [2]string

func separationKey(a, b string) episodeSeparation {
	if a > b {
		a, b = b, a
	}
	return episodeSeparation{a, b}
}

func (s *IDStore) loadEpisodeSeparations() error {
	if err := s.db.exec(`CREATE TABLE IF NOT EXISTS id_episode_separations (
        first_id TEXT NOT NULL, second_id TEXT NOT NULL, PRIMARY KEY(first_id,second_id)
    )`); err != nil {
		return err
	}
	stmt, err := s.db.prepare(`SELECT first_id,second_id FROM id_episode_separations`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	s.episodeSeparations = map[string]map[string]bool{}
	for {
		ok, err := stmt.step()
		if err != nil || !ok {
			return err
		}
		s.markEpisodeSeparationLocked(episodeSeparation{stmt.columnText(0), stmt.columnText(1)})
	}
}

func (s *IDStore) markEpisodeSeparationLocked(key episodeSeparation) {
	for i, id := range key {
		if s.episodeSeparations[id] == nil {
			s.episodeSeparations[id] = map[string]bool{}
		}
		s.episodeSeparations[id][key[1-i]] = true
	}
}

func (s *IDStore) separatedLocked(id, other string) bool {
	if len(s.episodeSeparations) == 0 || other == "" || other == id {
		return false
	}
	peers := s.aliasVirtualIDsLocked(other)
	for _, left := range s.aliasVirtualIDsLocked(id) {
		for _, right := range peers {
			if s.episodeSeparations[left][right] {
				return true
			}
		}
	}
	return false
}

type episodeRepairInput struct {
	facts           map[AdditionalInstance]episodeEvidence
	completeServers map[string]bool
}

// A missing primary can be promoted only after its own server confirmed
// absence. Additional copies carry no public ID of their own.
func (s *IDStore) episodePrimariesKnownLocked(aliases []string, facts map[AdditionalInstance]episodeEvidence, complete map[string]bool) bool {
	for _, alias := range aliases {
		e := s.virtualToOriginal[alias]
		server := s.serverIDLocked(e.server)
		if _, seen := facts[AdditionalInstance{e.OriginalID, server}]; !seen && !complete[server] {
			return false
		}
	}
	return true
}

func (s *IDStore) episodePeersLocked(aliases []string) map[string]bool {
	var peers map[string]bool
	for _, alias := range aliases {
		for peer := range s.episodeSeparations[alias] {
			if peers == nil {
				peers = map[string]bool{}
			}
			peers[peer] = true
		}
	}
	return peers
}

func episodePairLess(a, b AdditionalInstance) bool {
	if a.ServerID != b.ServerID {
		return a.ServerID < b.ServerID
	}
	return a.OriginalID < b.OriginalID
}

type episodeRepair struct {
	entries map[string]*idEntry
	owners  map[AdditionalInstance]string
	blocked []episodeSeparation
}

func (s *IDStore) episodeFamilyCopiesLocked(family []string) []AdditionalInstance {
	var copies []AdditionalInstance
	for _, alias := range family {
		entry := s.virtualToOriginal[alias]
		copies = appendIfMissing(copies, AdditionalInstance{entry.OriginalID, s.serverIDLocked(entry.server)})
		for _, other := range entry.others {
			copies = appendIfMissing(copies, AdditionalInstance{other.OriginalID, s.serverIDLocked(other.server)})
		}
	}
	return copies
}

// Work on detached entries under the store lock. Never publish a deletion,
// even transiently, until SQLite has committed its replacement.
func (s *IDStore) planEpisodeRepairLocked(input *episodeRepairInput) *episodeRepair {
	if input == nil {
		return nil
	}
	facts := input.facts
	plan := &episodeRepair{entries: map[string]*idEntry{}, owners: map[AdditionalInstance]string{}}
	visited := map[string]bool{}
	for pair := range facts {
		id := s.originalToVirtual[compositeKey(pair.OriginalID, pair.ServerID)]
		if id == "" || visited[id] {
			continue
		}
		if entry := s.virtualToOriginal[id]; entry == nil || (len(entry.others) == 0 && len(s.originalIDToVirtual[entry.OriginalID]) == 1) {
			continue
		}
		family := s.aliasVirtualIDsLocked(id)
		copies := s.episodeFamilyCopiesLocked(family)
		primary := map[string]AdditionalInstance{}
		for _, alias := range family {
			visited[alias] = true
			entry := s.virtualToOriginal[alias]
			primary[alias] = AdditionalInstance{entry.OriginalID, s.serverIDLocked(entry.server)}
		}
		groups := episodeRepairGroups(copies, facts)
		if groups == nil {
			continue
		}
		if !s.episodePrimariesKnownLocked(family, facts, input.completeServers) {
			continue
		}
		s.stageEpisodeFamilyLocked(plan, family, copies, primary, groups, facts)
	}
	if len(plan.entries) == 0 {
		return nil
	}
	return plan
}

// Prefer the established route with a listed primary. A missing alias
// primary must not displace the visible route on restart.
func (s *IDStore) stageEpisodeFamilyLocked(plan *episodeRepair, family []string, copies []AdditionalInstance, primary map[string]AdditionalInstance, groups map[AdditionalInstance]int, facts map[AdditionalInstance]episodeEvidence) {
	sort.Slice(copies, func(i, j int) bool {
		return episodePairLess(copies[i], copies[j])
	})
	sort.Slice(family, func(i, j int) bool {
		a, b := family[i], family[j]
		separatedA, separatedB := len(s.episodeSeparations[a]) > 0, len(s.episodeSeparations[b]) > 0
		if separatedA != separatedB {
			return separatedA
		}
		if separatedA {
			return a < b
		}
		if (groups[primary[a]] != 0) != (groups[primary[b]] != 0) {
			return groups[primary[a]] != 0
		}
		if x, y := len(s.virtualToOriginal[a].others), len(s.virtualToOriginal[b].others); x != y {
			return x > y
		}
		return a < b
	})
	anchor := family[0]
	retained := groups[primary[anchor]]
	if retained == 0 {
		// Promote a deterministic observed route, keeping the old physical
		// primary as an additional copy under the very same ID.
		for _, pair := range copies {
			if groups[pair] != 0 {
				primary[anchor] = pair
				retained = groups[pair]
				break
			}
		}
	}
	for _, pair := range copies {
		if groups[pair] == 0 {
			groups[pair] = retained
		}
	}
	owners := map[int]string{}
	for _, alias := range family {
		group := groups[primary[alias]]
		if owners[group] == "" {
			owners[group] = alias
		}
		entry := *s.virtualToOriginal[alias]
		if pair := primary[alias]; pair.OriginalID != entry.OriginalID || pair.ServerID != s.serverIDLocked(entry.server) {
			entry.OriginalID, entry.server = pair.OriginalID, s.internServerLocked(pair.ServerID)
			entry.persisted = false
		}
		entry.others = nil
		entry.durableCount = 0
		plan.entries[alias] = &entry
	}
	// Match each detached group once. Two groups claiming one peer
	// would bridge contradictory evidence, so neither may take that route.
	destinations := map[int]string{}
	claims := map[string]int{}
	if peers := s.episodePeersLocked(family); len(peers) > 0 {
		for _, group := range groups {
			if _, checked := destinations[group]; checked || group == retained {
				continue
			}
			peer := s.returningEpisodePeerLocked(peers, group, groups, facts)
			destinations[group] = peer
			claims[peer]++
		}
	}
	for _, pair := range copies {
		group := groups[pair]
		if peer := destinations[group]; peer != "" && claims[peer] == 1 {
			owners[group] = peer
			s.stageReturningCopyLocked(plan, peer, pair)
		}
		if owners[group] == "" {
			id := randomHex(16)
			owners[group] = id
			primary[id] = pair
			plan.entries[id] = s.newEntryLocked(pair.OriginalID, pair.ServerID, idKindResource, 0)
			family = append(family, id)
		}
		plan.owners[pair] = owners[group]
	}
	for _, alias := range family {
		for _, pair := range copies {
			if pair != primary[alias] && groups[pair] == groups[primary[alias]] {
				s.ensureAdditionalLocked(plan.entries[alias], pair)
			}
		}
	}
	// The association guard traverses aliases. Only the retained routes
	// need a barrier, so a formerly missing alias can be corrected later.
	for group, id := range owners {
		for other, peer := range owners {
			if group < other && id != peer {
				plan.blocked = append(plan.blocked, separationKey(id, peer))
			}
		}
	}
}

// The transaction replaces all additional rows for a touched ID.
func (s *IDStore) stageReturningCopyLocked(plan *episodeRepair, peer string, pair AdditionalInstance) {
	if plan.entries[peer] == nil {
		entry := *s.virtualToOriginal[peer]
		entry.others = slices.Clone(entry.others)
		for i := range entry.others {
			entry.others[i].durable = false
		}
		entry.durableCount = 0
		plan.entries[peer] = &entry
	}
	s.ensureAdditionalLocked(plan.entries[peer], pair)
}

// Reuse an earlier split's ID only when one observed peer agrees with all
// newly detached copies. Coordinate alone is insufficient to cross a barrier.
func (s *IDStore) returningEpisodePeerLocked(peers map[string]bool, group int, groups map[AdditionalInstance]int, facts map[AdditionalInstance]episodeEvidence) string {
	match := ""
	for peer := range peers {
		if s.virtualToOriginal[peer] == nil {
			continue
		}
		seen, conflict := false, false
		for _, pair := range s.episodeFamilyCopiesLocked(s.aliasVirtualIDsLocked(peer)) {
			other, ok := facts[pair]
			if !ok {
				continue
			}
			seen = true
			for candidate, n := range groups {
				if n != group {
					continue
				}
				current := facts[candidate]
				same, different := sharedProviders(current.facts, other.facts)
				if current.coordinate != other.coordinate || !same || different {
					conflict = true
				}
			}
		}
		if seen && !conflict {
			if match != "" {
				return ""
			}
			match = peer
		}
	}
	return match
}

// Coordinates support a sparse historical association until they diverge.
// A matching provider can still identify a renumbered copy.
func episodeRepairGroups(copies []AdditionalInstance, facts map[AdditionalInstance]episodeEvidence) map[AdditionalInstance]int {
	observed := make([]AdditionalInstance, 0, len(copies))
	for _, pair := range copies {
		if _, ok := facts[pair]; ok {
			observed = append(observed, pair)
		}
	}
	copies = observed
	// Keep an ambiguous coordinate intact without preventing another,
	// independently renumbered coordinate from separating.
	collapsed := map[episodeCoordinate]bool{}
	for i, pair := range copies {
		current := facts[pair]
		for _, prior := range copies[:i] {
			if current.coordinate != facts[prior].coordinate {
				continue
			}
			same, diff := sharedProviders(current.facts, facts[prior].facts)
			if same == diff {
				collapsed[current.coordinate] = true
			}
		}
	}
	together := func(a, b episodeEvidence) bool {
		if a.coordinate == b.coordinate && collapsed[a.coordinate] {
			return true
		}
		same, _ := sharedProviders(a.facts, b.facts)
		return same
	}
	groups := map[AdditionalInstance]int{}
	count := 0
	for i, pair := range copies {
		for _, prior := range copies[:i] {
			if together(facts[pair], facts[prior]) {
				groups[pair] = groups[prior]
				break
			}
		}
		if groups[pair] == 0 {
			count++
			groups[pair] = count
		}
		// A bridge with conflicting evidence is not safe to cut.
		for _, prior := range copies[:i] {
			if together(facts[pair], facts[prior]) != (groups[prior] == groups[pair]) {
				return nil
			}
		}
	}
	if count < 2 {
		return nil
	}
	return groups
}

func (s *IDStore) writeEpisodeRepair(plan *episodeRepair) error {
	if plan == nil {
		return nil
	}
	for id := range plan.entries {
		if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE virtual_id=?`, id); err != nil {
			return err
		}
		if err := s.db.execParams(`DELETE FROM image_sources WHERE virtual_id=?`, id); err != nil {
			return err
		}
	}
	for _, key := range plan.blocked {
		if err := s.db.execParams(`INSERT OR IGNORE INTO id_episode_separations VALUES(?,?)`, key[0], key[1]); err != nil {
			return err
		}
	}
	exists, err := tableExists(s.db, "episode_inventory_entries")
	if err != nil || !exists {
		return err
	}
	for pair, id := range plan.owners {
		if err := s.db.execParams(`UPDATE episode_inventory_entries SET virtual_item_id=? WHERE server_id=? AND episode_original_id=?`, id, pair.ServerID, pair.OriginalID); err != nil {
			return err
		}
	}
	return nil
}

func (s *IDStore) publishEpisodeRepairLocked(plan *episodeRepair) {
	if plan == nil {
		return
	}
	if s.episodeSeparations == nil {
		s.episodeSeparations = map[string]map[string]bool{}
	}
	for _, key := range plan.blocked {
		s.markEpisodeSeparationLocked(key)
	}
	for pair, id := range plan.owners {
		s.originalToVirtual[compositeKey(pair.OriginalID, pair.ServerID)] = id
		ids := s.originalIDToVirtual[pair.OriginalID]
		s.originalIDToVirtual[pair.OriginalID] = slices.DeleteFunc(ids, func(id string) bool { return plan.entries[id] != nil })
	}
	for id, entry := range plan.entries {
		s.virtualToOriginal[id] = entry
		s.deleteDisplaySourceLocked(id)
		delete(s.activeStreamServer, id)
		for _, pair := range s.appendAdditionalLocked([]AdditionalInstance{{entry.OriginalID, s.serverIDLocked(entry.server)}}, entry) {
			ids := s.originalIDToVirtual[pair.OriginalID]
			if !slices.Contains(ids, id) {
				s.originalIDToVirtual[pair.OriginalID] = append(ids, id)
			}
		}
	}
	for key := range s.imageSources {
		id, _, _ := splitImageSourceKey(key)
		if plan.entries[id] != nil {
			s.removeImageLocked(key)
		}
	}
	s.bumpAliasGenerationLocked()
}
