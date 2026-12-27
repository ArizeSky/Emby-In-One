package backend

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
)

type seriesRepairResponse struct {
	SeriesID          string `json:"seriesId"`
	Copies            int    `json:"copies"`
	Separated         int    `json:"separated"`
	EpisodesSeparated int    `json:"episodesSeparated"`
}

type seriesRepairError struct {
	Status  int
	Message string
	Servers []string
}

func (e *seriesRepairError) Error() string { return e.Message }

var errSeriesRepairIncomplete = errors.New("upstream series response is incomplete")

// repairSeries refreshes the facts of every copy of one family, splits the
// family when fresh upstream facts say the copies are different series, or
// clears this series' metadata and discovery cache and searches for missing
// copies when the family is already consistent. No ID store lock is held while
// reading upstreams; the store re-checks the family before writing.
func (a *App) repairSeries(ctx context.Context, reqCtx *RequestContext, itemID string) (*seriesRepairResponse, *seriesRepairError) {
	if a == nil || a.IDStore == nil {
		return nil, &seriesRepairError{Status: http.StatusInternalServerError, Message: "ID 映射存储不可用"}
	}
	snapshot, ok := a.IDStore.SeriesRepairSnapshot(itemID)
	if !ok {
		return nil, &seriesRepairError{Status: http.StatusNotFound, Message: "未找到这部剧"}
	}
	if reqCtx == nil {
		reqCtx = &RequestContext{ProxyUser: &tokenInfo{Role: "admin"}}
	}

	byServer := map[string][]string{}
	for _, pair := range snapshot.Copies {
		byServer[pair.ServerID] = append(byServer[pair.ServerID], pair.OriginalID)
	}
	serverIDs := make([]string, 0, len(byServer))
	for serverID := range byServer {
		serverIDs = append(serverIDs, serverID)
	}
	sort.Strings(serverIDs)

	offline := []string{}
	clients := make(map[string]*UpstreamClient, len(serverIDs))
	for _, serverID := range serverIDs {
		client := a.Upstream.ClientByID(serverID)
		clients[serverID] = client
		if client == nil || !client.IsOnline() {
			offline = appendUniqueString(offline, a.seriesRepairServerName(serverID))
		}
	}
	if len(offline) > 0 {
		sort.Strings(offline)
		return nil, &seriesRepairError{
			Status:  http.StatusConflict,
			Message: "有副本所在的上游离线，未做任何改动",
			Servers: offline,
		}
	}

	fresh := map[AdditionalInstance]dedupFacts{}
	gone := map[AdditionalInstance]bool{}
	failed := []string{}
	for _, serverID := range serverIDs {
		ids := byServer[serverID]
		sort.Strings(ids)
		facts, types, missing, err := a.fetchSeriesRepairFacts(ctx, reqCtx, clients[serverID], ids)
		if err != nil {
			failed = appendUniqueString(failed, a.seriesRepairServerName(serverID))
			continue
		}
		serverFailed := false
		for _, id := range ids {
			pair := AdditionalInstance{OriginalID: id, ServerID: serverID}
			if missing[id] {
				gone[pair] = true
				continue
			}
			typ, found := types[id]
			if pair == snapshot.Primary && found && typ != "" && typ != "Series" {
				return nil, &seriesRepairError{Status: http.StatusBadRequest, Message: "该条目不是剧集"}
			}
			if !found || typ != "Series" {
				serverFailed = true
				break
			}
			value, ok := facts[id]
			if !ok {
				serverFailed = true
				break
			}
			fresh[pair] = value
		}
		if serverFailed {
			failed = appendUniqueString(failed, a.seriesRepairServerName(serverID))
		}
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return nil, &seriesRepairError{
			Status:  http.StatusConflict,
			Message: "有副本所在的上游读取失败或返回不完整，未做任何改动",
			Servers: failed,
		}
	}

	liveCopies := make([]AdditionalInstance, 0, len(snapshot.Copies))
	for _, pair := range snapshot.Copies {
		if !gone[pair] {
			liveCopies = append(liveCopies, pair)
		}
	}
	if len(liveCopies) == 0 {
		return nil, &seriesRepairError{
			Status:  http.StatusConflict,
			Message: "所有副本在上游均已不存在，未做任何改动",
		}
	}

	members := make([]*seriesIdentityMember, 0, len(liveCopies))
	for _, pair := range liveCopies {
		members = append(members, &seriesIdentityMember{
			key:   seriesIdentityKey{serverID: pair.ServerID, originalID: pair.OriginalID},
			facts: fresh[pair],
		})
	}
	groups := map[AdditionalInstance]int{}
	nextGroup := 0
	for _, cluster := range groupSeriesMembers(members) {
		if len(cluster) < 2 {
			continue
		}
		nextGroup++
		for _, member := range cluster {
			groups[AdditionalInstance{OriginalID: member.key.originalID, ServerID: member.key.serverID}] = nextGroup
		}
	}
	for _, pair := range liveCopies {
		if _, ok := groups[pair]; ok {
			continue
		}
		nextGroup++
		groups[pair] = nextGroup
	}
	liveGroups := nextGroup

	gonePrimaries := map[AdditionalInstance]bool{}
	for _, primary := range snapshot.PrimaryByAlias {
		if gone[primary] {
			gonePrimaries[primary] = true
		}
	}
	if gone[snapshot.Primary] {
		gonePrimaries[snapshot.Primary] = true
	}

	scopes := a.seriesRepairCacheScopes(ctx, reqCtx, snapshot, liveCopies[0], fresh)
	if liveGroups <= 1 && len(gone) == 0 {
		a.forgetSeriesRepairCaches(snapshot, scopes)
		if err := a.rediscoverSeriesRepairCopies(ctx, reqCtx, snapshot, liveCopies[0], fresh); err != nil {
			return nil, &seriesRepairError{Status: http.StatusInternalServerError, Message: "清除缓存后重新查找副本失败"}
		}
		return &seriesRepairResponse{
			SeriesID: itemID,
			Copies:   len(a.IDStore.PhysicalInstances(itemID)),
		}, nil
	}

	seasonOwners := map[AdditionalInstance][]AdditionalInstance{}
	episodeOwners := map[AdditionalInstance][]AdditionalInstance{}
	if liveGroups > 1 {
		listingFailed := []string{}
		conflict := false
		provenAliases := map[[2]AdditionalInstance]bool{}
		var overlapPairs [][2]AdditionalInstance
		for _, pair := range liveCopies {
			client := clients[pair.ServerID]
			inst := seriesInstance{OriginalID: pair.OriginalID, ServerID: pair.ServerID, Client: client}
			for _, suffix := range []string{"Seasons", "Episodes"} {
				rows, err := a.fetchSeriesRepairListing(ctx, reqCtx, inst, suffix)
				if err != nil {
					listingFailed = appendUniqueString(listingFailed, a.seriesRepairServerName(pair.ServerID))
					continue
				}
				target := seasonOwners
				if suffix == "Episodes" {
					target = episodeOwners
				}
				for _, row := range rows {
					id := strings.TrimSpace(itemText(row, "Id"))
					if id == "" {
						listingFailed = appendUniqueString(listingFailed, a.seriesRepairServerName(pair.ServerID))
						continue
					}
					itemPair := AdditionalInstance{OriginalID: id, ServerID: pair.ServerID}
					existingList := target[itemPair]
					if len(existingList) > 0 {
						if !slices.Contains(existingList, pair) {
							target[itemPair] = append(existingList, pair)
						}
						for _, existing := range existingList {
							if existing == pair {
								continue
							}
							if !sameServerMatchingSeriesFacts(fresh, existing, pair) {
								conflict = true
								continue
							}
							key := orderedRepairPair(existing, pair)
							if !provenAliases[key] {
								provenAliases[key] = true
								overlapPairs = append(overlapPairs, key)
							}
						}
						continue
					}
					target[itemPair] = []AdditionalInstance{pair}
				}
			}
		}
		if len(listingFailed) > 0 {
			sort.Strings(listingFailed)
			return nil, &seriesRepairError{
				Status:  http.StatusConflict,
				Message: "读取季或剧集列表失败，未做任何改动",
				Servers: listingFailed,
			}
		}
		if !conflict {
			if !reuniteProvenSameServerRepairGroups(groups, fresh, provenAliases, overlapPairs) {
				conflict = true
			}
		}
		if conflict {
			return nil, &seriesRepairError{Status: http.StatusConflict, Message: "上游季或剧集列表归属冲突，未做任何改动"}
		}
	}

	distinctLiveGroups := countDistinctRepairGroups(groups)
	if len(gonePrimaries) > 0 && distinctLiveGroups > 1 {
		return nil, &seriesRepairError{
			Status:  http.StatusConflict,
			Message: "有别名主来源已在上游不存在且剩余来源属于不同剧集，无法自动确定归属，未做任何改动",
		}
	}
	if distinctLiveGroups <= 1 && len(gone) == 0 {
		a.forgetSeriesRepairCaches(snapshot, scopes)
		if err := a.rediscoverSeriesRepairCopies(ctx, reqCtx, snapshot, liveCopies[0], fresh); err != nil {
			return nil, &seriesRepairError{Status: http.StatusInternalServerError, Message: "清除缓存后重新查找副本失败"}
		}
		return &seriesRepairResponse{
			SeriesID: itemID,
			Copies:   len(a.IDStore.PhysicalInstances(itemID)),
		}, nil
	}

	var rebindGoneTo *AdditionalInstance
	if len(gonePrimaries) > 0 {
		chosen := liveCopies[0]
		rebindGoneTo = &chosen
	}
	if distinctLiveGroups <= 1 {
		seasonOwners = nil
		episodeOwners = nil
	}

	result, err := a.IDStore.ApplySeriesRepair(&seriesRepairApplyInput{
		Snapshot:      snapshot,
		Groups:        groups,
		DropCopies:    gone,
		RebindGoneTo:  rebindGoneTo,
		SeasonOwners:  seasonOwners,
		EpisodeOwners: episodeOwners,
	})
	if err != nil {
		if errors.Is(err, errSeriesRepairChanged) || errors.Is(err, errSeriesRepairConflict) {
			return nil, &seriesRepairError{Status: http.StatusConflict, Message: "剧集家族已发生变化或上游数据冲突，未做任何改动"}
		}
		return nil, &seriesRepairError{Status: http.StatusInternalServerError, Message: "保存修复结果失败"}
	}
	a.forgetSeriesRepairCaches(snapshot, scopes)
	if distinctLiveGroups <= 1 {
		if err := a.rediscoverSeriesRepairCopies(ctx, reqCtx, snapshot, liveCopies[0], fresh); err != nil {
			return nil, &seriesRepairError{Status: http.StatusInternalServerError, Message: "清除缓存后重新查找副本失败"}
		}
		result.Copies = len(a.IDStore.PhysicalInstances(itemID))
	}
	return &seriesRepairResponse{
		SeriesID:          itemID,
		Copies:            result.Copies,
		Separated:         result.Separated,
		EpisodesSeparated: result.EpisodesSeparated,
	}, nil
}

func (a *App) seriesRepairServerName(serverID string) string {
	if a != nil && a.Upstream != nil {
		if client := a.Upstream.ClientByID(serverID); client != nil {
			if name := strings.TrimSpace(client.Name); name != "" {
				return name
			}
			if name := strings.TrimSpace(client.ConfigSnapshot().Name); name != "" {
				return name
			}
			return client.ID
		}
	}
	if a != nil && a.ConfigStore != nil {
		for _, upstream := range a.ConfigStore.Snapshot().Upstream {
			if upstream.ID == serverID {
				if name := strings.TrimSpace(upstream.Name); name != "" {
					return name
				}
				return upstream.ID
			}
		}
	}
	return serverID
}

func appendUniqueString(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func orderedRepairPair(a, b AdditionalInstance) [2]AdditionalInstance {
	if seriesRepairPairLess(b, a) {
		return [2]AdditionalInstance{b, a}
	}
	return [2]AdditionalInstance{a, b}
}

func sameServerMatchingSeriesFacts(fresh map[AdditionalInstance]dedupFacts, left, right AdditionalInstance) bool {
	if left.ServerID != right.ServerID {
		return false
	}
	leftFacts, okL := fresh[left]
	rightFacts, okR := fresh[right]
	return okL && okR && movieSeriesMatch(leftFacts, rightFacts) && !seriesProviderConflict(leftFacts, rightFacts)
}

// reuniteProvenSameServerRepairGroups merges two groups only when two IDs on
// the same upstream share season/episode listings with matching series facts
// AND every server present on both sides is backed by proven shared-listing
// alias evidence without provider conflicts.
func reuniteProvenSameServerRepairGroups(groups map[AdditionalInstance]int, fresh map[AdditionalInstance]dedupFacts, proven map[[2]AdditionalInstance]bool, overlaps [][2]AdditionalInstance) bool {
	for _, pair := range overlaps {
		left, right := pair[0], pair[1]
		leftGroup, rightGroup := groups[left], groups[right]
		if leftGroup == rightGroup {
			continue
		}
		for pairA, groupA := range groups {
			if groupA != leftGroup {
				continue
			}
			factsA, okA := fresh[pairA]
			for pairB, groupB := range groups {
				if groupB != rightGroup {
					continue
				}
				if pairA.ServerID == pairB.ServerID && !proven[orderedRepairPair(pairA, pairB)] {
					return false
				}
				factsB, okB := fresh[pairB]
				if okA && okB && seriesProviderConflict(factsA, factsB) {
					return false
				}
			}
		}
		keep, drop := leftGroup, rightGroup
		if rightGroup < leftGroup {
			keep, drop = rightGroup, leftGroup
		}
		for p, g := range groups {
			if g == drop {
				groups[p] = keep
			}
		}
	}
	return true
}

func countDistinctRepairGroups(groups map[AdditionalInstance]int) int {
	seen := make(map[int]bool, len(groups))
	for _, group := range groups {
		seen[group] = true
	}
	return len(seen)
}

func upstreamUserItemsPath(client *UpstreamClient) string {
	if client != nil {
		if uid := strings.TrimSpace(client.clientUserID()); uid != "" {
			return "/Users/" + url.PathEscape(uid) + "/Items"
		}
	}
	return "/Items"
}

// fetchUpstreamUserItemsBatch prefers the standard user-scoped /Users/{uid}/Items
// route and falls back to /Items when an upstream rejects the user-scoped path.
// It uses getListJSON so X-EIO-Results-Incomplete headers stay observable.
func (a *App) fetchUpstreamUserItemsBatch(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values) (any, string, error) {
	primary := upstreamUserItemsPath(client)
	payload, err := client.getListJSON(ctx, reqCtx, a.Identity, primary, query)
	if err == nil {
		return payload, primary, nil
	}
	if primary != "/Items" && canFallbackMetadataBatch(ctx, err) {
		payload, fallbackErr := client.getListJSON(ctx, reqCtx, a.Identity, "/Items", query)
		if fallbackErr == nil {
			return payload, "/Items", nil
		}
		return nil, "", fallbackErr
	}
	return nil, "", err
}

// fetchUpstreamItemsBatchWithFallback preserves the historical /Items batch path
// and falls back to /Users/{uid}/Items when an upstream does not serve /Items.
func (a *App) fetchUpstreamItemsBatchWithFallback(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values) (any, error) {
	payload, err := client.getListJSON(ctx, reqCtx, a.Identity, "/Items", query)
	if err != nil && canFallbackMetadataBatch(ctx, err) {
		if userPath := upstreamUserItemsPath(client); userPath != "/Items" {
			return client.getListJSON(ctx, reqCtx, a.Identity, userPath, query)
		}
	}
	return payload, err
}

func isUpstreamItemGoneError(err error) bool {
	resp, ok := asUpstreamResponseError(err)
	return ok && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone)
}

func seriesRepairDetailBases(client *UpstreamClient, batchUsedPath string) []string {
	userPath := upstreamUserItemsPath(client)
	var bases []string
	add := func(p string) {
		if p != "" && !slices.Contains(bases, p) {
			bases = append(bases, p)
		}
	}
	if batchUsedPath != "" {
		add(batchUsedPath)
	}
	add(userPath)
	add("/Items")
	return bases
}

// fetchSeriesRepairFacts reads the requested series DTOs straight from the
// upstream, without consulting or writing the parent-facts cache. Missing IDs
// are verified individually across compatible detail paths so an unsupported
// endpoint is never mistaken for a deleted series.
func (a *App) fetchSeriesRepairFacts(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, ids []string) (map[string]dedupFacts, map[string]string, map[string]bool, error) {
	query := url.Values{}
	query.Set("Ids", strings.Join(ids, ","))
	query.Set("Fields", "ProviderIds,ProductionYear,Name,Type")
	query.Set("EnableTotalRecordCount", "false")
	facts := map[string]dedupFacts{}
	types := map[string]string{}
	gone := map[string]bool{}

	payload, batchUsedPath, err := a.fetchUpstreamUserItemsBatch(ctx, reqCtx, client, query)
	if err != nil {
		if !canFallbackMetadataBatch(ctx, err) {
			return nil, nil, nil, err
		}
	} else {
		block, ok := payload.(map[string]any)
		if !ok || payloadMarksIncomplete(block) {
			return nil, nil, nil, errSeriesRepairIncomplete
		}
		var raw []any
		if items, ok := block["Items"].([]any); ok {
			raw = items
		} else if items, ok := block["items"].([]any); ok {
			raw = items
		} else {
			return nil, nil, nil, errSeriesRepairIncomplete
		}
		if total, ok := block["TotalRecordCount"]; ok {
			n, ok := numericInt(total)
			if !ok || n > len(raw) {
				return nil, nil, nil, errSeriesRepairIncomplete
			}
		}
		parsedRows := asItems(raw)
		if len(parsedRows) != len(raw) {
			return nil, nil, nil, errSeriesRepairIncomplete
		}
		requested := make(map[string]bool, len(ids))
		for _, id := range ids {
			requested[id] = true
		}
		for _, item := range parsedRows {
			id := strings.TrimSpace(itemText(item, "Id"))
			if id == "" {
				return nil, nil, nil, errSeriesRepairIncomplete
			}
			if !requested[id] {
				continue
			}
			if _, duplicate := types[id]; duplicate {
				return nil, nil, nil, errSeriesRepairIncomplete
			}
			typ := strings.TrimSpace(itemText(item, "Type"))
			types[id] = typ
			if typ != "Series" {
				continue
			}
			value := dedupFactsOf(item)
			if value.name == "" && len(value.providers) == 0 {
				return nil, nil, nil, errSeriesRepairIncomplete
			}
			facts[id] = value
		}
	}

	detailQuery := url.Values{}
	detailQuery.Set("Fields", "ProviderIds,ProductionYear,Name,Type")
	detailBases := seriesRepairDetailBases(client, batchUsedPath)
	routeProven := batchUsedPath != ""
	for _, id := range ids {
		if _, found := types[id]; found {
			continue
		}
		var item map[string]any
		allGone := true
		for _, base := range detailBases {
			raw, derr := client.getListJSON(ctx, reqCtx, a.Identity, base+"/"+url.PathEscape(id), detailQuery)
			if derr != nil {
				if isUpstreamItemGoneError(derr) {
					continue
				}
				return nil, nil, nil, derr
			}
			obj, ok := raw.(map[string]any)
			if !ok || payloadMarksIncomplete(obj) {
				return nil, nil, nil, errSeriesRepairIncomplete
			}
			if gotID := strings.TrimSpace(itemText(obj, "Id")); gotID != id {
				return nil, nil, nil, errSeriesRepairIncomplete
			}
			item = obj
			allGone = false
			routeProven = true
			break
		}
		if allGone {
			gone[id] = true
			continue
		}
		typ := strings.TrimSpace(itemText(item, "Type"))
		types[id] = typ
		if typ != "Series" {
			continue
		}
		value := dedupFactsOf(item)
		if value.name == "" && len(value.providers) == 0 {
			return nil, nil, nil, errSeriesRepairIncomplete
		}
		facts[id] = value
	}
	if len(gone) > 0 && !routeProven {
		// Neither batch path succeeded and no detail read ever returned 200 on
		// this upstream: we cannot distinguish an unsupported endpoint from
		// deleted items.
		return nil, nil, nil, errSeriesRepairIncomplete
	}
	return facts, types, gone, nil
}

func (a *App) fetchSeriesRepairListing(ctx context.Context, reqCtx *RequestContext, inst seriesInstance, suffix string) ([]map[string]any, error) {
	query := url.Values{}
	query.Set("UserId", inst.Client.clientUserID())
	rows, complete, err := a.fetchShowPages(ctx, reqCtx, inst, "/Shows/"+inst.OriginalID+"/"+suffix, query, newCatalogRequestBudget(), nil)
	if err != nil || !complete {
		return nil, errSeriesRepairIncomplete
	}
	expected := "Season"
	if suffix == "Episodes" {
		expected = "Episode"
	}
	for _, row := range rows {
		if strings.TrimSpace(itemText(row, "Id")) == "" {
			return nil, errSeriesRepairIncomplete
		}
		if typ := strings.TrimSpace(itemText(row, "Type")); typ != "" && typ != expected {
			return nil, errSeriesRepairIncomplete
		}
	}
	return rows, nil
}

// seriesRepairCacheScopes computes the discovery evidence scopes that describe
// the pre-repair family, so only this family's evidence is cleared.
func (a *App) seriesRepairCacheScopes(ctx context.Context, reqCtx *RequestContext, snapshot *seriesRepairSnapshot, anchor AdditionalInstance, fresh map[AdditionalInstance]dedupFacts) []string {
	primaryFacts, ok := fresh[snapshot.Primary]
	if ok {
		anchor = snapshot.Primary
	} else if primaryFacts, ok = fresh[anchor]; !ok {
		return nil
	}
	resolver := newSeriesIdentityResolver(a, ctx, reqCtx, nil)
	target := &seriesIdentityMember{
		key:       seriesIdentityKey{serverID: anchor.ServerID, originalID: anchor.OriginalID},
		facts:     primaryFacts,
		virtualID: snapshot.ItemID,
	}
	family, _ := resolver.discoveryFamily(target)
	digest := seriesDiscoveryFamilyDigest(family)
	ids := make([]string, 0, len(resolver.clients))
	for id := range resolver.clients {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	scopes := make([]string, 0, len(ids))
	for _, id := range ids {
		client := resolver.clients[id]
		if client == nil {
			continue
		}
		scopes = append(scopes, seriesDiscoveryEvidenceScope(digest, client.ID, resolver.viewDigest(client)))
	}
	return scopes
}

func (a *App) forgetSeriesRepairCaches(snapshot *seriesRepairSnapshot, scopes []string) {
	for _, pair := range snapshot.Copies {
		a.seriesMetadata.forgetMetadata(pair.ServerID, pair.OriginalID)
	}
	for _, scope := range scopes {
		a.seriesMetadata.forgetDiscovery(seriesDiscoveryEvidenceKey(scope))
	}
}

func (a *App) rediscoverSeriesRepairCopies(ctx context.Context, reqCtx *RequestContext, snapshot *seriesRepairSnapshot, anchor AdditionalInstance, fresh map[AdditionalInstance]dedupFacts) error {
	resolver := newSeriesIdentityResolver(a, ctx, reqCtx, nil)
	resolver.batch = a.IDStore.beginWriteBatch()
	resolver.knownFacts = make(map[seriesIdentityKey]dedupFacts, len(fresh))
	for pair, facts := range fresh {
		resolver.knownFacts[seriesIdentityKey{serverID: pair.ServerID, originalID: pair.OriginalID}] = facts
	}
	primaryFacts, ok := fresh[snapshot.Primary]
	if ok {
		anchor = snapshot.Primary
	} else if primaryFacts, ok = fresh[anchor]; !ok {
		return fmt.Errorf("primary series facts missing")
	}
	target := &seriesIdentityMember{
		key:       seriesIdentityKey{serverID: anchor.ServerID, originalID: anchor.OriginalID},
		facts:     primaryFacts,
		virtualID: snapshot.ItemID,
	}
	resolver.discoverSeriesCopies([]*seriesIdentityMember{target})
	return resolver.batch.commit()
}

func (c *seriesMetadataCache) forgetMetadata(serverID, originalID string) {
	if c == nil || serverID == "" || originalID == "" {
		return
	}
	prefix := "meta\x00" + serverID + "\x00" + originalID + "\x00"
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if strings.HasPrefix(key, prefix) {
			delete(c.entries, key)
			c.bytes -= entry.bytes
		}
	}
	if c.bytes < 0 {
		c.bytes = 0
	}
}

func (c *seriesMetadataCache) forgetDiscovery(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[key]; ok {
		delete(c.entries, key)
		c.bytes -= entry.bytes
		if c.bytes < 0 {
			c.bytes = 0
		}
	}
}
