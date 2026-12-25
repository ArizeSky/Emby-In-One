// userdata_overlay.go rebuilds every UserData block in an outbound JSON body
// from the requesting user's own record. A response that keeps any field of the
// shared upstream account's watch state is a privacy leak, so the rebuild never
// "skips": the block is replaced first and only then rebuilt — from the local
// record when one exists, otherwise as Emby's clean default. The recursion only
// recognises UserData-shaped blocks, so an item's own content fields (Name,
// ImageTags, DateCreated, PremiereDate, ...) are never touched.
package backend

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
)

// errPrivacyDepthExceeded reports that an outbound JSON payload was nested too
// deeply for the privacy walker. It reports as a local-read failure so the
// caller answers 502 instead of shipping an unsanitised body.
var errPrivacyDepthExceeded = errors.New("response payload exceeds the privacy recursion depth")

// deniedUserStateKeys lists the UserData keys that describe a viewer's state.
// Every value in this list that an upstream DTO carries belongs to the shared
// account, so the rebuild re-derives each one locally and deletes anything it
// cannot derive (Likes/Dislikes/Rating — the proxy does not track them).
var deniedUserStateKeys = []string{
	"Played",
	"PlayedPercentage",
	"UnplayedItemCount",
	"PlaybackPositionTicks",
	"PlayCount",
	"IsFavorite",
	"LastPlayedDate",
	"Likes",
	"Dislikes",
	"Rating",
}

// privacyItem identifies the item a UserData block describes: a canonical
// virtual item id plus the alias ids the IDStore reports for the same media
// item. A block whose identity is unknown always gets the clean default state,
// never the shared upstream state.
type privacyItem struct {
	virtualID string
	aliases   []string
}

func (item privacyItem) recordIDs() []string {
	if len(item.aliases) == 0 && item.virtualID != "" {
		return []string{item.virtualID}
	}
	return item.aliases
}

// privacyAliases resolves the record window for an item id: the id itself and
// every alias the IDStore groups it under. Nil input yields no aliases, so the
// rebuild writes clean defaults without ever touching the store.
func (a *App) privacyAliases(virtualID string) []string {
	if virtualID == "" {
		return nil
	}
	if a.IDStore != nil {
		return a.IDStore.AliasVirtualIDs(virtualID)
	}
	return []string{virtualID}
}

// localUserState reads the merged record for one item across every alias.
// (nil, nil) means "the user has never touched this item"; only an error
// reports that the record cannot be answered at all.
//
// The per-item preference decision (HideFromResume) is merged in here as well:
// it is a field of the same viewer's item state, and it must be readable even
// when the item has no progress row at all (a hidden, never-played item) and
// when the database predates the preference table (the row is simply absent).
func (a *App) localUserState(userID string, item privacyItem) (*WatchProgress, error) {
	batch, err := a.readLocalUserStateBatch(userID, item.recordIDs())
	if err != nil {
		return nil, err
	}
	return batch.record(item), nil
}

type localUserStateBatch struct {
	userID      string
	progress    map[string]WatchProgress
	preferences map[string]itemPreference
}

func (a *App) readLocalUserStateBatch(userID string, ids []string) (localUserStateBatch, error) {
	batch := localUserStateBatch{userID: userID}
	if a.WatchStore == nil || len(ids) == 0 {
		return batch, nil
	}
	rows, err := a.WatchStore.GetProgressBatch(userID, ids)
	if err != nil {
		return batch, err
	}
	preferences, err := a.WatchStore.GetItemPreferences(userID, ids)
	if err != nil {
		return batch, err
	}
	batch.progress, batch.preferences = rows, preferences
	return batch, nil
}

func (batch localUserStateBatch) record(item privacyItem) *WatchProgress {
	aliases := item.recordIDs()
	record := mergeWatchProgress(aliases, batch.progress)
	if preference := mergeItemPreferences(aliases, batch.preferences); preference.known() {
		if record == nil {
			// A preference-only record: the alias itself carries the state the
			// caller asked about, and no progress fields are invented.
			record = &WatchProgress{ProxyUserID: batch.userID}
			if item.virtualID != "" {
				record.VirtualItemID = item.virtualID
			} else if len(aliases) > 0 {
				record.VirtualItemID = aliases[0]
			}
		}
		record.HideFromResume = preference.HideFromResume
		record.HideRevision = preference.HideRevision
	}
	return record
}

// mergeWatchProgress folds the rows of one alias family into the record the overlay
// answers with. Favorite flags are unions and a favorite-only row must never
// displace the most recently played positive position. Played follows the explicit
// operation order of design 6.5: when any row carries a played_revision, the
// highest revision wins for the whole family, so an explicit unplayed on the alias
// a client currently holds is not overruled by a stale true on an older one. A
// family that has no revision at all keeps the historical OR behaviour.
func mergeWatchProgress(aliases []string, rows map[string]WatchProgress) *WatchProgress {
	var merged *WatchProgress
	var positionTime int64
	var playedRevision int64
	var playedAtRevision bool
	for _, alias := range aliases {
		p, ok := rows[alias]
		if !ok {
			continue
		}
		if merged == nil {
			merged = &WatchProgress{
				ProxyUserID:   p.ProxyUserID,
				VirtualItemID: p.VirtualItemID,
				ServerID:      p.ServerID,
			}
		}
		merged.IsFavorite = merged.IsFavorite || p.IsFavorite
		merged.Played = merged.Played || p.Played
		switch {
		case p.PlayedRevision > playedRevision:
			playedRevision = p.PlayedRevision
			playedAtRevision = p.Played
		case p.PlayedRevision > 0 && p.PlayedRevision == playedRevision:
			playedAtRevision = playedAtRevision || p.Played
		}
		if p.LastPlayed > merged.LastPlayed {
			merged.LastPlayed = p.LastPlayed
		}
		if p.PositionTicks > 0 && (merged.PositionTicks == 0 || p.LastPlayed > positionTime) {
			merged.PositionTicks = p.PositionTicks
			merged.RuntimeTicks = p.RuntimeTicks
			positionTime = p.LastPlayed
		}
	}
	if merged != nil && playedRevision > 0 {
		merged.Played = playedAtRevision
		merged.PlayedRevision = playedRevision
	}
	return merged
}

// isUserDataBlock reports whether a map looks like a UserData DTO. It needs at
// least two watch-state keys, so an ordinary media item (Name, Ids, ...), a
// MediaSource, or a chapter list never matches.
func isUserDataBlock(m map[string]any) bool {
	if m == nil {
		return false
	}
	markers := 0
	for _, key := range []string{
		"PlaybackPositionTicks", "IsFavorite", "Played",
		"PlayedPercentage", "UnplayedItemCount", "LastPlayedDate", "PlayCount",
	} {
		if _, ok := m[key]; ok {
			markers++
		}
	}
	return markers >= 2
}

// durationPercentage converts a position/runtime pair into Emby's
// PlayedPercentage semantics: 100 when fully played, the position ratio
// otherwise, and 0 when there is nothing to express.
func durationPercentage(positionTicks, runtimeTicks int64, played bool) int64 {
	if played {
		return 100
	}
	if runtimeTicks <= 0 || positionTicks <= 0 {
		return 0
	}
	if positionTicks >= runtimeTicks {
		return 100
	}
	return int64(float64(positionTicks) / float64(runtimeTicks) * 100)
}

// rebuildUserDataBlock replaces a UserData block's contents with the values the
// local record yields. When record is nil (no local record / restricted user
// with no watch history yet) the clean Emby default is written. Shared watch
// fields the local record cannot answer are removed instead of kept, so a
// rebuilt block cannot leak the upstream account's state. Identity keys
// (ItemId, Key) carry through — they describe the item, not the viewer — and
// UserId is overwritten with the requesting user's own ID when one is known.
func rebuildUserDataBlock(block map[string]any, userID string, record *WatchProgress, virtualItemID string) map[string]any {
	positionTicks, runtimeTicks, lastPlayed := int64(0), int64(0), int64(0)
	played, favorite := false, false
	if record != nil {
		positionTicks = record.PositionTicks
		runtimeTicks = record.RuntimeTicks
		lastPlayed = record.LastPlayed
		played = record.Played
		favorite = record.IsFavorite
	}
	rebuilt := map[string]any{}
	// Identity keys survive; a rewritten ItemId inside the upstream block is
	// the proxy-facing id the rewriter minted, keep it verbatim.
	for _, key := range []string{"ItemId", "Key"} {
		if value, ok := block[key]; ok {
			rebuilt[key] = value
		}
	}
	if _, ok := block["UserId"]; ok {
		if userID != "" {
			rebuilt["UserId"] = userID
		} else if id, ok := block["UserId"]; ok {
			rebuilt["UserId"] = id
		}
	}
	if virtualItemID != "" {
		if _, ok := rebuilt["ItemId"]; ok {
			rebuilt["ItemId"] = virtualItemID
		}
	}
	rebuilt["PlaybackPositionTicks"] = positionTicks
	rebuilt["Played"] = played
	rebuilt["IsFavorite"] = favorite
	if played {
		rebuilt["PlayCount"] = int64(1)
	} else {
		rebuilt["PlayCount"] = int64(0)
	}
	rebuilt["PlayedPercentage"] = durationPercentage(positionTicks, runtimeTicks, played)
	// HideFromResume is an explicit local decision, not a default: it is only
	// written when the user actually made one (including an explicit false), so a
	// legacy record or a fresh item never carries a value the user did not set.
	// It must survive an empty progress state, which is why it does not depend on
	// the position fields above.
	if record != nil && record.HideRevision > 0 {
		rebuilt["HideFromResume"] = record.HideFromResume
	}
	// UnplayedItemCount is a recursive count: for a Series/Season it is the number
	// of episodes this viewer has not watched. A leaf item never carries one, so
	// the clean default is 0 here. Containers are handled by
	// applyContainerUnplayed, which writes the local number when it can be proven
	// from the shared inventory and this user's own watch rows, and removes the
	// field otherwise (review C-2 / design 6.6).
	rebuilt["UnplayedItemCount"] = int64(0)
	if stamp := lastPlayedUTC(lastPlayed); !stamp.IsZero() {
		rebuilt["LastPlayedDate"] = stamp.Format(embyDateTimeLayout)
		return rebuilt
	}
	return rebuilt
}

// clearUpstreamUserData resets UserData fields to a clean state, preventing the
// upstream admin's watch history from leaking to non-admin users. It covers
// both the standalone UserData DTO shape and an item that carries UserData.
func clearUpstreamUserData(payload any) {
	m, ok := payload.(map[string]any)
	if !ok {
		return
	}
	if isUserDataBlock(m) {
		defaults := map[string]any{}
		for key, value := range m {
			defaults[key] = value
		}
		cleaned := rebuildUserDataBlock(defaults, "", nil, "")
		for key, value := range cleaned {
			m[key] = value
		}
		for _, key := range []string{"LastPlayedDate"} {
			delete(m, key)
		}
	}
	if block, ok := m["UserData"].(map[string]any); ok {
		defaults := map[string]any{}
		for key, value := range block {
			defaults[key] = value
		}
		cleaned := rebuildUserDataBlock(defaults, "", nil, "")
		for key := range block {
			delete(block, key)
		}
		for key, value := range cleaned {
			block[key] = value
		}
		delete(block, "LastPlayedDate")
	}
}

// privacySanitizer walks outbound JSON bodies. Each map is either a UserData
// block (replaced wholesale) or an item/collection that carries child blocks;
// every other value passes through untouched.
type privacySanitizer struct {
	app   *App
	req   *http.Request
	depth int
	err   error
	// List responses queue edits with their resolved identities, then apply
	// them in walk order after the page's records have been read.
	collectIDs map[string]struct{}
	identities map[string]privacyItem
	edits      []func()
	stateBatch *localUserStateBatch
	// episodeCounts caches this request's per-container unplayed answer: one
	// response can reference the same series in several places (a list page, a
	// detail body, a nested UserData DTO) and must not recompute it each time.
	episodeCounts map[string]episodeUnplayedResult
	// forceRootUserData makes a top-level map be treated as a standalone UserData
	// DTO even when it carries a single state field. Marker-count detection is
	// deliberately conservative for arbitrary payloads, but the legacy
	// /Users/{userId}/Items/{itemId}/UserData response contract proves the shape,
	// so a one-field answer there must still be rebuilt (review 04/P3-2).
	forceRootUserData bool
}

// maxPrivacyDepth caps the recursion so a hostile body cannot blow the stack.
const maxPrivacyDepth = 32

// sanitize walks one node. It mutates the input body in place; the surviving
// UserData blocks are always the requesting user's own state.
func (p *privacySanitizer) sanitize(value any, item privacyItem) {
	if p.err != nil || value == nil {
		return
	}
	switch typed := value.(type) {
	case map[string]any:
		p.sanitizeMap(typed, item)
	case []any:
		p.bump()
		for _, entry := range typed {
			p.sanitize(entry, item)
		}
		p.depth--
	}
}

func (p *privacySanitizer) bump() {
	if p.depth++; p.depth > maxPrivacyDepth && p.err == nil {
		p.err = &localWatchReadError{cause: errPrivacyDepthExceeded}
	}
}

func (p *privacySanitizer) sanitizeMap(node map[string]any, item privacyItem) {
	if len(node) == 0 || p.err != nil {
		return
	}
	if p.depth == 0 && p.forceRootUserData && isStandaloneUserDataShaped(node) {
		p.rebuild(node, p.resolveRecordItem(item, node))
		return
	}
	if isUserDataBlock(node) {
		p.rebuild(node, item)
		p.applyStandaloneUnplayed(node, item)
		return // leaf: no nested content to sanitise
	}
	// An item's own Id names the item its nested UserData describes. Walk the
	// payload after rewriteResponseIDs so the id is the proxy-facing one.
	if id, ok := node["Id"].(string); ok && id != "" {
		item = p.identity(id)
	}
	if _, present := node["UserData"]; present {
		if block, ok := node["UserData"].(map[string]any); ok {
			p.rebuild(block, p.resolveRecordItem(item, block))
		}
	}
	// Series/Season are the only containers whose recursive unplayed count this
	// proxy can answer; every other item keeps its rebuilt per-viewer state.
	if itemType, _ := node["Type"].(string); itemType != "" {
		if kind, ok := containerEpisodeKind(itemType); ok && item.virtualID != "" {
			p.applyContainerUnplayed(node, item.virtualID, kind)
		}
	}
	p.bump()
	for key, value := range node {
		if key == "UserData" {
			continue // already handled
		}
		p.sanitize(value, item)
	}
	p.depth--
}

func (p *privacySanitizer) identity(virtualID string) privacyItem {
	if item, ok := p.identities[virtualID]; ok {
		return item
	}
	item := privacyItem{virtualID: virtualID, aliases: p.app.privacyAliases(virtualID)}
	if p.identities != nil {
		p.identities[virtualID] = item
	}
	return item
}

// resolveRecordItem merges the caller's id hint with a block's own ItemId.
func (p *privacySanitizer) resolveRecordItem(enclosing privacyItem, block map[string]any) privacyItem {
	primary := enclosing.virtualID
	aliases := enclosing.aliases
	if primary == "" {
		for _, alias := range aliases {
			if alias != "" {
				primary = alias
				break
			}
		}
	}
	if id, _ := block["ItemId"].(string); id != "" && id != primary && !slices.Contains(aliases, id) {
		aliases = append(slices.Clone(aliases), id)
		if primary == "" {
			primary = id
		}
	}
	return privacyItem{virtualID: primary, aliases: aliases}
}

// rebuild rebuilds one UserData block. It sets p.err when the record read must
// fail so the caller answers 502 instead of writing a body with stale values.
func (p *privacySanitizer) rebuild(block map[string]any, item privacyItem) {
	if p.collectIDs != nil {
		for _, id := range item.recordIDs() {
			p.collectIDs[id] = struct{}{}
		}
		p.edits = append(p.edits, func() { p.rebuild(block, item) })
		return
	}
	var record *WatchProgress
	var userID string
	if p.stateBatch != nil {
		userID = p.stateBatch.userID
		record = p.stateBatch.record(item)
	} else {
		userID = p.userID()
		var err error
		record, err = p.app.localUserState(userID, item)
		if err != nil {
			p.err = &localWatchReadError{cause: err}
			return
		}
	}
	rebuilt := rebuildUserDataBlock(block, userID, record, item.virtualID)
	for key := range block {
		delete(block, key)
	}
	for key, value := range rebuilt {
		block[key] = value
	}
}

// ————— public entry points ————————————————
//
// sanitizeResponseUserData rewrites payload in place for a restricted user and
// recurses through arrays, SearchHints, nested items (MediaSources, Parts,
// ...), and standalone UserData DTOs. It returns an error when the local store
// must be read but fails: the caller answers 502 rather than writing a body
// that still carries the shared state. Admins and anonymous callers pass
// through untouched (privacyPassThrough keeps the existing pass-through
// semantics for the audiences the shared state already belongs to).
func (a *App) sanitizeResponseUserData(r *http.Request, payload any) error {
	if a.responsePrivacyMode(r) == privacyPassThrough {
		return nil
	}
	w := a.privacySanitizer(r)
	w.sanitize(payload, privacyItem{})
	return w.err
}

// sanitizeResponseUserDataItems is the list form of sanitizeResponseUserData:
// each item's own Id names its record identity; an array element without an Id
// still gets clean default state for any UserData it carries.
func (a *App) sanitizeResponseUserDataItems(r *http.Request, items []map[string]any) error {
	a.filterListVersions(r, items)
	if a.responsePrivacyMode(r) == privacyPassThrough {
		return nil
	}
	w := a.privacySanitizer(r)
	if a.WatchStore != nil {
		w.identities = make(map[string]privacyItem, len(items))
		w.collectIDs = make(map[string]struct{}, len(items))
	}
	for _, item := range items {
		if w.err != nil {
			return w.err
		}
		id, _ := item["Id"].(string)
		w.sanitize(item, w.identity(id))
	}
	if w.err != nil || w.collectIDs == nil {
		return w.err
	}
	batch, err := a.readLocalUserStateBatch(w.userID(), slices.Collect(maps.Keys(w.collectIDs)))
	if err != nil {
		return &localWatchReadError{cause: err}
	}
	w.collectIDs = nil
	w.stateBatch = &batch
	for _, edit := range w.edits {
		edit()
	}
	return nil
}

// sanitizeResponseUserDataScoped pins the virtual item id for a standalone
// response whose body may not carry the id (items on fallback passthrough
// paths, an upstream UserData write acknowledgement, ...).
func (a *App) sanitizeResponseUserDataScoped(r *http.Request, virtualItemID string, payload any) error {
	if a.responsePrivacyMode(r) == privacyPassThrough {
		return nil
	}
	w := a.privacySanitizer(r)
	w.sanitize(payload, w.identity(virtualItemID))
	return w.err
}

// isStandaloneUserDataShaped reports whether a top-level map can only be a
// standalone UserData DTO: it carries at least one state key and none of the
// content shapes an item or container has. It is only consulted on routes whose
// response contract proves a UserData body, so the marker count can be lower
// than isUserDataBlock's without weakening arbitrary payload detection.
func isStandaloneUserDataShaped(node map[string]any) bool {
	for _, key := range []string{"MediaSources", "MediaStreams", "Items", "Type", "Container", "Name", "ImageTags"} {
		if _, present := node[key]; present {
			return false
		}
	}
	for _, key := range []string{
		"PlaybackPositionTicks", "IsFavorite", "Played",
		"PlayedPercentage", "UnplayedItemCount", "LastPlayedDate", "PlayCount",
	} {
		if _, present := node[key]; present {
			return true
		}
	}
	return false
}

// standaloneUserDataResponse reports whether the request's response contract is
// a standalone UserData DTO. The legacy item UserData endpoint is the one route
// that proves that shape today (its write acknowledgement is the upstream DTO).
func standaloneUserDataResponse(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	path := strings.ToLower(strings.TrimSuffix(r.URL.Path, "/"))
	if !strings.HasSuffix(path, "/userdata") {
		return false
	}
	return r.Method == http.MethodPost || r.Method == http.MethodGet
}

// privacySanitizer returns the request's privacy walker.
func (a *App) privacySanitizer(r *http.Request) *privacySanitizer {
	return &privacySanitizer{app: a, req: r, forceRootUserData: standaloneUserDataResponse(r)}
}

// strictSanitizedUserData applies the per-user privacy rebuild and answers
// 502 on a failed local read: a handler must never degrade a read failure into
// shipping the shared upstream state. It writes the error response itself.
func (a *App) strictSanitizedUserData(w http.ResponseWriter, r *http.Request, virtualItemID string, payload any) bool {
	if err := a.sanitizeResponseUserDataScoped(r, virtualItemID, payload); err != nil {
		a.writeLocalWatchReadError(w, err)
		return false
	}
	return true
}

// strictSanitizedUserDataItems is the list form of strictSanitizedUserData.
func (a *App) strictSanitizedUserDataItems(w http.ResponseWriter, r *http.Request, items []map[string]any) bool {
	if err := a.sanitizeResponseUserDataItems(r, items); err != nil {
		a.writeLocalWatchReadError(w, err)
		return false
	}
	return true
}

// localWatchState keeps the alias-aware merge the existing call sites rely on
// (user_filter.go, media_nextup.go, ...). It is now a thin wrapper over
// localUserState so the merge semantics live in exactly one place.
func (a *App) localWatchState(userID, virtualItemID string) (*WatchProgress, error) {
	return a.localUserState(userID, privacyItem{virtualID: virtualItemID, aliases: a.privacyAliases(virtualItemID)})
}

// ————— per-user recursive unplayed counts (N-4) ————————————————
//
// Series/Season carry Emby's RecursiveUnplayedItemCount and
// UserData.UnplayedItemCount, both of which describe the *shared* upstream account
// in the body this overlay rewrites. For a restricted local user they are replaced
// with the same locally computed number, or removed together when the proxy cannot
// prove it. A container never gets a number the proxy cannot derive from the
// user's own per-episode watch rows.

// containerUnplayed resolves (and caches per request) the count of one container.
func (p *privacySanitizer) containerUnplayed(virtualID string, kind episodeCountKind) episodeUnplayedResult {
	cacheKey := string(kind) + "\x00" + virtualID
	if cached, ok := p.episodeCounts[cacheKey]; ok {
		return cached
	}
	result := p.app.episodeUnplayedFor(p.context(), p.requestContext(), p.userID(), virtualID, kind)
	if p.episodeCounts == nil {
		p.episodeCounts = map[string]episodeUnplayedResult{}
	}
	p.episodeCounts[cacheKey] = result
	return result
}

func (p *privacySanitizer) context() context.Context {
	if p == nil || p.req == nil {
		return context.Background()
	}
	return p.req.Context()
}

func (p *privacySanitizer) requestContext() *RequestContext {
	if p == nil || p.req == nil {
		return nil
	}
	return requestContextFrom(p.req.Context())
}

// userID is the identity the local watch rows are keyed by, resolved exactly the
// way the UserData rebuild resolves it.
func (p *privacySanitizer) userID() string {
	if p == nil {
		return ""
	}
	return p.app.clientFacingUserIDFor(p.req)
}

// applyContainerUnplayed rewrites the two count fields of one Series/Season item
// and the container-level Played/PlayedPercentage the same set proves. Unknown
// removes the fields instead of writing a number, forces Played=false and drops the
// percentage, because neither can be derived.
func (p *privacySanitizer) applyContainerUnplayed(item map[string]any, virtualID string, kind episodeCountKind) {
	if p.collectIDs != nil {
		p.edits = append(p.edits, func() { p.applyContainerUnplayed(item, virtualID, kind) })
		return
	}
	result := p.containerUnplayed(virtualID, kind)
	block, hasBlock := item["UserData"].(map[string]any)
	if result.Known {
		count := int64(result.Unplayed)
		item["RecursiveUnplayedItemCount"] = count
		item["EioUnplayedCountStatus"] = "known"
		if hasBlock {
			block["UnplayedItemCount"] = count
			block["Played"] = result.containerPlayed()
			block["PlayedPercentage"] = result.containerPlayedPercentage()
		}
		return
	}
	delete(item, "RecursiveUnplayedItemCount")
	item["EioUnplayedCountStatus"] = "unknown"
	if hasBlock {
		delete(block, "UnplayedItemCount")
		delete(block, "PlayedPercentage")
		block["Played"] = false
	}
}

// applyStandaloneUnplayed handles a UserData DTO that is not nested inside its
// item. When its identity resolves to a container the count is written or removed
// like the nested case; when it does not, the unprovable count field is deleted
// rather than guessed (design 6.6).
func (p *privacySanitizer) applyStandaloneUnplayed(block map[string]any, item privacyItem) {
	if p.collectIDs != nil {
		p.edits = append(p.edits, func() { p.applyStandaloneUnplayed(block, item) })
		return
	}
	kind, virtualID, ok := p.resolveContainerIdentity(block, item)
	if !ok {
		delete(block, "UnplayedItemCount")
		return
	}
	result := p.containerUnplayed(virtualID, kind)
	if result.Known {
		block["UnplayedItemCount"] = int64(result.Unplayed)
		block["Played"] = result.containerPlayed()
		block["PlayedPercentage"] = result.containerPlayedPercentage()
		return
	}
	delete(block, "UnplayedItemCount")
	delete(block, "PlayedPercentage")
	block["Played"] = false
}

// resolveContainerIdentity finds a container identity for a standalone UserData
// DTO: the enclosing item's id, the block's own ItemId, or a verified alias of
// either. An id that is neither a Season (IDStore season ownership) nor a series
// with a stored inventory is not a container this proxy can count.
func (p *privacySanitizer) resolveContainerIdentity(block map[string]any, item privacyItem) (episodeCountKind, string, bool) {
	candidates := make([]string, 0, len(item.aliases)+2)
	if item.virtualID != "" {
		candidates = append(candidates, item.virtualID)
	}
	if id, ok := block["ItemId"].(string); ok && id != "" {
		candidates = append(candidates, id)
	}
	candidates = append(candidates, item.aliases...)
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if kind, ok := p.app.containerKindFor(candidate); ok {
			return kind, candidate, true
		}
	}
	return "", "", false
}

// containerKindFor classifies one virtual id as a Season (IDStore season
// ownership) or a Series (a stored physical inventory). Anything else is not
// countable.
func (a *App) containerKindFor(virtualID string) (episodeCountKind, bool) {
	if a == nil || a.IDStore == nil || virtualID == "" {
		return "", false
	}
	seriesCandidate := false
	for _, instance := range a.IDStore.PhysicalInstances(virtualID) {
		if len(a.IDStore.resourceParentIDs("season", instance.ServerID, instance.OriginalID)) > 0 {
			return episodeCountSeason, true
		}
		if a.EpisodeInventory != nil && a.EpisodeInventory.hasSeriesSource(instance.ServerID, instance.OriginalID) {
			seriesCandidate = true
		}
	}
	if seriesCandidate {
		return episodeCountSeries, true
	}
	return "", false
}
