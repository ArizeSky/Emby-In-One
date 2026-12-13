package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Wire names of the browse-round protocol. The request parameter is consumed
// locally and must never reach an upstream: it is our own opaque round id, not
// an Emby parameter.
const (
	catalogBrowseParam       = "EioBrowseId"
	catalogBrowseHeaderID    = "X-EIO-Browse-Id"
	catalogBrowseHeaderUntil = "X-EIO-Browse-Expires-At"
)

// takeCatalogBrowseID removes and returns the round id a request carries.
// It is case-insensitive because clients vary in how they echo parameters.
func takeCatalogBrowseID(query url.Values) string {
	if len(query) == 0 {
		return ""
	}
	id := ""
	for key, values := range query {
		if !strings.EqualFold(key, catalogBrowseParam) {
			continue
		}
		if id == "" && len(values) > 0 {
			id = values[0]
		}
		delete(query, key)
	}
	return strings.TrimSpace(id)
}

// browseQueryDigest identifies the candidate set and its order. StartIndex,
// Limit and the round id are paging state, not query identity, so they are
// excluded; everything else (including a random sort seed) is part of it.
func browseQueryDigest(path string, query url.Values) string {
	canonical := make(url.Values, len(query))
	for key := range query {
		switch {
		case strings.EqualFold(key, catalogBrowseParam),
			strings.EqualFold(key, "StartIndex"),
			strings.EqualFold(key, "Limit"):
			continue
		}
		// Preserve value order and key spelling: the first scalar value wins,
		// and upstreams can distinguish keys even when a local handler folds case.
		canonical[key] = query[key]
	}
	sum := sha256.Sum256([]byte(path + "\x00" + canonical.Encode()))
	return hex.EncodeToString(sum[:16])
}

// browseOwnerDigest binds a round to the local user and the client device that
// created it, so a round id alone never reads another user's listing and two
// windows that identify themselves differently cannot share one round.
func browseOwnerDigest(reqCtx *RequestContext) string {
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return ""
	}
	device := ""
	if reqCtx.Headers != nil {
		device = strings.TrimSpace(reqCtx.Headers.Get("X-Emby-Device-Id"))
		if device == "" {
			device = strings.TrimSpace(reqCtx.Headers.Get("X-Emby-Client"))
		}
	}
	sum := sha256.Sum256([]byte(reqCtx.ProxyUser.UserID + "\x00" + device))
	return hex.EncodeToString(sum[:16])
}

// Without a device ID the session disambiguates implicit pagination and new
// builds. Explicit round IDs still work across a token rotation for the owner.
func browseImplicitSession(reqCtx *RequestContext) string {
	if reqCtx == nil || reqCtx.ProxyToken == "" || strings.TrimSpace(reqCtx.Headers.Get("X-Emby-Device-Id")) != "" {
		return ""
	}
	sum := sha256.Sum256([]byte(reqCtx.ProxyToken))
	return hex.EncodeToString(sum[:16])
}

// browsePolicyServers lists every aggregated server this request may use. Only
// the aggregation switch and the account grant decide membership, never the
// temporary online state.
func (a *App) browsePolicyServers(reqCtx *RequestContext) []string {
	cfg := a.ConfigStore.Snapshot()
	servers := make([]string, 0, len(cfg.Upstream))
	for _, upstream := range cfg.Upstream {
		if a.canUseAggregatedServer(reqCtx, upstream.ID) {
			servers = append(servers, upstream.ID)
		}
	}
	sort.Strings(servers)
	return servers
}

// browsePolicyDigest covers everything that decides which members may be shown.
// Upstream online state is deliberately not part of it: a server that is
// briefly offline must not invalidate a round that was built while it was
// readable.
func (a *App) browsePolicyDigest(reqCtx *RequestContext) string {
	var sb strings.Builder
	sb.WriteString(strings.Join(a.browsePolicyServers(reqCtx), ","))
	sb.WriteByte('\n')
	hidden := a.hiddenLibrariesFor(reqCtx)
	hiddenKeys := make([]string, 0, len(hidden))
	for serverID, libraries := range hidden {
		for libraryID := range libraries {
			hiddenKeys = append(hiddenKeys, serverID+":"+libraryID)
		}
	}
	sort.Strings(hiddenKeys)
	sb.WriteString(strings.Join(hiddenKeys, ","))
	sb.WriteByte('\n')
	if reqCtx != nil && reqCtx.Parental != nil {
		sb.WriteString(strconv.Itoa(reqCtx.Parental.maxRating))
		sb.WriteByte(':')
		sb.WriteString(strconv.FormatBool(reqCtx.Parental.blockUnrated))
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:16])
}

// catalogBrowseWindow reads the page window the client asked for. It must be
// called on the request's original query, because the listing handlers rewrite
// StartIndex/Limit before scanning (requestMergedCandidateSet sets StartIndex=0
// and a large scan limit). A missing limit keeps the historical "everything from
// the offset" behaviour of paginateItems.
func catalogBrowseWindow(query url.Values) (start, limit int) {
	if raw := firstQueryValue(query, "StartIndex"); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil && value >= 0 {
			start = value
		}
	}
	if raw := firstQueryValue(query, "Limit"); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil && value > 0 {
			limit = value
		}
	}
	return start, limit
}

// catalogBrowseRequest builds the identity a round must match. query must be the
// client's original semantic query: a locally answered user-state predicate
// (IsPlayed/IsUnplayed/...) is part of the listing identity, even though the
// candidate scan strips it from the query sent upstream. servers names the
// servers the frozen members were read from; an empty list means every server
// this request may use.
func (a *App) catalogBrowseRequest(reqCtx *RequestContext, path string, query url.Values, servers []string) catalogBrowseRequest {
	if len(servers) == 0 {
		servers = a.browsePolicyServers(reqCtx)
	}
	return catalogBrowseRequest{
		Owner:           browseOwnerDigest(reqCtx),
		ImplicitSession: browseImplicitSession(reqCtx),
		Query:           browseQueryDigest(path, query),
		Policy:          a.browsePolicyDigest(reqCtx),
		View:            a.browseContentViewDigest(servers),
		Alias:           a.browseAliasFamilyDigest,
		// A method value on a nil store is valid; AliasGeneration reports 0.
		AliasGeneration:   a.IDStore.AliasGeneration,
		AliasChangedSince: a.IDStore.AliasFamiliesChangedSince,
		FamiliesDistinct:  a.browseFamiliesDistinct,
	}
}

// browseContainerViewServers lists authorized copies of the selected container.
// An offline copy remains part of the round's content view.
func (a *App) browseContainerViewServers(reqCtx *RequestContext, virtualID string) []string {
	var servers []string
	seen := map[string]bool{}
	for _, copy := range a.IDStore.PhysicalInstances(virtualID) {
		if !seen[copy.ServerID] && a.canUseAggregatedServer(reqCtx, copy.ServerID) {
			seen[copy.ServerID] = true
			servers = append(servers, copy.ServerID)
		}
	}
	sort.Strings(servers)
	return servers
}

// browseContentViewDigest covers the content view a round was frozen under: for
// every server it reads, which upstream account (clientUserID) answered.
//
// The temporary online flag is deliberately excluded — a server that drops
// offline and returns as the same account keeps its rounds — while replacing
// the upstream account (a re-login as a different user) changes the digest and
// invalidates every round collected under the old account immediately. This is
// a recorded-and-recomputed fact, not a fixed TTL.
func (a *App) browseContentViewDigest(serverIDs []string) string {
	pairs := make([]string, 0, len(serverIDs))
	seen := make(map[string]bool, len(serverIDs))
	for _, serverID := range serverIDs {
		if serverID == "" || seen[serverID] {
			continue
		}
		seen[serverID] = true
		view := ""
		if client := a.Upstream.ClientByID(serverID); client != nil {
			view = seriesIdentityViewDigest(a, client)
		}
		pairs = append(pairs, serverID+"\x00"+view)
	}
	sort.Strings(pairs)
	sum := sha256.Sum256([]byte(strings.Join(pairs, "\n")))
	return hex.EncodeToString(sum[:16])
}

// freezeBrowseItems removes the upstream account's personal state from a frozen
// item while keeping an empty UserData placeholder. Deleting the key would make
// the privacy overlay skip the item entirely (it only rebuilds an existing
// block), which returns no personal state at all; an empty block is rebuilt from
// this user's local record on every page. Admins pass through and keep the
// upstream block, exactly as they do without rounds.
func freezeBrowseItems(items []map[string]any, strip bool) []map[string]any {
	if !strip {
		return items
	}
	for _, item := range items {
		item["UserData"] = map[string]any{}
	}
	return items
}

// writeCatalogBrowsePage annotates one frozen page. TotalRecordCount is the
// frozen member count: exact for a complete round, a lower bound for a partial
// one, never the upstream database total.
func writeCatalogBrowsePage(w http.ResponseWriter, view catalogBrowseView) map[string]any {
	payload := map[string]any{
		"Items":              toAnySlice(view.Items),
		"TotalRecordCount":   view.Total,
		"StartIndex":         view.StartIndex,
		"EioBrowseId":        view.ID,
		"EioBrowseExpiresAt": view.ExpiresAt.UTC().Format(time.RFC3339),
	}
	w.Header().Set(catalogBrowseHeaderID, view.ID)
	w.Header().Set(catalogBrowseHeaderUntil, view.ExpiresAt.UTC().Format(time.RFC3339))
	if view.Incomplete {
		markIncompleteResults(w, payload)
	}
	return payload
}

// incompleteResultsMarked reports whether a collector already marked its own
// response partial. The marker lives on the response because the parental
// filter reports it out of band, and a frozen round has to carry it into every
// later page instead of turning a lower bound into an exact total.
func incompleteResultsMarked(w http.ResponseWriter) bool {
	return w.Header().Get("X-EIO-Results-Incomplete") == "true"
}

// writeCatalogBrowseBusy refuses a first page whose build could not be started
// or joined within the bounded wait. Unlike the round-protocol 409s this is a
// temporary capacity condition: the client should retry the same first-page
// request, and the retry may well merge into the build that was still running
// (review C-03).
//
// reason names the internal stage (slot-refused, follower-failed,
// build-changed) and is logged, throttled per reason, so a busy refusal can be
// told apart in production logs.
func (a *App) writeCatalogBrowseBusy(w http.ResponseWriter, reason string) {
	if a.Logger != nil && a.noticeThrottle.allow("catalog-browse-busy:"+reason) {
		a.Logger.Warnf("catalog-browse-busy: reason=%s; the client will retry", reason)
	}
	w.Header().Set("Retry-After", "1")
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"kind":            "catalog-browse-busy",
		"reason":          reason,
		"message":         "列表正在建立中，请稍后重试",
		"retryable":       true,
		"restartRequired": false,
	})
}

// writeCatalogBrowseError reports a round that can no longer be served. The
// client must refresh; it must not silently continue with a freshly scanned
// page, which would move entries under the reader mid-list.
func writeCatalogBrowseError(w http.ResponseWriter, status catalogBrowseStatus) {
	kind := "catalog-browse-expired"
	message := "当前列表轮次已失效，请刷新后继续"
	switch status {
	case catalogBrowseChanged:
		kind = "catalog-browse-changed"
		message = "列表权限或可见范围已变化，请刷新后继续"
	case catalogBrowseMismatch:
		kind = "catalog-browse-mismatch"
		message = "浏览轮次与当前查询不匹配，请刷新后继续"
	case catalogBrowseRequired:
		kind = "catalog-browse-required"
		message = "请从列表第一页开始浏览"
	case catalogBrowseExpired:
	}
	writeJSON(w, http.StatusConflict, map[string]any{
		"kind":            kind,
		"message":         message,
		"retryable":       false,
		"restartRequired": true,
	})
}

// catalogBrowseErrorKind exposes the wire kind for tests and logs.
func catalogBrowseErrorKind(status catalogBrowseStatus) string {
	switch status {
	case catalogBrowseChanged:
		return "catalog-browse-changed"
	case catalogBrowseMismatch:
		return "catalog-browse-mismatch"
	case catalogBrowseRequired:
		return "catalog-browse-required"
	default:
		return "catalog-browse-expired"
	}
}
