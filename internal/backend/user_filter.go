package backend

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The upstream answers item queries with the *shared* account's user state, so a
// filter like IsFavorite returns someone else's favorites — and worse, it narrows
// the candidate set, so an item the local user favorited but the shared account
// never did cannot come back at all. The proxy answers the filters it can compute
// from the local WatchStore itself.
const (
	filterIsFavorite  = "isfavorite"
	filterIsPlayed    = "isplayed"
	filterIsResumable = "isresumable"
	filterIsUnplayed  = "isunplayed"
)

// localFilterScanLimit caps how many upstream items one locally-answered filter may
// pull. The shared account's filter cannot narrow the candidate set — that is the
// whole problem — so the proxy asks for the unfiltered set and intersects it
// locally. Past this many items the page is served from a truncated candidate set,
// which is logged.
const localFilterScanLimit = 5000

// filterNoticeHeader carries the "this filter is not isolated per user" hint to
// callers that can read response headers. Emby clients ignore unknown headers.
const filterNoticeHeader = "X-Emby-In-One-Filter-Notice"

// noticeInterval throttles the operator hints so paging through a list cannot flood
// the log with the same line.
const noticeInterval = time.Minute

// localSortFields are the item fields the local sort reads. A client that sorts by a
// field it never asked for would otherwise get a page sorted by missing values.
var localSortFields = []string{"SortName", "DateCreated", "ProductionYear", "CommunityRating"}

// userStateFilter is the parsed Filters query parameter.
type userStateFilter struct {
	favorite  bool
	played    bool
	resumable bool
	// unplayed is the local complement of played: unplayed = every visible item
	// minus the aliases this user has played. The local store only knows what
	// the user touched, so a pure-negative filter needs the directory candidate
	// set; it is never answered from the watch history itself.
	unplayed bool
	// passthrough keeps every filter value the proxy cannot answer locally; it stays
	// in the upstream query so the client's intent is never silently dropped.
	passthrough []string
	// notices names the user-state values that had to be passed through, so the
	// operator can be told that they still follow the shared account.
	notices []string
}

// active reports whether any part of the filter is answered locally.
func (f userStateFilter) active() bool {
	return f.favorite || f.played || f.resumable || f.unplayed
}

// positive reports whether the filter contains a positive local predicate whose
// ID-driven candidate set can be collected from the local records. IsUnplayed is
// a complement and never counts as a positive predicate.
func (f userStateFilter) positive() bool {
	return f.favorite || f.played || f.resumable
}

// contradictory reports a filter that can match nothing: an item is either
// played or unplayed, never both.
func (f userStateFilter) contradictory() bool {
	return f.played && f.unplayed
}

// parseUserStateFilter reads the Filters query parameter. Contradictory or unknown
// values are kept verbatim in passthrough.
func parseUserStateFilter(values url.Values) userStateFilter {
	var f userStateFilter
	key := queryKey(values, "Filters")
	if key == "" {
		return f
	}
	seen := map[string]bool{}
	for _, raw := range values[key] {
		for _, part := range strings.Split(raw, ",") {
			value := strings.TrimSpace(part)
			if value == "" {
				continue
			}
			normalized := strings.ToLower(value)
			if seen[normalized] {
				continue
			}
			seen[normalized] = true
			switch normalized {
			case filterIsFavorite:
				f.favorite = true
			case filterIsPlayed:
				f.played = true
			case filterIsResumable:
				f.resumable = true
			case filterIsUnplayed:
				// The complement is computed locally from the visible directory
				// candidates minus this user's played aliases; the shared account's
				// IsUnplayed filter must never narrow the candidate set.
				f.unplayed = true
			default:
				f.passthrough = append(f.passthrough, value)
				if isUnlocalizedUserFilter(normalized) {
					f.notices = append(f.notices, value)
				}
			}
		}
	}
	return f
}

// isUnlocalizedUserFilter names the user-state filters the local store cannot
// answer. IsUnplayed is computed locally as a complement over the directory
// candidate set; Likes/Dislikes are not recorded at all, and IsFavoriteOrLiked
// includes those likes.
func isUnlocalizedUserFilter(normalized string) bool {
	switch normalized {
	case "likes", "dislikes", "isfavoriteorliked":
		return true
	default:
		return false
	}
}

// stripFrom rewrites the Filters values in place, dropping the ones answered
// locally and keeping the rest under their original spelling.
func (f userStateFilter) stripFrom(values url.Values) {
	key := queryKey(values, "Filters")
	if key == "" {
		return
	}
	values.Del(key)
	if len(f.passthrough) > 0 {
		values.Set(key, strings.Join(f.passthrough, ","))
	}
}

// localUserStateFilter parses the request's filters and emits the hint for the ones
// the proxy cannot answer per user. Admins are left out: the shared account's state
// is their own state, so the hint would be misleading.
func (a *App) localUserStateFilter(w http.ResponseWriter, r *http.Request, values url.Values) userStateFilter {
	f := parseUserStateFilter(values)
	if len(f.notices) > 0 && isRegularProxyUser(r) {
		a.hintUnlocalizedFilter(w, f.notices)
	}
	return f
}

// prepareLocalUserFilter rewrites an upstream item query for a locally-answered
// filter. It returns true only when the caller must serve the response differently:
// the localizable filters are removed and the upstream is asked for the whole
// candidate set instead of the shared account's page, so the caller has to intersect
// the response locally and then sort and page it itself.
func (a *App) prepareLocalUserFilter(w http.ResponseWriter, r *http.Request, values url.Values) (userStateFilter, bool) {
	f := a.localUserStateFilter(w, r, values)
	if a.WatchStore == nil || !isRegularProxyUser(r) || !f.active() {
		return f, false
	}
	f.stripFrom(values)
	// What comes back is a candidate set, not the answer.
	setQueryValue(values, "StartIndex", "0")
	setQueryValue(values, "Limit", strconv.Itoa(a.limits().localScan))
	ensureSortFields(values)
	return f, true
}

// localUserStateIntersect is the variant for endpoints whose candidate set is fixed
// by the request itself (GET /Items?Ids=...). The filters are still stripped so the
// shared account cannot hide the items, but the paging is left alone.
func (a *App) localUserStateIntersect(w http.ResponseWriter, r *http.Request, values url.Values) (userStateFilter, bool) {
	f := a.localUserStateFilter(w, r, values)
	if a.WatchStore == nil || !isRegularProxyUser(r) || !f.active() {
		return f, false
	}
	f.stripFrom(values)
	ensureSortFields(values)
	return f, true
}

// isRegularProxyUser reports whether the request carries a non-admin proxy user,
// the only callers with a local record of their own.
func isRegularProxyUser(r *http.Request) bool {
	reqCtx := requestContextFrom(r.Context())
	return reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin"
}

// hintUnlocalizedFilter tells the operator that a filter still follows the shared
// upstream account. The response is the only channel a client can see, so the hint
// is a header plus a throttled log line for the panel.
func (a *App) hintUnlocalizedFilter(w http.ResponseWriter, values []string) {
	if len(values) == 0 {
		return
	}
	joined := strings.Join(values, ",")
	if w != nil {
		w.Header().Set(filterNoticeHeader, joined+" is not isolated per user")
	}
	if a.Logger == nil || !a.noticeThrottle.allow(joined) {
		return
	}
	a.Logger.Warnf("Filters=%s is not computed per user: it still follows the shared upstream account", joined)
}

// noticeThrottle keeps one paging session from flooding the log with the same hint.
// Each App owns one, so tests and restarts start clean.
type noticeThrottle struct {
	mu     sync.Mutex
	lastAt map[string]time.Time
}

func (t *noticeThrottle) allow(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lastAt == nil {
		t.lastAt = map[string]time.Time{}
	}
	now := time.Now()
	if last, ok := t.lastAt[key]; ok && now.Sub(last) < noticeInterval {
		return false
	}
	t.lastAt[key] = now
	return true
}

// localUserStateRows returns the local records satisfying every locally-computed
// predicate, keyed by virtual item ID.
func (a *App) localUserStateRows(proxyUserID string, f userStateFilter) map[string]WatchProgress {
	// One implementation: the candidate collector already needed the same rows, and
	// two copies had drifted in how they reported a read failure.
	matched, err := a.localFilterStateRows(proxyUserID, f)
	if err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("local user-state filter read failed: %s", redactURLInError(err))
		}
		return nil
	}
	return matched
}

func satisfiesUserState(p WatchProgress, f userStateFilter) bool {
	if f.contradictory() {
		return false
	}
	if f.favorite && !p.IsFavorite {
		return false
	}
	if f.played && !p.Played {
		return false
	}
	if f.resumable && !(p.PositionTicks > 0 && !p.Played) {
		return false
	}
	if f.unplayed && p.Played {
		return false
	}
	return true
}

// filterCatalogItemsByLocalState keeps the merged candidates the local record
// matches and returns each survivor's local sort state. Positive predicates are
// intersected with the local positive rows; IsUnplayed is the complement and is
// answered by excluding every candidate whose local alias family is played. Both
// passes run after deduplication/ID rewriting and before the final sort/page cut.
func (a *App) filterCatalogItemsByLocalState(r *http.Request, items []map[string]any, f userStateFilter) ([]map[string]any, map[string]catalogUserSortState, error) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || a.WatchStore == nil {
		return items, nil, nil
	}
	if f.contradictory() {
		// Played and unplayed are mutually exclusive: the intersection is a
		// proven empty set, never an upstream answer.
		return []map[string]any{}, nil, nil
	}
	states := map[string]catalogUserSortState{}
	kept := items
	if f.positive() {
		if len(items) >= a.limits().localScan && a.Logger != nil {
			a.Logger.Warnf("local user-state filter scanned %d upstream items (limit %d): the result may be truncated",
				len(items), a.limits().localScan)
		}
		// The positive candidate collection already read the same rows and
		// reported a read failure as an incomplete candidate set; this second read
		// keeps the historical degrade-to-empty behaviour instead of turning a
		// partial answer into an error.
		matched := a.localUserStateRows(reqCtx.ProxyUser.UserID, f)
		kept = make([]map[string]any, 0, len(items))
		for _, item := range items {
			id := itemID(item)
			row, ok := matched[id]
			if !ok {
				continue
			}
			states[id] = catalogUserSortState{favorite: row.IsFavorite, played: row.Played, lastPlayed: row.LastPlayed}
			kept = append(kept, item)
		}
	}
	if !f.unplayed {
		return kept, states, nil
	}
	return a.excludePlayedItems(reqCtx.ProxyUser.UserID, kept, states)
}

// excludePlayedItems removes the candidates whose local alias family is played.
// The candidates are already merged to virtual IDs, so the local record keyed by
// any alias of the item applies. A read failure is returned, never treated as
// "nothing was played": that would turn an unknown state into a wrong list.
func (a *App) excludePlayedItems(proxyUserID string, items []map[string]any, states map[string]catalogUserSortState) ([]map[string]any, map[string]catalogUserSortState, error) {
	if len(items) == 0 {
		return items, states, nil
	}
	families := make([][]string, len(items))
	ids := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		id := itemID(item)
		aliases := []string{id}
		if id != "" {
			aliases = append(aliases, a.privacyAliases(id)...)
		}
		families[i] = aliases
		for _, alias := range aliases {
			if alias == "" || seen[alias] {
				continue
			}
			seen[alias] = true
			ids = append(ids, alias)
		}
	}
	table, err := a.WatchStore.GetProgressBatch(proxyUserID, ids)
	if err != nil {
		return nil, nil, err
	}
	if states == nil {
		states = make(map[string]catalogUserSortState, len(items))
	}
	kept := make([]map[string]any, 0, len(items))
	for i, item := range items {
		merged := mergeWatchProgress(families[i], table)
		state := catalogUserSortState{}
		if merged != nil {
			state = catalogUserSortState{favorite: merged.IsFavorite, played: merged.Played, lastPlayed: merged.LastPlayed}
		}
		states[itemID(item)] = state
		if merged != nil && merged.Played {
			continue
		}
		kept = append(kept, item)
	}
	return kept, states, nil
}

// A local list defaults to recent activity. Keep that order for ties and
// for unsupported local sorts, without consulting shared upstream UserData.
func localItemSort(items []map[string]any, query url.Values, states map[string]catalogUserSortState) {
	if catalogHasRandomSort(query) {
		_ = sortCatalogItemsWithStates(items, query, states)
		return
	}
	order := strings.TrimSpace(queryValue(query, "SortOrder"))
	sortItemsByRecency(items, states, strings.EqualFold(order, "Ascending"))
	fields := localSortFieldPrefix(query)
	if len(fields) == 0 {
		return
	}
	entries := localCatalogSortEntriesFromStates(items, states)
	sort.SliceStable(entries, func(i, j int) bool {
		for _, field := range fields {
			var cmp int
			// Preserve the local list's case-sensitive name ordering.
			switch field.name {
			case "name":
				cmp = strings.Compare(itemText(entries[i].item, "Name"), itemText(entries[j].item, "Name"))
			case "sortname":
				cmp = strings.Compare(itemSortName(entries[i].item), itemSortName(entries[j].item))
			default:
				cmp = compareCatalogEntryField(entries[i], entries[j], field.name)
			}
			if cmp != 0 {
				if field.descending {
					return cmp > 0
				}
				return cmp < 0
			}
		}
		return false
	})
	for i := range entries {
		items[i] = entries[i].item
	}
}

// localSortFieldPrefix keeps the leading SortBy keys the catalog comparator
// supports. A local list is the user's own state, so an unsupported later key
// (e.g. SortName,DefinitelyUnknown) still sorts by its supported primary key with
// recency as the tiebreaker instead of discarding the whole client order.
func localSortFieldPrefix(query url.Values) []catalogSortField {
	if fields, err := catalogSortFields(query); err == nil {
		return fields
	}
	sortByKey := queryKey(query, "SortBy")
	if sortByKey == "" {
		return nil
	}
	keys := splitQueryList(strings.Join(query[sortByKey], ","))
	orderKey := queryKey(query, "SortOrder")
	var orders []string
	if orderKey != "" {
		orders = splitQueryList(strings.Join(query[orderKey], ","))
	}
	var fields []catalogSortField
	for i := range keys {
		single := url.Values{"SortBy": {keys[i]}}
		if len(orders) > 0 {
			single.Set("SortOrder", orders[min(i, len(orders)-1)])
		}
		field, err := catalogSortFields(single)
		if err != nil || len(field) != 1 {
			break
		}
		fields = append(fields, field[0])
	}
	return fields
}

func sortItemsByRecency(items []map[string]any, states map[string]catalogUserSortState, ascending bool) {
	sort.SliceStable(items, func(x, y int) bool {
		left := states[itemID(items[x])].lastPlayed
		right := states[itemID(items[y])].lastPlayed
		if left == right {
			return false
		}
		if ascending {
			return left < right
		}
		return left > right
	})
}

// ensureSortFields asks the upstream for the fields the local sort reads, on top of
// whatever the client already requested.
func ensureSortFields(values url.Values) {
	key := queryKey(values, "Fields")
	if key == "" {
		key = "Fields"
	}
	existing := splitQueryList(strings.Join(values[key], ","))
	seen := make(map[string]bool, len(existing))
	for _, field := range existing {
		seen[strings.ToLower(field)] = true
	}
	for _, field := range localSortFields {
		if !seen[strings.ToLower(field)] {
			existing = append(existing, field)
		}
	}
	values.Set(key, strings.Join(existing, ","))
	ensureCatalogSortFields(values)
}

// queryKey returns the spelling a parameter actually uses, or "" when absent.
func queryKey(values url.Values, name string) string {
	// Prefer the canonical spelling, then a deterministic spelling when a
	// malformed client sends multiple case variants. Never depend on map order.
	if _, ok := values[name]; ok {
		return name
	}
	selected := ""
	for key := range values {
		if strings.EqualFold(key, name) && (selected == "" || key < selected) {
			selected = key
		}
	}
	return selected
}

func splitQueryList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func itemID(m map[string]any) string {
	id, _ := m["Id"].(string)
	return id
}

func itemText(m map[string]any, key string) string {
	value, _ := m[key].(string)
	return value
}

// itemSortName falls back to Name for the items the upstream returned without the
// SortName field.
func itemSortName(m map[string]any) string {
	if name := itemText(m, "SortName"); name != "" {
		return name
	}
	return itemText(m, "Name")
}

func itemNumber(m map[string]any, key string) float64 {
	switch typed := m[key].(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	default:
		return 0
	}
}
