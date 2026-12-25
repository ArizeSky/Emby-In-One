package backend

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

// dedupFacts carries identity evidence collected for one media item. Provider
// identifiers are namespaced by provider, and their lookup keys also include the
// media type so a Movie id cannot collide with a Series/Episode id.
type dedupFacts struct {
	typ               string
	providers         map[string]string
	name              string // lower-cased and trimmed
	year              string // empty when the upstream did not send one
	episodeSignatures []episodeDedupSignature
}

type episodeDedupSignature struct {
	season       int
	episode      int
	seriesGroups map[string]struct{}
}

func dedupFactsOf(item map[string]any) dedupFacts {
	f := dedupFacts{}
	f.typ, _ = item["Type"].(string)
	f.name, _ = item["Name"].(string)
	f.name = strings.ToLower(strings.TrimSpace(f.name))
	if y, ok := numericInt(item["ProductionYear"]); ok && y > 0 {
		f.year = strconv.Itoa(y)
	}
	if providerIDs, ok := item["ProviderIds"].(map[string]any); ok {
		f.providers = make(map[string]string, len(providerIDs))
		for provider, rawID := range providerIDs {
			id, ok := rawID.(string)
			provider = strings.ToLower(strings.TrimSpace(provider))
			id = strings.TrimSpace(id)
			if ok && provider != "" && id != "" {
				f.providers[provider] = id
			}
		}
	}
	return f
}

func providerBucketKey(facts dedupFacts, provider, providerID string) string {
	return strings.ToLower(strings.TrimSpace(facts.typ)) + "\x00" + provider + "\x00" + providerID
}

// providerIdentityMatch returns whether the records share a strong provider ID
// and whether their strong evidence conflicts. If both sides have provider IDs
// but no same-provider match, they are not allowed to fall through to title/year
// heuristics (including same-number IDs from different provider namespaces).
func providerIdentityMatch(a, b dedupFacts) (matched, conflict bool) {
	if a.typ != b.typ {
		return false, true
	}
	if len(a.providers) == 0 || len(b.providers) == 0 {
		return false, false
	}
	matched = false
	for provider, aID := range a.providers {
		if bID, ok := b.providers[provider]; ok {
			if aID != bID {
				return false, true
			}
			matched = true
		}
	}
	if matched {
		return true, false
	}
	return false, true
}

func movieSeriesMatch(a, b dedupFacts) bool {
	if a.typ != b.typ || (a.typ != "Movie" && a.typ != "Series") {
		return false
	}
	if matched, conflict := providerIdentityMatch(a, b); matched {
		return true
	} else if conflict {
		return false
	}
	return a.name != "" && a.name == b.name && a.year != "" && a.year == b.year
}

func episodeSeriesSignature(item map[string]any, serverID string, seriesGroups func(serverID, seriesID string) map[string]struct{}) (episodeDedupSignature, bool) {
	seriesID, _ := item["SeriesId"].(string)
	seriesID = strings.TrimSpace(seriesID)
	season, hasSeason := numericInt(item["ParentIndexNumber"])
	episode, hasEpisode := numericInt(item["IndexNumber"])
	if serverID == "" || seriesID == "" || !hasSeason || !hasEpisode || season < 0 || episode < 0 {
		return episodeDedupSignature{}, false
	}
	return episodeDedupSignature{season: season, episode: episode, seriesGroups: seriesGroups(serverID, seriesID)}, true
}

func (s *IDStore) episodeSeriesGroups(virtualID string) map[string]struct{} {
	aliases := s.AliasVirtualIDs(virtualID)
	groups := make(map[string]struct{}, len(aliases))
	for _, alias := range aliases {
		groups[alias] = struct{}{}
	}
	return groups
}

func episodeSignaturesMatch(a, b []episodeDedupSignature) bool {
	for _, left := range a {
		for _, right := range b {
			if left.season != right.season || left.episode != right.episode {
				continue
			}
			for group := range left.seriesGroups {
				if _, ok := right.seriesGroups[group]; ok {
					return true
				}
			}
		}
	}
	return false
}

func episodeMatch(a, b dedupFacts) bool {
	if a.typ != "Episode" || b.typ != "Episode" {
		return false
	}
	if matched, conflict := providerIdentityMatch(a, b); matched {
		return true
	} else if conflict {
		return false
	}
	return episodeSignaturesMatch(a.episodeSignatures, b.episodeSignatures)
}

type dedupSeenEntry struct {
	virtualID   string
	mergedIndex int
	serverID    string
	originalID  string
	facts       dedupFacts
}

func episodeSignatureBucketKey(group string, signature episodeDedupSignature) string {
	return group + "\x00" + strconv.Itoa(signature.season) + "\x00" + strconv.Itoa(signature.episode)
}

func appendSeenEntry(entries []*dedupSeenEntry, candidate *dedupSeenEntry) []*dedupSeenEntry {
	for _, entry := range entries {
		if entry == candidate {
			return entries
		}
	}
	return append(entries, candidate)
}

func mergeDedupFacts(dst *dedupFacts, src dedupFacts) {
	if dst.providers == nil && len(src.providers) != 0 {
		dst.providers = map[string]string{}
	}
	for provider, providerID := range src.providers {
		if _, exists := dst.providers[provider]; !exists {
			dst.providers[provider] = providerID
		}
	}
	if dst.name == "" {
		dst.name = src.name
	}
	if dst.year == "" {
		dst.year = src.year
	}
	dst.episodeSignatures = append(dst.episodeSignatures, src.episodeSignatures...)
}

// containsChinese checks if a string contains CJK Unified Ideographs (U+4E00–U+9FA5).
func containsChinese(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FA5 {
			return true
		}
	}
	return false
}

// isBetterMetadata returns true if the candidate item from candidateServerID has
// better metadata than the existing item from existingServerID, using a 5-level
// priority: priorityMetadata flag → Primary image present → Chinese in Overview
// → longer Overview → earlier upstream order.
func isBetterMetadata(existing map[string]any, existingServerID string, candidate map[string]any, candidateServerID string, cfg Config) bool {
	// 1. priorityMetadata flag
	existingPriority := false
	candidatePriority := false
	existingOrder := len(cfg.Upstream)
	candidateOrder := len(cfg.Upstream)
	for idx, u := range cfg.Upstream {
		if u.ID == existingServerID {
			existingPriority = u.PriorityMetadata
			existingOrder = idx
		}
		if u.ID == candidateServerID {
			candidatePriority = u.PriorityMetadata
			candidateOrder = idx
		}
	}
	if candidatePriority && !existingPriority {
		return true
	}
	if existingPriority && !candidatePriority {
		return false
	}

	// 2. Chinese in Overview. Four-level rule (plan §6.4): priorityMetadata →
	// Chinese Overview → longer Overview → server order. A poster never reorders
	// the metadata choice; a missing Primary image is filled separately below.
	existingOverview, _ := existing["Overview"].(string)
	candidateOverview, _ := candidate["Overview"].(string)
	hasChinese1 := containsChinese(existingOverview)
	hasChinese2 := containsChinese(candidateOverview)
	if hasChinese2 && !hasChinese1 {
		return true
	}
	if hasChinese1 && !hasChinese2 {
		return false
	}

	// 3. Longer Overview
	if len(candidateOverview) > len(existingOverview) {
		return true
	}
	if len(existingOverview) > len(candidateOverview) {
		return false
	}

	// 4. Lower server index (order in cfg.Upstream)
	return candidateOrder < existingOrder
}

// hasPrimaryImage reports whether the item carries a Primary image tag, the
// marker Emby sets for a poster. Both the string-hash form and the boolean form
// appear in the wild, so accept either.
func hasPrimaryImage(item map[string]any) bool {
	tags, ok := item["ImageTags"].(map[string]any)
	if !ok {
		return false
	}
	switch v := tags["Primary"].(type) {
	case string:
		return v != ""
	case bool:
		return v
	}
	return false
}

func (a *App) mergedItemsPayload(results []upstreamItemsResult, clientUserID string) map[string]any {
	return a.mergedItemsPayloadWithOptions(results, clientUserID, mergeOptions{})
}

func (a *App) mergedItemsPayloadWithOptions(results []upstreamItemsResult, clientUserID string, opts mergeOptions) map[string]any {
	merged := a.mergeRoundRobinItemsWithOptions(results, clientUserID, opts)
	return map[string]any{
		"Items":            toAnySlice(merged),
		"TotalRecordCount": len(merged),
		"StartIndex":       0,
	}
}

// mergeOptions selects which durable facts a merge records.
type mergeOptions struct {
	// identityOnly keeps the identity registration a merge performs (virtual
	// mappings and alias-family associations) and skips every display/image
	// source write plus the merge-level relation registration. The restricted
	// user's first pass uses it: it must learn the identities of copies the user
	// may not see, without publishing those copies as the display/image route of
	// the shared virtual id (review C-14).
	//
	// ID rewriting itself still records the physical ownership edges it needs
	// (id_resource_parents) and the virtual mappings, because those are identity
	// facts of the rewrite, not a display/image route; they are what the second,
	// visible merge and the image handler resolve against.
	identityOnly bool
	deferPersist bool // only the emitted page needs durable mappings
}

// mergeRoundRobinItems interleaves results while deduplicating only on
// type-scoped strong provider IDs, strict name+year fallback, or a trusted
// episode-series identity plus season/episode coordinates.
func (a *App) mergeRoundRobinItems(results []upstreamItemsResult, clientUserID string) []map[string]any {
	return a.mergeRoundRobinItemsWithOptions(results, clientUserID, mergeOptions{})
}

// mergeRoundRobinIdentityFacts is the identity-only merge: it keeps the virtual
// mappings and alias associations a normal merge establishes and writes no
// display/image source. Callers that only need identity evidence before a
// permission filter must use it so a denied copy never becomes the global display
// route of a virtual id.
func (a *App) mergeRoundRobinIdentityFacts(results []upstreamItemsResult, clientUserID string) []map[string]any {
	return a.mergeRoundRobinItemsWithOptions(results, clientUserID, mergeOptions{identityOnly: true, deferPersist: true})
}

// mergeRoundRobinItemsWithOptions interleaves results while deduplicating only on
// type-scoped strong provider IDs, strict name+year fallback, or a trusted
// episode-series identity plus season/episode coordinates.
func (a *App) mergeRoundRobinItemsWithOptions(results []upstreamItemsResult, clientUserID string, opts mergeOptions) []map[string]any {
	// Every item of a merged list mints its own mappings, and the loop rewrites
	// them one item at a time. Collect them in one batch so a page costs one
	// commit instead of one per item (and one per ID inside it).
	batch := a.IDStore.beginWriteBatch()
	defer batch.commit()
	return a.mergeRoundRobinItemsInto(results, clientUserID, opts, batch)
}

func (a *App) mergeRoundRobinItemsInto(results []upstreamItemsResult, clientUserID string, opts mergeOptions, batch *idWriteBatch) []map[string]any {
	cfg := a.ConfigStore.Snapshot()
	batch.deferred = opts.deferPersist
	batch.pageScoped = opts.deferPersist
	merged := make([]map[string]any, 0)
	seenProviders := map[string][]*dedupSeenEntry{}
	seenName := map[string][]*dedupSeenEntry{}
	seenEpisode := map[string][]*dedupSeenEntry{}
	var entries []*dedupSeenEntry
	seriesIdentities := map[AdditionalInstance]map[string]struct{}{}
	aliasGeneration := a.IDStore.AliasGeneration()
	seriesGroups := func(serverID, seriesID string) map[string]struct{} {
		// A Series association found during the merge can change the alias
		// family of a later episode, even for a pair we already looked up.
		if current := a.IDStore.AliasGeneration(); aliasGeneration != current {
			clear(seriesIdentities)
			aliasGeneration = current
		}
		key := AdditionalInstance{ServerID: serverID, OriginalID: seriesID}
		groups := seriesIdentities[key]
		if groups == nil {
			groups = a.IDStore.episodeSeriesGroups(batch.GetOrCreateVirtualID(seriesID, serverID))
			seriesIdentities[key] = groups
		}
		return groups
	}

	addEntryIndexes := func(entry *dedupSeenEntry) {
		for provider, providerID := range entry.facts.providers {
			key := providerBucketKey(entry.facts, provider, providerID)
			seenProviders[key] = appendSeenEntry(seenProviders[key], entry)
		}
		if (entry.facts.typ == "Movie" || entry.facts.typ == "Series") && entry.facts.name != "" {
			seenName[entry.facts.name] = appendSeenEntry(seenName[entry.facts.name], entry)
		}
		if entry.facts.typ == "Episode" {
			for _, signature := range entry.facts.episodeSignatures {
				for group := range signature.seriesGroups {
					key := episodeSignatureBucketKey(group, signature)
					seenEpisode[key] = appendSeenEntry(seenEpisode[key], entry)
				}
			}
		}
	}

	// Only servers contributing several results can have overlapping containers.
	owners := make(map[string]map[string]int)
	maxLen := 0
	for _, result := range results {
		if ids, seen := owners[result.ServerID]; !seen {
			owners[result.ServerID] = nil
		} else if ids == nil {
			owners[result.ServerID] = make(map[string]int)
		}
		if len(result.Items) > maxLen {
			maxLen = len(result.Items)
		}
	}

	for i := 0; i < maxLen; i++ {
		for source, result := range results {
			if i >= len(result.Items) {
				continue
			}
			item := result.Items[i]
			originalID, _ := item["Id"].(string)
			if originalID == "" {
				rewriteResponseIDsInto(item, result.ServerID, a.IDStore, cfg.Server.ID, clientUserID, batch)
				merged = append(merged, item)
				continue
			}

			if ids := owners[result.ServerID]; ids != nil {
				// Repeated playlist entries within the owning result are intentional.
				if owner, seen := ids[originalID]; seen && owner != source {
					continue
				}
				ids[originalID] = source
			}
			facts := dedupFactsOf(item)
			if facts.typ == "Episode" {
				if signature, ok := episodeSeriesSignature(item, result.ServerID, seriesGroups); ok {
					facts.episodeSignatures = append(facts.episodeSignatures, signature)
				}
			}

			var candidates []*dedupSeenEntry
			candidateSet := map[*dedupSeenEntry]struct{}{}
			addCandidates := func(bucket []*dedupSeenEntry) {
				for _, candidate := range bucket {
					if _, exists := candidateSet[candidate]; exists {
						continue
					}
					candidateSet[candidate] = struct{}{}
					candidates = append(candidates, candidate)
				}
			}
			switch facts.typ {
			case "Movie", "Series":
				for provider, providerID := range facts.providers {
					addCandidates(seenProviders[providerBucketKey(facts, provider, providerID)])
				}
				addCandidates(seenName[facts.name])
			case "Episode":
				for provider, providerID := range facts.providers {
					addCandidates(seenProviders[providerBucketKey(facts, provider, providerID)])
				}
				for _, signature := range facts.episodeSignatures {
					for group := range signature.seriesGroups {
						addCandidates(seenEpisode[episodeSignatureBucketKey(group, signature)])
					}
				}
			}

			var entry *dedupSeenEntry
			for _, candidate := range candidates {
				matches := false
				switch facts.typ {
				case "Movie", "Series":
					matches = movieSeriesMatch(facts, candidate.facts)
				case "Episode":
					matches = episodeMatch(facts, candidate.facts)
				}
				if matches && batch.AssociateAdditionalInstance(candidate.virtualID, originalID, result.ServerID) {
					entry = candidate
					break
				}
			}

			if entry != nil {
				if !opts.identityOnly {
					registerResponseRelations(item, result.ServerID, a.IDStore, batch)
				}
				base := merged[entry.mergedIndex]
				baseHasImage := hasPrimaryImage(base)
				candidateHasImage := hasPrimaryImage(item)
				oldServerID := entry.serverID
				oldOriginalID := entry.originalID
				if isBetterMetadata(base, entry.serverID, item, result.ServerID, cfg) {
					delete(item, "Id")
					rewriteResponseIDsInto(item, result.ServerID, a.IDStore, cfg.Server.ID, clientUserID, batch)
					item["Id"] = entry.virtualID
					merged[entry.mergedIndex] = item
					entry.serverID = result.ServerID
					entry.originalID = originalID
					if !candidateHasImage && baseHasImage && !opts.identityOnly {
						if tag, ok := primaryImageTag(base); ok {
							copyPrimaryImageFields(item, base)
							batch.SetImageSource(entry.virtualID, "Primary", tag, oldServerID, oldOriginalID)
						}
					}
				} else if !baseHasImage && candidateHasImage && !opts.identityOnly {
					if tag, ok := primaryImageTag(item); ok {
						copyPrimaryImageFields(base, item)
						batch.SetImageSource(entry.virtualID, "Primary", tag, result.ServerID, originalID)
					}
				}
				// Retain every newly verified provider/signature fact so a later
				// incomplete copy cannot bridge two conflicting identity groups.
				mergeDedupFacts(&entry.facts, facts)
				addEntryIndexes(entry)
				continue
			}

			// First occurrence: keep the virtual ID, rewrite everything else.
			if !opts.identityOnly {
				registerResponseRelations(item, result.ServerID, a.IDStore, batch)
			}
			virtualID := batch.GetOrCreateVirtualID(originalID, result.ServerID)
			entry = &dedupSeenEntry{virtualID: virtualID, mergedIndex: len(merged), serverID: result.ServerID, originalID: originalID, facts: facts}
			entries = append(entries, entry)
			addEntryIndexes(entry)
			delete(item, "Id")
			rewriteResponseIDsInto(item, result.ServerID, a.IDStore, cfg.Server.ID, clientUserID, batch)
			item["Id"] = virtualID
			merged = append(merged, item)
		}
	}

	// Record each group's display-winning instance so image routing only uses the
	// upstream that actually owns the advertised image tags. An identity-only
	// merge deliberately leaves this global routing state alone: the copies it
	// registered may be invisible to the requesting user, and the visible merge
	// that follows a permission filter writes the sources for what is actually
	// served (review C-14).
	if !opts.identityOnly {
		displays := make(map[string]AdditionalInstance, len(entries))
		for _, entry := range entries {
			if entry.virtualID != "" && entry.serverID != "" && entry.originalID != "" {
				displays[entry.virtualID] = AdditionalInstance{ServerID: entry.serverID, OriginalID: entry.originalID}
			}
			if entry.mergedIndex >= 0 && entry.mergedIndex < len(merged) {
				recordImageSourceTags(batch, entry.virtualID, entry.serverID, entry.originalID, merged[entry.mergedIndex])
			}
		}
		a.IDStore.setDisplaySources(displays)
	}

	return merged
}

// primaryImageTag returns the Primary poster hash when the item carries a usable
// string tag. A boolean-only marker has no hash and cannot form an image URL.
func primaryImageTag(item map[string]any) (string, bool) {
	tags, ok := item["ImageTags"].(map[string]any)
	if !ok {
		return "", false
	}
	if tag, ok := tags["Primary"].(string); ok && tag != "" {
		return tag, true
	}
	return "", false
}

// copyPrimaryImageFields copies only the Primary poster fields from src into dst,
// keeping dst's own other ImageTags entries and every other field untouched
// (plan §6.4.1: never overwrite the display record's identity/metadata).
func copyPrimaryImageFields(dst, src map[string]any) {
	srcTags, ok := src["ImageTags"].(map[string]any)
	if !ok {
		return
	}
	primary, ok := srcTags["Primary"].(string)
	if !ok || primary == "" {
		return
	}
	dstTags, ok := dst["ImageTags"].(map[string]any)
	if !ok {
		dstTags = map[string]any{}
		dst["ImageTags"] = dstTags
	}
	dstTags["Primary"] = primary
	if ar, ok := src["PrimaryImageAspectRatio"]; ok {
		dst["PrimaryImageAspectRatio"] = ar
	}
}

type imageTagRef struct{ imageType, tag string }

// fillMissingImages copies the image types dst lacks from src and returns the
// copied tags, whose owner the caller must record so that image requests reach
// it. Images dst already has are never replaced.
func fillMissingImages(dst, src map[string]any) []imageTagRef {
	var added []imageTagRef
	existing, _ := dst["ImageTags"].(map[string]any)
	tags := maps.Clone(existing)
	if tags == nil {
		tags = map[string]any{}
	}
	srcTags, _ := src["ImageTags"].(map[string]any)
	for imageType, raw := range srcTags {
		tag, _ := raw.(string)
		if have := tags[imageType]; tag == "" || have != nil && have != "" && have != false {
			continue
		}
		tags[imageType] = tag
		added = append(added, imageTagRef{imageType, tag})
		if ratio, ok := src["PrimaryImageAspectRatio"]; ok && imageType == "Primary" {
			dst["PrimaryImageAspectRatio"] = ratio
		}
	}
	if len(added) > 0 {
		dst["ImageTags"] = tags
	}
	if have, _ := dst["BackdropImageTags"].([]any); len(have) == 0 {
		if backdrops, _ := src["BackdropImageTags"].([]any); len(backdrops) > 0 {
			dst["BackdropImageTags"] = slices.Clone(backdrops)
			for _, raw := range backdrops {
				if tag, _ := raw.(string); tag != "" {
					added = append(added, imageTagRef{"Backdrop", tag})
				}
			}
		}
	}
	return added
}

// recordImageSourceTags records per-tag ownership for every non-Primary image
// the displayed DTO advertises (plan §6.4.2). The Primary tag is managed
// explicitly by the poster carryover, which knows the exact owning instance, so
// it is skipped here. Backdrop tags arrive as an array and are recorded
// individually so an indexed request with a tag still routes to the owner.
//
// A virtual item whose only physical copy is the displayed one needs no hint:
// the image handler derives that sole copy as the owner of every tag. Writing
// one anyway rewrote tens of thousands of rows on each cold root build, so such
// tags are skipped unless an existing hint names a different owner.
func recordImageSourceTags(batch *idWriteBatch, virtualID, serverID, originalID string, item map[string]any) {
	sole := batch.store.isSolePhysicalCopy(virtualID, serverID, originalID)
	record := func(imageType, tag string) {
		if sole && !batch.store.imageHintConflicts(virtualID, imageType, tag, serverID, originalID) {
			return
		}
		batch.SetImageSource(virtualID, imageType, tag, serverID, originalID)
	}
	if tags, ok := item["ImageTags"].(map[string]any); ok {
		for imageType, raw := range tags {
			tag, _ := raw.(string)
			if imageType == "" || imageType == "Primary" || tag == "" {
				continue
			}
			record(imageType, tag)
		}
	}
	if backdrops, ok := item["BackdropImageTags"].([]any); ok {
		for _, raw := range backdrops {
			tag, _ := raw.(string)
			if tag == "" {
				continue
			}
			record("Backdrop", tag)
		}
	}
}
