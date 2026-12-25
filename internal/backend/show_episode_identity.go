package backend

import "sort"

type episodeCoordinate struct{ season, number int }

type episodeEvidence struct {
	coordinate episodeCoordinate
	facts      dedupFacts
}

type episodeListingCopy struct {
	pair AdditionalInstance
	episodeEvidence
}

type showIdentityGroup struct {
	virtualID  string
	coordinate episodeCoordinate
	members    []dedupFacts
}

const (
	episodeUnmapped = iota
	episodeMapped
	episodeAssociated
	episodeSeparated
)

type episodeFamily struct {
	id         string
	primary    AdditionalInstance
	coordinate episodeCoordinate
	copies     []*episodeListingCopy
	priority   int
	selected   AdditionalInstance
	deferred   bool
}

// Keep the first copy's existing route. Alias traversal is for membership,
// not a reason to replace a public ID with a lexicographically smaller one.
func (s *IDStore) episodeFamilies(copies []episodeListingCopy, state *showListAvailability) ([]*episodeFamily, *episodeRepairInput) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	byAlias := make(map[string]*episodeFamily)
	var buckets [episodeSeparated + 1][]*episodeFamily
	for i := range copies {
		copy := &copies[i]
		id := s.originalToVirtual[compositeKey(copy.pair.OriginalID, copy.pair.ServerID)]
		family := byAlias[id]
		if family == nil {
			family = &episodeFamily{id: id, coordinate: copy.coordinate, selected: copy.pair}
			if id != "" {
				family.priority = episodeMapped
				aliases := s.aliasVirtualIDsLocked(id)
				if len(aliases) > 1 || len(s.virtualToOriginal[id].others) > 0 {
					family.priority = episodeAssociated
				}
				for _, alias := range aliases {
					byAlias[alias] = family
					if len(s.episodeSeparations[alias]) > 0 && (family.priority != episodeSeparated || alias < family.id) {
						// The split retained this ID for its primary's watch state.
						family.id = alias
						family.priority = episodeSeparated
					}
				}
				entry := s.virtualToOriginal[family.id]
				family.primary = AdditionalInstance{entry.OriginalID, s.serverIDLocked(entry.server)}
			}
			buckets[family.priority] = append(buckets[family.priority], family)
		}
		family.copies = append(family.copies, copy)
		if copy.pair == family.primary || (family.selected != family.primary && episodePairLess(copy.pair, family.selected)) {
			family.selected = copy.pair
			family.coordinate = copy.coordinate
		}
	}
	// A first-time join must choose the same separated ID as a later
	// lookup through the combined alias family.
	families := buckets[episodeSeparated]
	sort.Slice(families, func(i, j int) bool { return families[i].id < families[j].id })
	for i := episodeAssociated; i >= episodeUnmapped; i-- {
		families = append(families, buckets[i]...)
	}
	var repair *episodeRepairInput
	settled := state != nil && state.confirmed && !state.incomplete
	for _, family := range families {
		if len(family.copies) < 2 || !family.possibleConflict() {
			continue
		}
		observed := make(map[AdditionalInstance]episodeEvidence, len(family.copies))
		for _, copy := range family.copies {
			observed[copy.pair] = copy.episodeEvidence
		}
		// Unlisted copies supply no evidence. Recheck the observed
		// partition against the live aliases under the commit lock.
		aliases := s.aliasVirtualIDsLocked(family.id)
		physical := s.episodeFamilyCopiesLocked(aliases)
		if episodeRepairGroups(physical, observed) == nil {
			continue
		}
		// A family that has to wait stays closed: a new sparse copy could
		// make its later separation impossible.
		if !settled || !s.episodePrimariesKnownLocked(aliases, observed, state.completeServers) {
			family.deferred = true
			continue
		}
		if repair == nil {
			repair = &episodeRepairInput{facts: make(map[AdditionalInstance]episodeEvidence), completeServers: state.completeServers}
		}
		for pair, evidence := range observed {
			repair.facts[pair] = evidence
		}
		// A returning copy may belong to an already separated episode.
		for peer := range s.episodePeersLocked(aliases) {
			if other := byAlias[peer]; other != nil && !other.possibleConflict() {
				for _, copy := range other.copies {
					repair.facts[copy.pair] = copy.episodeEvidence
				}
			}
		}
	}
	return families, repair
}

// The common case only needs one pass over the provider fields.
func (f *episodeFamily) possibleConflict() bool {
	seen := map[string]string{}
	for _, copy := range f.copies {
		if copy.coordinate != f.coordinate {
			return true
		}
		for key, value := range copy.facts.providers {
			if prior := seen[key]; prior != "" && prior != value {
				return true
			}
			seen[key] = value
		}
	}
	return false
}

func (f *episodeFamily) unconfirmedRenumbering() bool {
	for i, copy := range f.copies {
		if copy.coordinate == f.coordinate {
			continue
		}
		for j, other := range f.copies {
			if i == j || copy.coordinate == other.coordinate {
				continue
			}
			if same, _ := sharedProviders(copy.facts, other.facts); !same {
				return true
			}
		}
	}
	return false
}

func (f *episodeFamily) compatible(group *showIdentityGroup) bool {
	for _, copy := range f.copies {
		if !episodeGroupAccepts(group.members, copy.facts) {
			return false
		}
	}
	return true
}

// Group historical copies before parental filtering. If evidence cannot safely
// split one family, retain its row and let every visible copy supply metadata.
func (a *App) registerEpisodePages(pages []showInstancePage, batch *idWriteBatch, state *showListAvailability) map[AdditionalInstance]*showIdentityGroup {
	count := 0
	for _, page := range pages {
		count += len(page.rows)
	}
	copies := make([]episodeListingCopy, 0, count)
	for _, page := range pages {
		for _, item := range page.rows {
			pair := AdditionalInstance{itemID(item), page.instance.ServerID}
			registerResponseRelations(item, pair.ServerID, a.IDStore, batch)
			season, ok := numericInt(item["ParentIndexNumber"])
			index, numbered := numericInt(item["IndexNumber"])
			if !ok || !numbered || pair.OriginalID == "" {
				continue
			}
			copies = append(copies, episodeListingCopy{pair, episodeEvidence{episodeCoordinate{season, index}, dedupFactsOf(item)}})
		}
	}
	families, conflicts := a.IDStore.episodeFamilies(copies, state)
	if conflicts != nil {
		repair := a.IDStore.beginWriteBatch()
		repair.episodeFacts = conflicts
		if err := repair.commit(); err != nil {
			state.persistErr = err
			return nil
		}
		// A concurrent association may have changed the primary set.
		families, conflicts = a.IDStore.episodeFamilies(copies, state)
		if conflicts != nil {
			state.incomplete = true
		}
	}
	groups := make(map[episodeCoordinate][]*showIdentityGroup, len(families))
	byPair := make(map[AdditionalInstance]*showIdentityGroup, len(copies))
	for _, family := range families {
		if family.deferred || family.unconfirmedRenumbering() {
			if state != nil {
				state.incomplete = true
			}
			// Keep this unresolved family isolated from any new associations.
			group := &showIdentityGroup{virtualID: family.id, coordinate: family.coordinate}
			for _, copy := range family.copies {
				byPair[copy.pair] = group
			}
			continue
		}
		var group *showIdentityGroup
		first := family.copies[0].pair
		for _, candidate := range groups[family.coordinate] {
			if family.compatible(candidate) && batch.AssociateAdditionalInstance(candidate.virtualID, first.OriginalID, first.ServerID) {
				group = candidate
				break
			}
		}
		if group == nil {
			id := batch.GetOrCreateVirtualID(first.OriginalID, first.ServerID)
			if family.priority == episodeSeparated {
				id = family.id
			}
			group = &showIdentityGroup{virtualID: id, coordinate: family.coordinate, members: make([]dedupFacts, 0, len(family.copies))}
			groups[family.coordinate] = append(groups[family.coordinate], group)
		}
		for _, copy := range family.copies {
			group.members = append(group.members, copy.facts)
			byPair[copy.pair] = group
		}
	}
	return byPair
}
