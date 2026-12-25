package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Emby addresses non-media metadata entities (persons, genres, studios,
// artists) by name: GET /Persons/{Name}, /Genres/{Name}, and so on. Such a name
// is not a virtual item ID, so the ordinary item pipeline cannot serve it, and
// two servers can hold different entities that share the name. This file owns
// that lookup. Every route declares its contract explicitly (entity type,
// upstream by-name path, stable provider ids, image types, works filter) instead
// of treating every name as the same kind of key.
//
// 名称与虚拟 ID 都只证明「身份」，不证明「当前可见」：上游共享账号能读到隐藏库
// 与受限级作品里的分类实体。因此每个候选还要由该实体在同类作品过滤条件下的
// 可见作品来证明（taxonomy_visibility.go），证明不了的候选不进入歧义、详情和
// 图片结果。
const (
	// maxTaxonomyDetailNameRunes/maxTaxonomyDetailNameBytes bound the client
	// input before it can reach an upstream. A name is decoded exactly once, so
	// path separators and control characters are refused instead of being
	// rewritten into a different name.
	maxTaxonomyDetailNameRunes = 200
	maxTaxonomyDetailNameBytes = 1024
)

// taxonomyDetailKind is the declared contract of one name-addressed route.
type taxonomyDetailKind struct {
	// route names the route family, e.g. "Persons".
	route string
	// entityType is the canonical BaseItemDto Type the proxy returns.
	entityType string
	// upstreamTypes are the upstream Type values accepted as this entity. Music
	// artists are "MusicArtist" on Emby and become Person on newer servers.
	upstreamTypes []string
	// upstreamNamePath is the upstream "items by name" path prefix.
	upstreamNamePath string
	// stableProviders are provider names whose ids identify one entity across
	// servers. An empty list means no cross-server merge can be proven.
	stableProviders []string
	// imageTypes are the image types this entity may advertise.
	imageTypes []string
	// worksFilter is the Items filter parameter that lists this entity's works.
	// 它同时是条目级可见性证明的过滤条件：没有已确认过滤条件的类型（音乐类型）
	// 无法由作品证明，按不可证明丢弃，不猜一个未确认的参数去扫上游。
	worksFilter string
}

var (
	taxonomyDetailPersonKind = taxonomyDetailKind{
		route:            "Persons",
		entityType:       "Person",
		upstreamTypes:    []string{"Person"},
		upstreamNamePath: "/Persons/",
		stableProviders:  []string{"Tmdb", "Imdb", "Tvdb"},
		imageTypes:       []string{"Primary"},
		worksFilter:      "PersonIds",
	}
	taxonomyDetailGenreKind = taxonomyDetailKind{
		route:            "Genres",
		entityType:       "Genre",
		upstreamTypes:    []string{"Genre"},
		upstreamNamePath: "/Genres/",
		imageTypes:       []string{"Primary"},
		worksFilter:      "GenreIds",
	}
	taxonomyDetailMusicGenreKind = taxonomyDetailKind{
		route:            "MusicGenres",
		entityType:       "MusicGenre",
		upstreamTypes:    []string{"MusicGenre"},
		upstreamNamePath: "/MusicGenres/",
		imageTypes:       []string{"Primary"},
		// The music-genre works filter is not part of the confirmed Items
		// contract; listing its works stays an explicit unsupported capability
		// instead of guessing a filter.
	}
	taxonomyDetailStudioKind = taxonomyDetailKind{
		route:            "Studios",
		entityType:       "Studio",
		upstreamTypes:    []string{"Studio"},
		upstreamNamePath: "/Studios/",
		imageTypes:       []string{"Primary"},
		worksFilter:      "StudioIds",
	}
	taxonomyDetailArtistKind = taxonomyDetailKind{
		route:            "Artists",
		entityType:       "MusicArtist",
		upstreamTypes:    []string{"MusicArtist", "Artist", "Person"},
		upstreamNamePath: "/Artists/",
		stableProviders:  []string{"MusicBrainzArtist", "MusicBrainzAlbumArtist", "AudioDb"},
		imageTypes:       []string{"Primary", "Backdrop"},
		worksFilter:      "ArtistIds",
	}
)

// taxonomyDetailRoute is one registered name-addressed detail route.
type taxonomyDetailRoute struct {
	// pattern is the path under the API root, with the decoded name wildcard.
	pattern string
	kind    taxonomyDetailKind
	// images controls whether the same-name image variants are registered. The
	// AlbumArtists alias is itself a three-segment path; its image variant would
	// collide with the /Artists/{name}/Images/{type}/{index} pattern (neither is
	// more specific), which ServeMux rejects at registration time.
	images bool
}

// The AlbumArtists entry is the detail alias of the existing
// /Artists/AlbumArtists list: it is the same artist entity looked up through
// the Artist by-name route.
var taxonomyDetailRoutes = []taxonomyDetailRoute{
	{pattern: "Persons/{name}", kind: taxonomyDetailPersonKind, images: true},
	{pattern: "Genres/{name}", kind: taxonomyDetailGenreKind, images: true},
	{pattern: "MusicGenres/{name}", kind: taxonomyDetailMusicGenreKind, images: true},
	{pattern: "Studios/{name}", kind: taxonomyDetailStudioKind, images: true},
	{pattern: "Artists/{name}", kind: taxonomyDetailArtistKind, images: true},
	{pattern: "Artists/AlbumArtists/{name}", kind: taxonomyDetailArtistKind},
}

// registerTaxonomyDetailRoutes wires the name-addressed routes. Each entry
// registers its detail DTO plus the same-entity image variants, so an image
// request for a name is answered from an authorized instance of the entity that
// was just resolved rather than being forwarded to the generic cross-server
// fallback.
func (a *App) registerTaxonomyDetailRoutes(mux *http.ServeMux) {
	for _, route := range taxonomyDetailRoutes {
		current := route
		detail := func(w http.ResponseWriter, r *http.Request) {
			a.handleTaxonomyDetail(w, r, current.kind)
		}
		mux.HandleFunc("GET /"+current.pattern, a.withContext(a.requireAuth(detail)))
		if !current.images {
			continue
		}
		image := func(w http.ResponseWriter, r *http.Request) {
			a.handleTaxonomyDetailImage(w, r, current.kind)
		}
		mux.HandleFunc("GET /"+current.pattern+"/Images/{imageType}", a.withContext(a.requireAuth(image)))
		mux.HandleFunc("GET /"+current.pattern+"/Images/{imageType}/{imageIndex}", a.withContext(a.requireAuth(image)))
	}
	// Emby's person-credits endpoint lists the works a person appears in and is
	// addressed by the same name/id segment as the person routes.
	mux.HandleFunc("GET /Persons/{name}/Credits", a.withContext(a.requireAuth(a.handleTaxonomyPersonCredits)))
}

// taxonomyDetailCandidate is one visible server's answer to a by-name lookup.
type taxonomyDetailCandidate struct {
	ServerID   string
	OriginalID string
	Name       string
	DTO        map[string]any
	// exactName records that the upstream answered with the exact requested
	// name. A case variant is accepted only because the upstream observably
	// resolved it, and it never becomes identity evidence on its own.
	exactName bool
}

// taxonomyDetailEntity is the single resolved entity.
type taxonomyDetailEntity struct {
	Kind taxonomyDetailKind
	// VirtualID is the stable client-facing ID of this entity.
	VirtualID string
	// DTO is the client-ready item-level DTO (IDs rewritten, image tags pruned).
	DTO map[string]any
	// Instances are the physical copies proven to belong to this entity.
	Instances []AdditionalInstance
}

// taxonomyDetailLookup is the outcome of one resolution stage: it found the
// entity, it could not prove anything (a later stage may try), or it already
// wrote the error response.
type taxonomyDetailLookup int

const (
	taxonomyDetailFound taxonomyDetailLookup = iota
	taxonomyDetailMiss
	taxonomyDetailFailed
)

// errTaxonomyDetailShape marks a decoded upstream payload that is not an item
// object. A 200 answer with the wrong shape is an upstream failure, not an
// absent entity.
var errTaxonomyDetailShape = errors.New("taxonomy detail: unexpected upstream payload shape")

func (a *App) handleTaxonomyDetail(w http.ResponseWriter, r *http.Request, kind taxonomyDetailKind) {
	entity, ok := a.resolveTaxonomyDetail(w, r, kind)
	if !ok {
		return
	}
	a.filterListVersions(r, entity.DTO)
	if !a.strictSanitizedUserData(w, r, entity.VirtualID, entity.DTO) {
		return
	}
	writeJSON(w, http.StatusOK, entity.DTO)
}

// handleTaxonomyDetailImage resolves the named entity and then reuses the
// existing virtual-item image route: the resolved virtual ID already carries
// the verified physical copies, so the image handler keeps all of its source
// authorization and fallback rules instead of a second image implementation.
func (a *App) handleTaxonomyDetailImage(w http.ResponseWriter, r *http.Request, kind taxonomyDetailKind) {
	if !validImagePath(r) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	entity, ok := a.resolveTaxonomyDetail(w, r, kind)
	if !ok {
		return
	}
	req := r.Clone(r.Context())
	req.SetPathValue("itemId", entity.VirtualID)
	a.handleItemImage(w, req)
}

// taxonomyDetailNameFromRequest returns the addressed name. ServeMux has already
// decoded the path segment once; decoding it again would turn %252F into '/'
// and address a different entity, so the value is used as-is.
func taxonomyDetailNameFromRequest(r *http.Request) (string, bool) {
	name := r.PathValue("name")
	if name == "" || len(name) > maxTaxonomyDetailNameBytes || !safeDecodedPath(name, false) {
		return "", false
	}
	runes := 0
	for _, ch := range name {
		switch {
		case ch == 0, ch == '/', ch == '\\', ch < 0x20, ch == 0x7f:
			return "", false
		}
		runes++
		if runes > maxTaxonomyDetailNameRunes {
			return "", false
		}
	}
	return name, true
}

// resolveTaxonomyDetail resolves the entity addressed by the request. It writes
// the client-facing error itself and returns ok=false when no single entity can
// be proven.
func (a *App) resolveTaxonomyDetail(w http.ResponseWriter, r *http.Request, kind taxonomyDetailKind) (*taxonomyDetailEntity, bool) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "Authentication required"})
		return nil, false
	}
	name, ok := taxonomyDetailNameFromRequest(r)
	if !ok {
		writeTaxonomyDetailError(w, http.StatusBadRequest, "taxonomy-detail-invalid-name",
			"名称长度或字符不受支持", "name", false)
		return nil, false
	}
	// A client may address the entity by the virtual ID a previous response
	// returned. That ID is a known entity, so it resolves through the current
	// instance and the aliases the IDStore already proved, not by name.
	if a.IDStore != nil && a.IDStore.ResolveVirtualID(name) != nil {
		return a.resolveTaxonomyDetailByVirtualID(w, r, kind, name)
	}
	return a.resolveTaxonomyDetailByName(w, r, kind, name)
}

// taxonomyDetailScopeClients lists the online servers the request may read
// (aggregation switch and account grant), and how many in-scope servers are
// unavailable. The online list alone would make an offline server's entities
// look absent instead of unconfirmed.
func (a *App) taxonomyDetailScopeClients(reqCtx *RequestContext) ([]*UpstreamClient, int) {
	cfg := a.ConfigStore.Snapshot()
	clients := make([]*UpstreamClient, 0, len(cfg.Upstream))
	missing := 0
	for _, upstream := range cfg.Upstream {
		if !a.canUseAggregatedServer(reqCtx, upstream.ID) {
			continue
		}
		client := a.Upstream.ClientByID(upstream.ID)
		if client == nil || !client.IsOnline() {
			missing++
			continue
		}
		clients = append(clients, client)
	}
	return clients, missing
}

// resolveTaxonomyDetailByName looks the name up on every visible upstream with a
// bounded by-name request, verifies the exact name, and merges only candidates
// whose identity is proven (stable provider id or an existing IDStore alias
// family). Identical names alone never merge two entities.
func (a *App) resolveTaxonomyDetailByName(w http.ResponseWriter, r *http.Request, kind taxonomyDetailKind, name string) (*taxonomyDetailEntity, bool) {
	reqCtx := requestContextFrom(r.Context())
	clients, missing := a.taxonomyDetailScopeClients(reqCtx)
	if len(clients) == 0 {
		if missing > 0 {
			writeTaxonomyDetailIncomplete(w, "upstream-offline")
		} else {
			writeTaxonomyDetailNotFound(w)
		}
		return nil, false
	}
	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}
	tasks := make([]upstreamTask, len(clients))
	for index, client := range clients {
		c := client
		tasks[index] = upstreamTask{
			index: index,
			fn: func(ctx context.Context) upstreamItemsResult {
				return a.fetchTaxonomyDetailCandidate(ctx, reqCtx, c, kind, name)
			},
		}
	}
	results, report := a.aggregateUpstreamsWithReport(r.Context(), aggregationConfig{globalTimeout: globalTimeout}, tasks)
	if requestAbandoned(r.Context()) {
		return nil, false
	}
	failed := report.Failed + report.TimedOut
	candidates := make([]*taxonomyDetailCandidate, 0, len(results))
	for _, result := range results {
		if result.Err != nil {
			failed++
			continue
		}
		if len(result.Items) == 0 {
			continue
		}
		candidate, ok := taxonomyDetailCandidateFromDTO(kind, name, result.ServerID, result.Items[0])
		if !ok {
			// A 200 answer that does not describe the requested entity is not
			// evidence of it; it is treated as absent on that server.
			continue
		}
		candidates = append(candidates, candidate)
	}
	if len(candidates) == 0 {
		if failed > 0 || missing > 0 {
			writeTaxonomyDetailIncomplete(w, "upstream-unavailable")
			return nil, false
		}
		writeTaxonomyDetailNotFound(w)
		return nil, false
	}
	if failed > 0 || missing > 0 {
		// One reachable server answered, but another server that may own the
		// same name could not be read: uniqueness cannot be decided. Answering
		// the partial candidate would hide the ambiguity, so the result is an
		// explicit incomplete response instead.
		writeTaxonomyDetailIncomplete(w, "upstream-unavailable")
		return nil, false
	}
	// 服务器授权只说明这个账号能读那台服务器；候选实体还必须由「已授权且当前
	// 可见」的作品证明。只在隐藏库或受限作品里出现的实体在这里被丢弃，因此它
	// 既不会出现在详情/图片里，也不会制造同名歧义。证明不了的候选让整体按既有
	// incomplete 合同回答，不能把「无法确认」当成可见或不存在。
	proven, unconfirmed := a.proveTaxonomyCandidatesVisible(r, kind, candidates)
	if unconfirmed {
		// 无法证明的候选也可能是另一个可见的同名实体，唯一性同样无法定论。
		writeTaxonomyDetailIncomplete(w, "visibility-unconfirmed")
		return nil, false
	}
	if len(proven) == 0 {
		writeTaxonomyDetailNotFound(w)
		return nil, false
	}
	candidates = proven
	groups := a.groupTaxonomyDetailCandidates(kind, candidates)
	if len(groups) > 1 {
		writeTaxonomyDetailAmbiguous(w)
		return nil, false
	}
	group := groups[0]
	display := a.taxonomyDetailDisplayCandidate(cfg, group)
	instances := make([]AdditionalInstance, 0, len(group))
	for _, candidate := range group {
		instances = append(instances, AdditionalInstance{OriginalID: candidate.OriginalID, ServerID: candidate.ServerID})
	}
	entity := a.finishTaxonomyDetailEntity(r, kind, display, "", group, instances)
	taxonomyDetailRememberName(entity, display.Name)
	return entity, true
}

// fetchTaxonomyDetailCandidate issues one upstream by-name read. A 404 or 400
// is a definite absence for this exact name; anything else is a failure that
// makes the whole lookup unconfirmable.
func (a *App) fetchTaxonomyDetailCandidate(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, kind taxonomyDetailKind, name string) upstreamItemsResult {
	// The by-name endpoints accept only UserId. Client paging state, image
	// options and our own round id must never reach the upstream.
	query := url.Values{}
	setQueryValue(query, "UserId", client.clientUserID())
	payload, err := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, kind.upstreamNamePath+url.PathEscape(name), query, nil)
	if err != nil {
		if response, ok := asUpstreamResponseError(err); ok &&
			(response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusBadRequest) {
			return upstreamItemsResult{ServerID: client.ID, Complete: true}
		}
		return upstreamItemsResult{ServerID: client.ID, Err: err}
	}
	dto, ok := payload.(map[string]any)
	if !ok {
		return upstreamItemsResult{ServerID: client.ID, Err: errTaxonomyDetailShape}
	}
	return upstreamItemsResult{ServerID: client.ID, Items: []map[string]any{dto}, Complete: true}
}

// taxonomyDetailCandidateFromDTO accepts only a DTO of the declared entity type
// whose name matches the request either exactly or as the case variant the
// upstream itself observably resolved.
func taxonomyDetailCandidateFromDTO(kind taxonomyDetailKind, requested, serverID string, dto map[string]any) (*taxonomyDetailCandidate, bool) {
	if len(dto) == 0 {
		return nil, false
	}
	if !taxonomyDetailTypeAccepted(kind, itemText(dto, "Type")) {
		return nil, false
	}
	id := itemText(dto, "Id")
	name := itemText(dto, "Name")
	if id == "" || name == "" {
		return nil, false
	}
	exact := name == requested
	if !exact && !strings.EqualFold(name, requested) {
		// A fuzzy server-side name match must not stand in for the requested
		// entity: only exact names (or a case-only variation the upstream
		// provably answered) are candidates.
		return nil, false
	}
	return &taxonomyDetailCandidate{
		ServerID:   serverID,
		OriginalID: id,
		Name:       name,
		DTO:        dto,
		exactName:  exact,
	}, true
}

func taxonomyDetailTypeAccepted(kind taxonomyDetailKind, itemType string) bool {
	for _, accepted := range kind.upstreamTypes {
		if strings.EqualFold(accepted, itemType) {
			return true
		}
	}
	return false
}

// groupTaxonomyDetailCandidates partitions candidates into proven entities.
// Evidence is either a stable, type-scoped provider id (same provider namespace
// and value) or an existing IDStore alias family; equal names are not evidence.
func (a *App) groupTaxonomyDetailCandidates(kind taxonomyDetailKind, candidates []*taxonomyDetailCandidate) [][]*taxonomyDetailCandidate {
	return partitionTaxonomyCandidates(candidates, func(union func(int, int)) {
		providerOwner := map[string]int{}
		for i, candidate := range candidates {
			for _, key := range taxonomyDetailProviderKeys(kind, candidate.DTO) {
				if owner, ok := providerOwner[key]; ok {
					union(owner, i)
				} else {
					providerOwner[key] = i
				}
			}
		}
		for i := 0; i < len(candidates); i++ {
			for j := i + 1; j < len(candidates); j++ {
				left := AdditionalInstance{OriginalID: candidates[i].OriginalID, ServerID: candidates[i].ServerID}
				right := AdditionalInstance{OriginalID: candidates[j].OriginalID, ServerID: candidates[j].ServerID}
				if a.IDStore.taxonomyDetailInstancesProvenSame(left, right) {
					union(i, j)
				}
			}
		}
	})
}

func partitionTaxonomyCandidates(candidates []*taxonomyDetailCandidate, connect func(func(int, int))) [][]*taxonomyDetailCandidate {
	parent := make([]int, len(candidates))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(index int) int {
		for parent[index] != index {
			parent[index] = parent[parent[index]]
			index = parent[index]
		}
		return index
	}
	union := func(left, right int) {
		leftRoot, rightRoot := find(left), find(right)
		if leftRoot != rightRoot {
			parent[rightRoot] = leftRoot
		}
	}
	connect(union)
	groups := make([][]*taxonomyDetailCandidate, 0, len(candidates))
	byRoot := map[int]int{}
	for i, candidate := range candidates {
		root := find(i)
		if groupIndex, ok := byRoot[root]; ok {
			groups[groupIndex] = append(groups[groupIndex], candidate)
			continue
		}
		byRoot[root] = len(groups)
		groups = append(groups, []*taxonomyDetailCandidate{candidate})
	}
	return groups
}

// taxonomyDetailProviderKeys returns type-scoped identity keys from a DTO's
// provably stable provider ids. A provider id for another entity class, or a
// provider this kind does not trust, is never an identity key.
func taxonomyDetailProviderKeys(kind taxonomyDetailKind, dto map[string]any) []string {
	if len(kind.stableProviders) == 0 {
		return nil
	}
	providers, ok := dto["ProviderIds"].(map[string]any)
	if !ok || len(providers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(providers))
	for name, raw := range providers {
		if !taxonomyDetailProviderStable(kind, name) {
			continue
		}
		value := taxonomyDetailProviderValue(raw)
		if value == "" {
			continue
		}
		keys = append(keys, kind.entityType+"\x00"+strings.ToLower(strings.TrimSpace(name))+"\x00"+value)
	}
	sort.Strings(keys)
	return keys
}

func taxonomyDetailProviderStable(kind taxonomyDetailKind, name string) bool {
	for _, stable := range kind.stableProviders {
		if strings.EqualFold(stable, name) {
			return true
		}
	}
	return false
}

func taxonomyDetailProviderValue(raw any) string {
	switch typed := raw.(type) {
	case string:
		return strings.TrimSpace(typed)
	case float64:
		if typed == float64(int64(typed)) {
			return strconv.FormatInt(int64(typed), 10)
		}
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	}
	return ""
}

// taxonomyDetailInstancesProvenSame reports whether the IDStore already proves
// two physical instances belong to one verified alias family. Bare original-ID
// or name equality is not proof; only recorded primary/additional-instance
// pairs count.
func (s *IDStore) taxonomyDetailInstancesProvenSame(left, right AdditionalInstance) bool {
	if left.ServerID == "" || left.OriginalID == "" || right.ServerID == "" || right.OriginalID == "" {
		return false
	}
	if left == right {
		return true
	}
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, virtualID := range s.originalIDToVirtual[left.OriginalID] {
		entry := s.virtualToOriginal[virtualID]
		if entry == nil {
			continue
		}
		if !s.ownsPairLocked(entry, left) {
			continue
		}
		for _, alias := range s.aliasVirtualIDsLocked(virtualID) {
			other := s.virtualToOriginal[alias]
			if other == nil {
				continue
			}
			if s.ownsPairLocked(other, right) {
				return true
			}
		}
	}
	return false
}

// taxonomyDetailDisplayCandidate picks the metadata DTO of the entity. It reuses
// the existing metadata-winner rule, so a priorityMetadata server or Chinese
// overview wins here exactly like on a merged item list.
func (a *App) taxonomyDetailDisplayCandidate(cfg Config, group []*taxonomyDetailCandidate) *taxonomyDetailCandidate {
	display := group[0]
	for _, candidate := range group {
		// The client asked for an exact spelling: a case variant only answers
		// for it when no proven copy carried the exact name.
		if candidate.exactName && !display.exactName {
			display = candidate
		}
	}
	for _, candidate := range group {
		if candidate == display {
			continue
		}
		if isBetterMetadata(display.DTO, display.ServerID, candidate.DTO, candidate.ServerID, cfg) {
			display = candidate
		}
	}
	return display
}

// finishTaxonomyDetailEntity builds the client-ready DTO and records every
// proven copy on the virtual ID, so images and works resolve all of them later.
func (a *App) finishTaxonomyDetailEntity(r *http.Request, kind taxonomyDetailKind, display *taxonomyDetailCandidate, virtualID string, group []*taxonomyDetailCandidate, instances []AdditionalInstance) *taxonomyDetailEntity {
	cfg := a.ConfigStore.Snapshot()
	batch := a.IDStore.beginWriteBatch()
	defer batch.commit()
	if virtualID == "" {
		virtualID = batch.GetOrCreateVirtualID(display.OriginalID, display.ServerID)
	}
	dto := cloneCatalogRawMap(display.DTO)
	taxonomyDetailCanonicalizeDTO(dto, kind)
	rewriteResponseIDsInto(dto, display.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r), batch)
	dto["Id"] = virtualID
	dto["Type"] = kind.entityType

	// A copy whose Primary tag is already recorded keeps its own poster; another
	// proven copy may be the only one with one, so carry the primary image over
	// without replacing the chosen metadata.
	for _, candidate := range group {
		if _, ok := primaryImageTag(dto); ok {
			break
		}
		if _, ok := primaryImageTag(candidate.DTO); !ok {
			continue
		}
		copyPrimaryImageFields(dto, candidate.DTO)
		batch.SetImageSource(virtualID, "Primary", primaryImageTagOf(candidate.DTO), candidate.ServerID, candidate.OriginalID)
	}
	associates := make([]AdditionalInstance, 0, len(instances)+len(group))
	for _, instance := range instances {
		associates = appendIfMissing(associates, instance)
	}
	for _, candidate := range group {
		associates = appendIfMissing(associates, AdditionalInstance{OriginalID: candidate.OriginalID, ServerID: candidate.ServerID})
	}
	// Every proven copy must be associated before image tags are recorded: the
	// sole-copy shortcut would otherwise skip hints for the primary copy before
	// its siblings are known, and the image handler could not route their tags.
	for _, instance := range associates {
		batch.AssociateAdditionalInstance(virtualID, instance.OriginalID, instance.ServerID)
	}
	for _, candidate := range group {
		recordImageSourceTags(batch, virtualID, candidate.ServerID, candidate.OriginalID, candidate.DTO)
	}
	a.IDStore.SetDisplaySource(virtualID, display.ServerID, display.OriginalID)
	return &taxonomyDetailEntity{Kind: kind, VirtualID: virtualID, DTO: dto, Instances: associates}
}

// taxonomyDetailCanonicalizeDTO applies the route's declared type and image
// contract to the upstream DTO. Name routes answer metadata only: a media
// source list or an upstream filesystem path has no business here.
func taxonomyDetailCanonicalizeDTO(dto map[string]any, kind taxonomyDetailKind) {
	dto["Type"] = kind.entityType
	if tags, ok := dto["ImageTags"].(map[string]any); ok {
		kept := make(map[string]any, len(kind.imageTypes))
		for _, imageType := range kind.imageTypes {
			if tag, ok := tags[imageType]; ok {
				kept[imageType] = tag
			}
		}
		if len(kept) == 0 {
			delete(dto, "ImageTags")
		} else {
			dto["ImageTags"] = kept
		}
	}
	backdropAllowed := false
	for _, imageType := range kind.imageTypes {
		if strings.EqualFold(imageType, "Backdrop") {
			backdropAllowed = true
		}
	}
	if !backdropAllowed {
		delete(dto, "BackdropImageTags")
	}
	delete(dto, "MediaSources")
	delete(dto, "Path")
}

func primaryImageTagOf(item map[string]any) string {
	tag, _ := primaryImageTag(item)
	return tag
}

// resolveTaxonomyDetailByVirtualID resolves a known entity ID through the
// current instance and the aliases the IDStore already proved. The name hint a
// previous by-name response recorded lets the metadata be fetched again with a
// by-name read on an online proven copy; a server that addresses taxonomy
// entities by ID can also answer directly.
func (a *App) resolveTaxonomyDetailByVirtualID(w http.ResponseWriter, r *http.Request, kind taxonomyDetailKind, virtualID string) (*taxonomyDetailEntity, bool) {
	reqCtx := requestContextFrom(r.Context())
	resolved, status := a.resolveRouteForRequest(reqCtx, virtualID)
	if status != 0 {
		switch status {
		case http.StatusNotFound:
			writeTaxonomyDetailNotFound(w)
		case http.StatusServiceUnavailable:
			writeTaxonomyDetailIncomplete(w, "no-replica-online")
		default:
			a.writeRouteAccessError(w, status)
		}
		return nil, false
	}
	instances := a.IDStore.PhysicalInstances(virtualID)
	// 虚拟 ID 只证明身份，不证明可见性：隐藏库或家长策略可能在首次解析之后变化，
	// 所以这里要用当前可见作品重新证明至少一个授权副本，再读取元数据。
	if visible, unconfirmed := a.taxonomyDetailEntityProvable(r, kind, resolved, instances); !visible {
		if unconfirmed {
			writeTaxonomyDetailIncomplete(w, "visibility-unconfirmed")
		} else {
			writeTaxonomyDetailNotFound(w)
		}
		return nil, false
	}
	if hint, ok := taxonomyDetailLookupNameHint(virtualID); ok && hint.route == kind.route {
		if entity, outcome := a.resolveTaxonomyDetailFromKnownName(w, r, kind, virtualID, hint.name, instances); outcome != taxonomyDetailMiss {
			if outcome == taxonomyDetailFound {
				return entity, true
			}
			return nil, false
		}
	}
	if entity, outcome := a.resolveTaxonomyDetailFromPhysicalID(w, r, kind, virtualID, resolved, instances); outcome != taxonomyDetailMiss {
		if outcome == taxonomyDetailFound {
			return entity, true
		}
		return nil, false
	}
	writeTaxonomyDetailNotFound(w)
	return nil, false
}

// resolveTaxonomyDetailFromKnownName re-reads one entity by its remembered name,
// restricted to the physical instances already proven for virtualID. The DTO's
// own ID must equal the proven instance ID, so a same-name different entity can
// never answer for this ID.
func (a *App) resolveTaxonomyDetailFromKnownName(w http.ResponseWriter, r *http.Request, kind taxonomyDetailKind, virtualID, name string, instances []AdditionalInstance) (*taxonomyDetailEntity, taxonomyDetailLookup) {
	reqCtx := requestContextFrom(r.Context())
	queried := 0
	failed := 0
	candidates := make([]*taxonomyDetailCandidate, 0, len(instances))
	for _, instance := range instances {
		if !a.canUseAggregatedServer(reqCtx, instance.ServerID) {
			continue
		}
		client := a.Upstream.ClientByID(instance.ServerID)
		if client == nil || !client.IsOnline() {
			failed++
			continue
		}
		queried++
		result := a.fetchTaxonomyDetailCandidate(r.Context(), reqCtx, client, kind, name)
		if result.Err != nil {
			failed++
			continue
		}
		if len(result.Items) == 0 {
			continue
		}
		candidate, ok := taxonomyDetailCandidateFromDTO(kind, name, instance.ServerID, result.Items[0])
		if !ok || candidate.OriginalID != instance.OriginalID {
			continue
		}
		candidates = append(candidates, candidate)
	}
	if len(candidates) == 0 {
		if queried == 0 && failed > 0 {
			writeTaxonomyDetailIncomplete(w, "no-replica-online")
			return nil, taxonomyDetailFailed
		}
		return nil, taxonomyDetailMiss
	}
	display := a.taxonomyDetailDisplayCandidate(a.ConfigStore.Snapshot(), candidates)
	entity := a.finishTaxonomyDetailEntity(r, kind, display, virtualID, candidates, instances)
	taxonomyDetailRememberName(entity, display.Name)
	return entity, taxonomyDetailFound
}

// resolveTaxonomyDetailFromPhysicalID reads taxonomy metadata by upstream item
// ID. Not every Emby deployment exposes taxonomy entities through /Items/{id};
// a 404 there is a miss (the remembered-name path may still answer), while a
// transport error is a failure that must not be published as "not found".
func (a *App) resolveTaxonomyDetailFromPhysicalID(w http.ResponseWriter, r *http.Request, kind taxonomyDetailKind, virtualID string, resolved *routeResolution, instances []AdditionalInstance) (*taxonomyDetailEntity, taxonomyDetailLookup) {
	reqCtx := requestContextFrom(r.Context())
	ordered := make([]AdditionalInstance, 0, len(instances)+1)
	ordered = appendIfMissing(ordered, AdditionalInstance{OriginalID: resolved.OriginalID, ServerID: resolved.ServerID})
	for _, instance := range instances {
		ordered = appendIfMissing(ordered, instance)
	}
	failed := 0
	for _, instance := range ordered {
		if !a.canUseAggregatedServer(reqCtx, instance.ServerID) {
			continue
		}
		client := a.Upstream.ClientByID(instance.ServerID)
		if client == nil || !client.IsOnline() {
			failed++
			continue
		}
		query := url.Values{"Fields": []string{"OfficialRating,CustomRating,Type,ProviderIds"}}
		setQueryValue(query, "UserId", client.clientUserID())
		payload, err := client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet,
			"/Users/"+client.clientUserID()+"/Items/"+url.PathEscape(instance.OriginalID), query, nil)
		if err != nil {
			if response, ok := asUpstreamResponseError(err); ok &&
				(response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusBadRequest) {
				continue
			}
			failed++
			continue
		}
		dto, ok := payload.(map[string]any)
		if !ok {
			failed++
			continue
		}
		candidate, ok := taxonomyDetailCandidateFromDTO(kind, itemText(dto, "Name"), instance.ServerID, dto)
		if !ok || candidate.OriginalID != instance.OriginalID {
			continue
		}
		entity := a.finishTaxonomyDetailEntity(r, kind, candidate, virtualID, []*taxonomyDetailCandidate{candidate}, instances)
		taxonomyDetailRememberName(entity, candidate.Name)
		return entity, taxonomyDetailFound
	}
	if failed > 0 {
		writeTaxonomyDetailIncomplete(w, "upstream-unavailable")
		return nil, taxonomyDetailFailed
	}
	return nil, taxonomyDetailMiss
}

// taxonomyDetailNameHint records the route and name of a resolved entity. It is
// a process-lifetime fetch hint, never identity evidence: the IDStore alias
// family alone decides which copies belong to the entity.
type taxonomyDetailNameHint struct {
	route string
	name  string
}

type taxonomyDetailHintStore struct {
	mu      sync.Mutex
	entries map[string]taxonomyDetailNameHint
	order   []string
}

const taxonomyDetailHintLimit = 2048

var taxonomyDetailHints = &taxonomyDetailHintStore{entries: map[string]taxonomyDetailNameHint{}}

func (h *taxonomyDetailHintStore) put(key string, hint taxonomyDetailNameHint) {
	if key == "" || hint.name == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, exists := h.entries[key]; !exists {
		h.order = append(h.order, key)
	}
	h.entries[key] = hint
	for len(h.entries) > taxonomyDetailHintLimit && len(h.order) > 0 {
		oldest := h.order[0]
		h.order = h.order[1:]
		delete(h.entries, oldest)
	}
}

func (h *taxonomyDetailHintStore) get(key string) (taxonomyDetailNameHint, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hint, ok := h.entries[key]
	return hint, ok
}

func taxonomyDetailVirtualHintKey(virtualID string) string {
	return "v\x00" + virtualID
}

func taxonomyDetailRememberName(entity *taxonomyDetailEntity, name string) {
	if entity == nil || name == "" {
		return
	}
	taxonomyDetailHints.put(taxonomyDetailVirtualHintKey(entity.VirtualID), taxonomyDetailNameHint{route: entity.Kind.route, name: name})
}

func taxonomyDetailLookupNameHint(virtualID string) (taxonomyDetailNameHint, bool) {
	return taxonomyDetailHints.get(taxonomyDetailVirtualHintKey(virtualID))
}

// writeTaxonomyDetailError writes the shared taxonomy error shape. An incomplete
// answer carries both the JSON marker and the response header the catalog paths
// use, so a client cannot mistake it for an exact result.
func writeTaxonomyDetailError(w http.ResponseWriter, status int, wireKind, message, reason string, retryable bool) {
	payload := map[string]any{
		"kind":      wireKind,
		"message":   message,
		"code":      taxonomyDetailErrorCode(wireKind),
		"retryable": retryable,
	}
	if reason != "" {
		payload["reason"] = reason
	}
	if status == http.StatusServiceUnavailable {
		payload["EioIncompleteResults"] = true
		w.Header().Set("X-EIO-Results-Incomplete", "true")
	}
	writeJSON(w, status, payload)
}

func taxonomyDetailErrorCode(wireKind string) string {
	switch wireKind {
	case "taxonomy-detail-invalid-name":
		return "TaxonomyDetailInvalidName"
	case "taxonomy-detail-not-found":
		return "ItemNotFound"
	case "taxonomy-detail-ambiguous":
		return "TaxonomyDetailAmbiguous"
	case "taxonomy-detail-incomplete":
		return "TaxonomyDetailIncomplete"
	default:
		return "TaxonomyDetailUnavailable"
	}
}

func writeTaxonomyDetailNotFound(w http.ResponseWriter) {
	writeTaxonomyDetailError(w, http.StatusNotFound, "taxonomy-detail-not-found", "名称地址的条目不存在", "", false)
}

// writeTaxonomyDetailAmbiguous reports several visible entities sharing the
// name that cannot be proven to be one entity. No candidate detail is included:
// the choice would be a guess, and the client can retry by virtual ID once it
// has one from a list.
func writeTaxonomyDetailAmbiguous(w http.ResponseWriter) {
	writeTaxonomyDetailError(w, http.StatusConflict, "taxonomy-detail-ambiguous",
		"多个可见服务器存在同名实体，且没有证据证明它们是同一实体", "", false)
}

func writeTaxonomyDetailIncomplete(w http.ResponseWriter, reason string) {
	writeTaxonomyDetailError(w, http.StatusServiceUnavailable, "taxonomy-detail-incomplete",
		"名称详情无法完整确认，请稍后重试", reason, true)
}
