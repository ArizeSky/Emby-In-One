package backend

// Fixed-path client compatibility entries (execution package A).
//
// Emby clients and their startup probes ask for a handful of literal paths that
// look like the {userId} wildcard but are not user IDs: /Users/Me, /Users/Query,
// /Users/Prefixes, /Users/ItemAccess, /Users/CopyDataOptions and
// /Items/Intros. Before this file they fell through to the generic wildcard or
// to the upstream fallback proxy, where a static name such as "Me" or "Query"
// was mistaken for an account identity (multi-upstream requests even answered
// "Ambiguous upstream target"). Every entry here is answered from local state
// only, so none of these requests can reach an upstream or leak the shared
// upstream account.
//
// The UserDto itself is not rebuilt here: userObjectForRequest reuses the same
// constructor as the generic /Users/{userId} handler, and the query/list views
// use AuthManager's existing DTO builder with the local account state applied.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

const (
	// clientCompatUsersDefaultLimit is the page size /Users/Query answers when
	// the client sends no Limit. Emby's own default is small; the local user
	// list is tiny, so this only bounds the work.
	clientCompatUsersDefaultLimit = 100
	// clientCompatUsersMaxLimit bounds Limit so a caller cannot ask the server
	// to build an unbounded page.
	clientCompatUsersMaxLimit = 500
	// clientCompatUserNameFilterMaxLength bounds the name filters. Local
	// account names are limited to 50 characters where they are created; this
	// ceiling only prevents an unbounded input from reaching the comparison.
	clientCompatUserNameFilterMaxLength = 128
)

// registerClientCompatRoutes wires the literal-path compatibility surface. Go's
// ServeMux prefers a literal segment over a wildcard one, so /Users/Me and
// /Users/Query win over the already registered GET /Users/{userId} handler
// regardless of registration order; the trailing-segment forms do not match
// these patterns at all and keep falling through to the existing fallback
// policy, which is what keeps /Users/Me/... from being read as a user ID.
func (a *App) registerClientCompatRoutes(mux *http.ServeMux) {
	// /Users/Me is for the request's own identity: the same authorization the
	// generic user object keeps (requireAuth plus the live-account recheck in
	// withContext) still applies.
	mux.HandleFunc("GET /Users/Me", a.withContext(a.requireAuth(a.handleUsersMe)))
	// The management list surface is administrator-only. A regular user gets
	// the existing stable 403 from requireAdmin, not a partial list of other
	// accounts.
	mux.HandleFunc("GET /Users/Query", a.withContext(a.requireAdmin(a.handleUsersQuery)))
	mux.HandleFunc("GET /Users/Prefixes", a.withContext(a.requireAdmin(a.handleUsersPrefixes)))
	mux.HandleFunc("GET /Users/ItemAccess", a.withContext(a.requireAdmin(a.handleUsersItemAccess)))
	// CopyDataOptions would advertise a server-side copy capability this proxy
	// does not implement; an explicit 501 is better than letting "CopyDataOptions"
	// be treated as an account name and proxied.
	mux.HandleFunc("GET /Users/CopyDataOptions", a.withContext(a.requireAdmin(a.handleUsersCopyDataOptions)))
	// The global intro list is a diagnostic entry (IntroDebugInfo[]); EIO has no
	// intro debug feed, so the capability is refused explicitly.
	mux.HandleFunc("GET /Items/Intros", a.withContext(a.requireAdmin(a.handleItemsIntros)))
}

// handleUsersMe answers the fixed self path with the authenticated user's DTO.
func (a *App) handleUsersMe(w http.ResponseWriter, r *http.Request) {
	dto, status, message := a.userObjectForRequest(requestContextFrom(r.Context()))
	if status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// localUserEntry is one account the local user-management views describe: the
// administrator (which lives in the config, not in the user store) or a stored
// regular account. disabled is kept separate from the role because the DTO
// shape is the same for both.
type localUserEntry struct {
	id       string
	name     string
	created  int64
	disabled bool
	user     *User
}

// localUserEntries returns every local account, administrator first. The copied
// User values are detached snapshots, so a concurrent admin update cannot change
// the DTO after this point.
func (a *App) localUserEntries() []localUserEntry {
	entries := make([]localUserEntry, 0, 4)
	cfg := a.ConfigStore.Snapshot()
	adminID := ""
	if a.Auth != nil {
		adminID = a.Auth.ProxyUserID()
	}
	entries = append(entries, localUserEntry{id: adminID, name: cfg.Admin.Username})
	if a.UserStore != nil {
		for _, user := range a.UserStore.List() {
			entries = append(entries, localUserEntry{
				id:       user.ID,
				name:     user.Username,
				created:  user.CreatedAt,
				disabled: !user.Enabled,
				user:     user,
			})
		}
	}
	return entries
}

// adminCompatibleUserObject builds the UserDto an administrator-facing list
// returns. It reuses the same constructor the login response uses and then
// applies the local account state that constructor intentionally leaves at the
// regular-user defaults (it was written for an authenticated, enabled account).
func (a *App) adminCompatibleUserObject(entry localUserEntry) map[string]any {
	var dto map[string]any
	if a.Auth == nil {
		dto = map[string]any{}
	} else if entry.user == nil {
		dto = a.Auth.BuildUserObject()
	} else {
		dto = a.Auth.BuildUserObjectForUser(entry.user)
	}
	if policy, ok := dto["Policy"].(map[string]any); ok {
		policy["IsDisabled"] = entry.disabled
		policy["IsHidden"] = false
		policy["IsGuest"] = false
	}
	return dto
}

// clientCompatUsersQuery is the parsed and validated /Users/Query request.
type clientCompatUsersQuery struct {
	startIndex              int
	limit                   int
	sortBy                  []string
	descending              bool
	nameStartsWith          string
	nameStartsWithOrGreater string
	nameContains            string
	nameEndsWith            string
	isDisabled              *bool
	isHidden                *bool
	isGuest                 *bool
}

// parseClientCompatUsersQuery validates a /Users/Query request strictly: only
// documented filters are accepted, booleans must be literal true/false and
// numeric values must be well formed. An unsupported filter is refused instead
// of being silently ignored, because silently returning the whole account list
// for a filter the server cannot honour would answer a question that was not
// asked.
func parseClientCompatUsersQuery(values url.Values) (clientCompatUsersQuery, string) {
	query := clientCompatUsersQuery{limit: clientCompatUsersDefaultLimit}
	for key, rawValues := range values {
		name := strings.ToLower(strings.TrimSpace(key))
		if isProxyCredentialQueryKey(key) {
			// The token is consumed by the middleware; it is not part of the
			// query contract and must not be reported as unsupported.
			continue
		}
		raw := ""
		for _, candidate := range rawValues {
			if strings.TrimSpace(candidate) != "" {
				raw = strings.TrimSpace(candidate)
				break
			}
		}
		switch name {
		case "startindex":
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 0 {
				return query, "StartIndex must be a non-negative integer"
			}
			query.startIndex = parsed
		case "limit":
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 0 {
				return query, "Limit must be a non-negative integer"
			}
			if parsed == 0 {
				parsed = clientCompatUsersDefaultLimit
			}
			if parsed > clientCompatUsersMaxLimit {
				parsed = clientCompatUsersMaxLimit
			}
			query.limit = parsed
		case "sortby":
			fields, message := parseClientCompatUserSortBy(raw)
			if message != "" {
				return query, message
			}
			query.sortBy = fields
		case "sortorder":
			switch strings.ToLower(raw) {
			case "", "ascending", "asc":
				query.descending = false
			case "descending", "desc":
				query.descending = true
			default:
				return query, "SortOrder must be Ascending or Descending"
			}
		case "isdisabled":
			value, ok := parseCompatBool(raw)
			if !ok {
				return query, "IsDisabled must be true or false"
			}
			query.isDisabled = &value
		case "ishidden":
			value, ok := parseCompatBool(raw)
			if !ok {
				return query, "IsHidden must be true or false"
			}
			query.isHidden = &value
		case "isguest":
			value, ok := parseCompatBool(raw)
			if !ok {
				return query, "IsGuest must be true or false"
			}
			query.isGuest = &value
		case "namestartswith":
			value, ok := boundedCompatNameFilter(raw)
			if !ok {
				return query, "NameStartsWith is too long"
			}
			query.nameStartsWith = value
		case "namestartswithorgreater":
			value, ok := boundedCompatNameFilter(raw)
			if !ok {
				return query, "NameStartsWithOrGreater is too long"
			}
			query.nameStartsWithOrGreater = value
		case "namecontains":
			value, ok := boundedCompatNameFilter(raw)
			if !ok {
				return query, "NameContains is too long"
			}
			query.nameContains = value
		case "nameendswith":
			value, ok := boundedCompatNameFilter(raw)
			if !ok {
				return query, "NameEndsWith is too long"
			}
			query.nameEndsWith = value
		default:
			return query, "Unsupported query parameter: " + key
		}
	}
	if len(query.sortBy) == 0 {
		query.sortBy = []string{"sortname"}
	}
	return query, ""
}

// parseClientCompatUserSortBy validates the documented sort fields. Only fields
// the local store can evaluate are accepted; an upstream-only field such as
// LastActivityDate is refused rather than treated as SortName.
func parseClientCompatUserSortBy(raw string) ([]string, string) {
	if raw == "" {
		return nil, ""
	}
	fields := make([]string, 0, 2)
	for _, part := range strings.Split(raw, ",") {
		field := strings.ToLower(strings.TrimSpace(part))
		if field == "" {
			continue
		}
		switch field {
		case "sortname", "username", "datecreated":
			fields = append(fields, field)
		default:
			return nil, "Unsupported SortBy field: " + part
		}
	}
	return fields, ""
}

// boundedCompatNameFilter trims one name filter and enforces its ceiling.
func boundedCompatNameFilter(raw string) (string, bool) {
	if len(raw) > clientCompatUserNameFilterMaxLength {
		return "", false
	}
	return raw, true
}

// parseCompatBool accepts the two literal spellings only. An empty value keeps
// the filter absent, the way Emby clients serialize an unset boolean.
func parseCompatBool(raw string) (value bool, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return false, true
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// handleUsersQuery answers GET /Users/Query from the local accounts only.
func (a *App) handleUsersQuery(w http.ResponseWriter, r *http.Request) {
	query, message := parseClientCompatUsersQuery(r.URL.Query())
	if message != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": message})
		return
	}
	entries := a.filterLocalUsersForQuery(a.localUserEntries(), query)
	sortLocalUserEntries(entries, query.sortBy, query.descending)
	total := len(entries)
	start := query.startIndex
	if start > total {
		start = total
	}
	end := start + query.limit
	if end > total {
		end = total
	}
	items := make([]any, 0, end-start)
	for _, entry := range entries[start:end] {
		items = append(items, a.adminCompatibleUserObject(entry))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Items":            items,
		"TotalRecordCount": total,
		"StartIndex":       query.startIndex,
	})
}

// filterLocalUsersForQuery applies the validated filters. IsHidden and IsGuest
// are always false for local accounts, so asking for either as true answers an
// empty list — the same answer the upstream would give for a server with no
// hidden or guest users — instead of ignoring the filter.
func (a *App) filterLocalUsersForQuery(entries []localUserEntry, query clientCompatUsersQuery) []localUserEntry {
	kept := make([]localUserEntry, 0, len(entries))
	for _, entry := range entries {
		name := strings.ToLower(entry.name)
		if query.isDisabled != nil && entry.disabled != *query.isDisabled {
			continue
		}
		if query.isHidden != nil && *query.isHidden {
			continue
		}
		if query.isGuest != nil && *query.isGuest {
			continue
		}
		if query.nameStartsWith != "" && !strings.HasPrefix(name, strings.ToLower(query.nameStartsWith)) {
			continue
		}
		if query.nameStartsWithOrGreater != "" && strings.Compare(name, strings.ToLower(query.nameStartsWithOrGreater)) < 0 {
			continue
		}
		if query.nameContains != "" && !strings.Contains(name, strings.ToLower(query.nameContains)) {
			continue
		}
		if query.nameEndsWith != "" && !strings.HasSuffix(name, strings.ToLower(query.nameEndsWith)) {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

// sortLocalUserEntries orders the local accounts. The ID tiebreaker makes the
// order deterministic when names or creation times collide, which keeps paging
// stable across identical requests.
func sortLocalUserEntries(entries []localUserEntry, sortBy []string, descending bool) {
	sort.SliceStable(entries, func(i, j int) bool {
		left, right := entries[i], entries[j]
		comparison := 0
		for _, field := range sortBy {
			switch field {
			case "datecreated":
				comparison = compareInt64(left.created, right.created)
			default:
				comparison = strings.Compare(strings.ToLower(left.name), strings.ToLower(right.name))
			}
			if comparison != 0 {
				break
			}
		}
		if comparison == 0 {
			comparison = strings.Compare(left.id, right.id)
		}
		if descending {
			return comparison > 0
		}
		return comparison < 0
	})
}

func compareInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// handleUsersPrefixes answers GET /Users/Prefixes with the documented
// NameIdPair[] shape: one entry per distinct leading letter of the local account
// names. Prefixes are not identities, so Id repeats the prefix rather than
// naming an account; this only groups the /Users/Query result.
func (a *App) handleUsersPrefixes(w http.ResponseWriter, r *http.Request) {
	seen := make(map[string]struct{}, 8)
	prefixes := make([]string, 0, 8)
	for _, entry := range a.localUserEntries() {
		prefix := userPrefixForName(entry.name)
		if prefix == "" {
			continue
		}
		if _, ok := seen[prefix]; ok {
			continue
		}
		seen[prefix] = struct{}{}
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	items := make([]any, 0, len(prefixes))
	for _, prefix := range prefixes {
		items = append(items, map[string]any{"Name": prefix, "Id": prefix})
	}
	writeJSON(w, http.StatusOK, items)
}

// userPrefixForName returns the upper-cased first rune of a name, or "" when the
// name has no printable leading character to group by.
func userPrefixForName(name string) string {
	for _, r := range strings.TrimSpace(name) {
		return strings.ToUpper(string(r))
	}
	return ""
}

// handleUsersItemAccess answers GET /Users/ItemAccess: which local accounts can
// reach the named item. It only answers when every part of the decision is
// provable from local state plus confirmed item metadata. A hidden-library
// configuration makes the answer indeterminate, because resolving an item to its
// library requires the parent ancestry this proxy does not hold for an arbitrary
// item; instead of guessing, the handler refuses with a stable 501.
func (a *App) handleUsersItemAccess(w http.ResponseWriter, r *http.Request) {
	itemID := queryValue(r.URL.Query(), "ItemId")
	if itemID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "ItemId is required"})
		return
	}
	reqCtx := requestContextFrom(r.Context())
	resolved, routeStatus := a.resolveRouteForRequest(reqCtx, itemID)
	if routeStatus != 0 {
		a.writeRouteAccessError(w, routeStatus)
		return
	}
	entries := a.localUserEntries()
	// A user with hidden libraries on the item's server needs library-ancestry
	// proof for this item, which the item DTO does not carry. The decision is
	// indeterminate for that account, so no complete answer is produced — and
	// this is checked before any upstream request so an unanswerable query costs
	// nothing.
	for _, entry := range entries {
		if entry.user == nil || a.HiddenLibraries == nil {
			continue
		}
		hidden := a.HiddenLibraries.HiddenForUser(entry.user.ID)
		if len(hidden[resolved.ServerID]) > 0 {
			writeJSON(w, http.StatusNotImplemented, map[string]any{
				"message": "Item access cannot be determined while hidden libraries are configured",
				"code":    "ItemAccessIndeterminate",
			})
			return
		}
	}
	itemQuery := url.Values{}
	itemQuery.Set("UserId", resolved.Client.clientUserID())
	payload, err := resolved.Client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet,
		"/Users/"+resolved.Client.clientUserID()+"/Items/"+resolved.OriginalID, itemQuery, nil)
	if err != nil {
		a.writeClientCompatUpstreamError(w, err)
		return
	}
	meta, ok := payload.(map[string]any)
	if !ok {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Invalid item response from the upstream"})
		return
	}
	access := make([]any, 0, len(entries))
	for _, entry := range entries {
		allowed, confirmed := a.itemAccessForLocalUser(r, resolved, itemID, meta, entry)
		if !confirmed {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"message": "Item access could not be confirmed for every account",
				"code":    "ItemAccessIndeterminate",
			})
			return
		}
		access = append(access, map[string]any{
			"Id":        entry.id,
			"UserId":    entry.id,
			"UserName":  entry.name,
			"HasAccess": allowed,
		})
	}
	writeJSON(w, http.StatusOK, access)
}

// itemAccessForLocalUser decides one account's access to the item: an enabled
// account with an aggregation-enabled, granted server replica and a confirmed
// parental decision. Other replicas are considered too, so a copy on a server the
// account is granted answers access even when the primary is the one online.
func (a *App) itemAccessForLocalUser(r *http.Request, resolved *routeResolution, itemID string, meta map[string]any, entry localUserEntry) (allowed bool, confirmed bool) {
	if entry.disabled {
		return false, true
	}
	serverAllowed := false
	for _, instance := range a.IDStore.PhysicalInstances(itemID) {
		if !a.isServerAggregationEnabled(instance.ServerID) {
			continue
		}
		if entry.user == nil || len(entry.user.AllowedServers) == 0 {
			serverAllowed = true
			break
		}
		if containsString(entry.user.AllowedServers, instance.ServerID) {
			serverAllowed = true
			break
		}
	}
	if !serverAllowed {
		return false, true
	}
	if entry.user == nil {
		// The administrator's policy is unrestricted; parental limits only
		// exist on stored accounts.
		return true, true
	}
	session := a.newParentalReadSession(entry.user.MaxParentalRating, entry.user.BlockUnratedItems)
	if !session.restricted() {
		return true, true
	}
	decision := a.decideConfirmedItem(r, session, resolved.Client, meta)
	return decision == parentalAllow, decision != parentalUnconfirmed
}

// handleUsersCopyDataOptions refuses the server-side copy capability explicitly:
// EIO does not implement the copy validation or write entry points the contract
// would require, and answering an empty/bogus option list would let the client
// believe a copy can be performed.
func (a *App) handleUsersCopyDataOptions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotImplemented, map[string]any{
		"message": "Copy data options are not provided by this server",
		"code":    "CopyDataOptionsNotSupported",
	})
}

// handleItemsIntros refuses the global intro diagnostic entry the same way: the
// response type is IntroDebugInfo[], and EIO has no intro debug feed to fill it.
func (a *App) handleItemsIntros(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotImplemented, map[string]any{
		"message": "Global intro debug information is not available",
		"code":    "IntroDebugInfoNotSupported",
	})
}

// writeClientCompatUpstreamError answers an upstream failure without copying the
// upstream error text (it can carry the upstream URL). A timeout is separated
// from a transport/5xx failure so a client can tell "slow" from "broken".
func (a *App) writeClientCompatUpstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, context.DeadlineExceeded) || diagnosticError(err) == "timeout" {
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{"message": "Upstream request timed out"})
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed"})
}
