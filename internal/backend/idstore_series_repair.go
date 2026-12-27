package backend

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

var (
	errSeriesRepairChanged  = errors.New("series family changed during repair")
	errSeriesRepairConflict = errors.New("upstream listings disagree about family membership")
)

// A snapshot describes the complete alias family of one selected virtual ID.
// It is taken without any upstream request and re-checked before the repair
// transaction so a family changed in the meantime is never rewritten.
type seriesRepairSnapshot struct {
	ItemID         string
	Primary        AdditionalInstance
	Aliases        []string
	Copies         []AdditionalInstance
	PrimaryByAlias map[string]AdditionalInstance
	Signature      string
}

type seriesRepairApplyInput struct {
	Snapshot      *seriesRepairSnapshot
	Groups        map[AdditionalInstance]int
	DropCopies    map[AdditionalInstance]bool
	RebindGoneTo  *AdditionalInstance
	SeasonOwners  map[AdditionalInstance][]AdditionalInstance
	EpisodeOwners map[AdditionalInstance][]AdditionalInstance
}

type seriesRepairApplyResult struct {
	Copies            int
	Separated         int
	EpisodesSeparated int
}

type seriesRepairPlan struct {
	entries        map[string]*idEntry
	episodeOwners  map[AdditionalInstance]string
	episodeSeries  map[AdditionalInstance][]string
	separations    []episodeSeparation
	separationSeen map[episodeSeparation]bool
	result         seriesRepairApplyResult
}

func (plan *seriesRepairPlan) addSeparation(key episodeSeparation) {
	if plan.separationSeen == nil {
		plan.separationSeen = map[episodeSeparation]bool{}
	}
	if plan.separationSeen[key] {
		return
	}
	plan.separationSeen[key] = true
	plan.separations = append(plan.separations, key)
}

func seriesRepairPairLess(a, b AdditionalInstance) bool {
	if a.ServerID != b.ServerID {
		return a.ServerID < b.ServerID
	}
	return a.OriginalID < b.OriginalID
}

func (s *IDStore) SeriesRepairSnapshot(itemID string) (*seriesRepairSnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry := s.virtualToOriginal[itemID]
	if entry == nil {
		return nil, false
	}
	aliases := s.aliasVirtualIDsLocked(itemID)
	snapshot := &seriesRepairSnapshot{
		ItemID:         itemID,
		Primary:        AdditionalInstance{OriginalID: entry.OriginalID, ServerID: s.serverIDLocked(entry.server)},
		Aliases:        slices.Clone(aliases),
		PrimaryByAlias: make(map[string]AdditionalInstance, len(aliases)),
	}
	for _, alias := range aliases {
		aliasEntry := s.virtualToOriginal[alias]
		if aliasEntry == nil {
			continue
		}
		primary := AdditionalInstance{OriginalID: aliasEntry.OriginalID, ServerID: s.serverIDLocked(aliasEntry.server)}
		snapshot.PrimaryByAlias[alias] = primary
		snapshot.Copies = appendIfMissing(snapshot.Copies, primary)
		for _, other := range aliasEntry.others {
			snapshot.Copies = appendIfMissing(snapshot.Copies, AdditionalInstance{OriginalID: other.OriginalID, ServerID: s.serverIDLocked(other.server)})
		}
	}
	sort.Slice(snapshot.Copies, func(i, j int) bool {
		return seriesRepairPairLess(snapshot.Copies[i], snapshot.Copies[j])
	})
	snapshot.Signature = s.seriesRepairSignatureLocked(aliases)
	return snapshot, true
}

func (s *IDStore) seriesRepairSignatureLocked(family []string) string {
	aliases := slices.Clone(family)
	sort.Strings(aliases)
	var b strings.Builder
	for _, id := range aliases {
		entry := s.virtualToOriginal[id]
		if entry == nil {
			fmt.Fprintf(&b, "%s=missing\n", id)
			continue
		}
		others := s.appendAdditionalLocked(nil, entry)
		sort.Slice(others, func(i, j int) bool { return seriesRepairPairLess(others[i], others[j]) })
		fmt.Fprintf(&b, "%s=%s@%s", id, entry.OriginalID, s.serverIDLocked(entry.server))
		for _, other := range others {
			fmt.Fprintf(&b, "|%s@%s", other.OriginalID, other.ServerID)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (s *IDStore) ApplySeriesRepair(input *seriesRepairApplyInput) (seriesRepairApplyResult, error) {
	if input == nil || input.Snapshot == nil {
		return seriesRepairApplyResult{}, errSeriesRepairChanged
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	snapshot := input.Snapshot
	if s.virtualToOriginal[snapshot.ItemID] == nil {
		return seriesRepairApplyResult{}, errSeriesRepairChanged
	}
	aliases := s.aliasVirtualIDsLocked(snapshot.ItemID)
	if s.seriesRepairSignatureLocked(aliases) != snapshot.Signature {
		return seriesRepairApplyResult{}, errSeriesRepairChanged
	}
	activeCopies := make([]AdditionalInstance, 0, len(snapshot.Copies))
	for _, pair := range snapshot.Copies {
		if input.DropCopies[pair] {
			continue
		}
		if _, ok := input.Groups[pair]; !ok {
			return seriesRepairApplyResult{}, errSeriesRepairConflict
		}
		activeCopies = append(activeCopies, pair)
	}
	if len(activeCopies) == 0 {
		return seriesRepairApplyResult{}, errSeriesRepairConflict
	}
	retainedPair := snapshot.Primary
	if input.DropCopies[retainedPair] {
		if input.RebindGoneTo == nil || input.DropCopies[*input.RebindGoneTo] {
			return seriesRepairApplyResult{}, errSeriesRepairConflict
		}
		retainedPair = *input.RebindGoneTo
	}
	retainedGroup, ok := input.Groups[retainedPair]
	if !ok {
		return seriesRepairApplyResult{}, errSeriesRepairConflict
	}
	groups := map[int]bool{}
	retainedCopies := 0
	for _, pair := range activeCopies {
		group := input.Groups[pair]
		groups[group] = true
		if group == retainedGroup {
			retainedCopies++
		}
	}
	dropped := len(snapshot.Copies) - len(activeCopies)
	if len(groups) < 2 && dropped == 0 {
		return seriesRepairApplyResult{Copies: len(activeCopies)}, nil
	}

	plan := &seriesRepairPlan{
		entries:       map[string]*idEntry{},
		episodeOwners: map[AdditionalInstance]string{},
		episodeSeries: map[AdditionalInstance][]string{},
	}
	if _, _, err := s.stageSeriesRepairFamilyLocked(plan, aliases, activeCopies, input.Groups, input.DropCopies, input.RebindGoneTo); err != nil {
		return seriesRepairApplyResult{}, err
	}
	if err := s.stageSeriesRepairListingsLocked(plan, input.SeasonOwners, input.Groups, retainedGroup, false, nil); err != nil {
		return seriesRepairApplyResult{}, err
	}
	separatedEpisodes := map[string]bool{}
	if err := s.stageSeriesRepairListingsLocked(plan, input.EpisodeOwners, input.Groups, retainedGroup, true, separatedEpisodes); err != nil {
		return seriesRepairApplyResult{}, err
	}
	sort.Slice(plan.separations, func(i, j int) bool {
		if plan.separations[i][0] != plan.separations[j][0] {
			return plan.separations[i][0] < plan.separations[j][0]
		}
		return plan.separations[i][1] < plan.separations[j][1]
	})
	plan.result = seriesRepairApplyResult{
		Copies:            retainedCopies,
		Separated:         len(groups) - 1,
		EpisodesSeparated: len(separatedEpisodes),
	}

	if s.db != nil {
		if err := s.db.withWriteTx(func() error { return s.writeSeriesRepairLocked(plan) }); err != nil {
			return seriesRepairApplyResult{}, err
		}
	}
	s.publishSeriesRepairLocked(plan)
	return plan.result, nil
}

// Stage detached entries for one alias family split into the given groups.
// Existing alias IDs stay with the group of their primary copy (or rebind to
// rebindGoneTo when that primary was confirmed deleted); a group with no
// existing ID mints one. Every entry of a group owns all copies of that group
// once the plan is published.
func (s *IDStore) stageSeriesRepairFamilyLocked(plan *seriesRepairPlan, aliases []string, copies []AdditionalInstance, groups map[AdditionalInstance]int, dropCopies map[AdditionalInstance]bool, rebindGoneTo *AdditionalInstance) (map[int]string, map[int][]string, error) {
	aliases = slices.Clone(aliases)
	sort.Strings(aliases)
	copies = slices.Clone(copies)
	sort.Slice(copies, func(i, j int) bool { return seriesRepairPairLess(copies[i], copies[j]) })

	groupIDs := map[int][]string{}
	groupSet := map[int]bool{}
	for _, pair := range copies {
		groupSet[groups[pair]] = true
	}
	for _, alias := range aliases {
		entry := s.virtualToOriginal[alias]
		if entry == nil {
			return nil, nil, errSeriesRepairChanged
		}
		primary := AdditionalInstance{OriginalID: entry.OriginalID, ServerID: s.serverIDLocked(entry.server)}
		clone := *entry
		if dropCopies[primary] {
			if rebindGoneTo == nil || dropCopies[*rebindGoneTo] {
				return nil, nil, errSeriesRepairConflict
			}
			primary = *rebindGoneTo
			clone.OriginalID = primary.OriginalID
			clone.server = s.internServerLocked(primary.ServerID)
		}
		group, ok := groups[primary]
		if !ok {
			return nil, nil, errSeriesRepairConflict
		}
		clone.others = nil
		clone.durableCount = 0
		clone.persisted = false
		plan.entries[alias] = &clone
		groupIDs[group] = append(groupIDs[group], alias)
		groupSet[group] = true
	}
	groupKeys := make([]int, 0, len(groupSet))
	for group := range groupSet {
		groupKeys = append(groupKeys, group)
	}
	sort.Ints(groupKeys)
	canonical := make(map[int]string, len(groupKeys))
	for _, group := range groupKeys {
		ids := groupIDs[group]
		sort.Strings(ids)
		if len(ids) == 0 {
			var primary AdditionalInstance
			for _, pair := range copies {
				if groups[pair] == group {
					primary = pair
					break
				}
			}
			newID := randomHex(16)
			plan.entries[newID] = s.newEntryLocked(primary.OriginalID, primary.ServerID, idKindResource, 0)
			ids = append(ids, newID)
			groupIDs[group] = ids
		}
		canonical[group] = ids[0]
		for _, id := range ids {
			entry := plan.entries[id]
			entryPrimary := AdditionalInstance{OriginalID: entry.OriginalID, ServerID: s.serverIDLocked(entry.server)}
			entry.others = nil
			entry.durableCount = 0
			for _, pair := range copies {
				if groups[pair] != group || pair == entryPrimary {
					continue
				}
				entry.others = append(entry.others, storedInstance{OriginalID: pair.OriginalID, server: s.internServerLocked(pair.ServerID)})
			}
		}
	}
	for i := 0; i < len(groupKeys); i++ {
		for j := i + 1; j < len(groupKeys); j++ {
			for _, left := range groupIDs[groupKeys[i]] {
				for _, right := range groupIDs[groupKeys[j]] {
					plan.addSeparation(separationKey(left, right))
				}
			}
		}
	}
	return canonical, groupIDs, nil
}

// recordedSeriesOwnerLocked finds the family series that an earlier answer
// recorded as this season's or episode's parent.
func (s *IDStore) recordedSeriesOwnerLocked(copy AdditionalInstance, groups map[AdditionalInstance]int, episode bool) (AdditionalInstance, bool) {
	kind := "season"
	if episode {
		kind = "episode-series"
	}
	parents, ok := s.resourceParents[resourceRelationKey{kind, copy.ServerID, copy.OriginalID}]
	if !ok || len(parents.extra) > 0 {
		return AdditionalInstance{}, false
	}
	owner := AdditionalInstance{OriginalID: parents.first, ServerID: copy.ServerID}
	_, known := groups[owner]
	return owner, known
}

// Split listed season or episode families using only the physical IDs the
// upstreams returned or recorded. A copy is never attributed by its number.
func (s *IDStore) stageSeriesRepairListingsLocked(plan *seriesRepairPlan, owners map[AdditionalInstance][]AdditionalInstance, groups map[AdditionalInstance]int, retainedGroup int, episodes bool, separated map[string]bool) error {
	if len(owners) == 0 {
		return nil
	}
	touched := map[string][]string{}
	for pair, ownerList := range owners {
		if len(ownerList) == 0 {
			return errSeriesRepairConflict
		}
		group, ok := groups[ownerList[0]]
		if !ok {
			return errSeriesRepairConflict
		}
		for _, ownerPair := range ownerList[1:] {
			if otherGroup, ok := groups[ownerPair]; !ok || otherGroup != group {
				return errSeriesRepairConflict
			}
		}
		id := s.originalToVirtual[compositeKey(pair.OriginalID, pair.ServerID)]
		if id == "" {
			continue
		}
		aliases := s.aliasVirtualIDsLocked(id)
		sorted := slices.Clone(aliases)
		sort.Strings(sorted)
		key := strings.Join(sorted, "\x00")
		if _, exists := touched[key]; !exists {
			touched[key] = sorted
		}
	}
	keys := make([]string, 0, len(touched))
	for key := range touched {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		aliases := touched[key]
		copies := s.episodeFamilyCopiesLocked(aliases)
		sort.Slice(copies, func(i, j int) bool { return seriesRepairPairLess(copies[i], copies[j]) })
		copyGroups := make(map[AdditionalInstance]int, len(copies))
		groupSet := map[int]bool{}
		copySeries := make(map[AdditionalInstance][]string, len(copies))
		var unlisted []AdditionalInstance
		for _, copy := range copies {
			ownerList := owners[copy]
			if len(ownerList) == 0 {
				if ownerPair, ok := s.recordedSeriesOwnerLocked(copy, groups, episodes); ok {
					ownerList = []AdditionalInstance{ownerPair}
				} else {
					unlisted = append(unlisted, copy)
					continue
				}
			}
			group := groups[ownerList[0]]
			copyGroups[copy] = group
			seriesIDs := make([]string, 0, len(ownerList))
			for _, ownerPair := range ownerList {
				if ownerPair.OriginalID != "" && !slices.Contains(seriesIDs, ownerPair.OriginalID) {
					seriesIDs = append(seriesIDs, ownerPair.OriginalID)
				}
			}
			sort.Strings(seriesIDs)
			copySeries[copy] = seriesIDs
			groupSet[group] = true
		}
		if len(groupSet) < 2 {
			continue
		}
		// A copy no upstream lists any more has no provable owner. It stays with
		// the retained route instead of blocking the repair for good.
		fallback := retainedGroup
		if !groupSet[retainedGroup] {
			fallback = slices.Min(slices.Collect(maps.Keys(groupSet)))
		}
		for _, copy := range unlisted {
			copyGroups[copy] = fallback
		}
		canonical, _, err := s.stageSeriesRepairFamilyLocked(plan, aliases, copies, copyGroups, nil, nil)
		if err != nil {
			return err
		}
		if !episodes {
			continue
		}
		for _, copy := range copies {
			plan.episodeOwners[copy] = canonical[copyGroups[copy]]
			plan.episodeSeries[copy] = copySeries[copy]
		}
		for group, id := range canonical {
			if group != retainedGroup && separated != nil {
				separated[id] = true
			}
		}
	}
	return nil
}

// One transaction replaces every touched primary row, copy row, separation
// barrier and stored episode owner before memory is updated.
func (s *IDStore) writeSeriesRepairLocked(plan *seriesRepairPlan) error {
	ids := make([]string, 0, len(plan.entries))
	for id := range plan.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE virtual_id=?`, id); err != nil {
			return err
		}
		if err := s.db.execParams(`DELETE FROM image_sources WHERE virtual_id=?`, id); err != nil {
			return err
		}
	}
	for _, id := range ids {
		entry := plan.entries[id]
		row := s.primaryRowLocked(id, entry)
		if err := s.db.execParams(sqliteUpsertIDMapping, row.virtualID, row.originalID, row.serverID, row.effectiveKind(), row.lastSeen); err != nil {
			return err
		}
	}
	for _, id := range ids {
		entry := plan.entries[id]
		for i := range entry.others {
			row := s.additionalRowLocked(id, entry, i)
			if err := s.db.execParams(sqliteInsertAdditionalInstance, row.virtualID, row.originalID, row.serverID); err != nil {
				return err
			}
		}
	}
	for _, key := range plan.separations {
		if err := s.db.execParams(`INSERT OR IGNORE INTO id_episode_separations VALUES(?,?)`, key[0], key[1]); err != nil {
			return err
		}
	}
	exists, err := tableExists(s.db, "episode_inventory_entries")
	if err != nil || !exists {
		return err
	}
	pairs := make([]AdditionalInstance, 0, len(plan.episodeOwners))
	for pair := range plan.episodeOwners {
		pairs = append(pairs, pair)
	}
	sort.Slice(pairs, func(i, j int) bool { return seriesRepairPairLess(pairs[i], pairs[j]) })
	for _, pair := range pairs {
		for _, series := range plan.episodeSeries[pair] {
			if series == "" {
				continue
			}
			// The series column keeps this on the table's key prefix.
			if err := s.db.execParams(`UPDATE episode_inventory_entries SET virtual_item_id=? WHERE server_id=? AND series_original_id=? AND episode_original_id=?`, plan.episodeOwners[pair], pair.ServerID, series, pair.OriginalID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *IDStore) publishSeriesRepairLocked(plan *seriesRepairPlan) {
	if plan == nil {
		return
	}
	if s.episodeSeparations == nil {
		s.episodeSeparations = map[string]map[string]bool{}
	}
	for _, key := range plan.separations {
		s.markEpisodeSeparationLocked(key)
	}
	for id, entry := range plan.entries {
		entry.persisted = true
		entry.durableCount = 0
		for i := range entry.others {
			entry.others[i].durable = true
			entry.durableCount++
		}
		s.virtualToOriginal[id] = entry
		s.deleteDisplaySourceLocked(id)
		delete(s.activeStreamServer, id)
	}
	for key := range s.imageSources {
		id, _, _ := splitImageSourceKey(key)
		if plan.entries[id] != nil {
			s.removeImageLocked(key)
		}
	}
	s.rebuildIndexesLocked()
}
