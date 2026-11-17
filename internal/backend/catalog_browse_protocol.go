package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
	keys := make([]string, 0, len(query))
	for key := range query {
		switch {
		case strings.EqualFold(key, catalogBrowseParam),
			strings.EqualFold(key, "StartIndex"),
			strings.EqualFold(key, "Limit"):
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteString(path)
	for _, key := range keys {
		values := append([]string(nil), query[key]...)
		sort.Strings(values)
		for _, value := range values {
			sb.WriteByte('\n')
			sb.WriteString(strings.ToLower(key))
			sb.WriteByte('=')
			sb.WriteString(value)
		}
	}
	sum := sha256.Sum256([]byte(sb.String()))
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

// browsePolicyDigest covers everything that decides which members may be shown.
// Upstream online state is deliberately not part of it: a server that is
// briefly offline must not invalidate a round that was built while it was
// readable.
func (a *App) browsePolicyDigest(reqCtx *RequestContext) string {
	var sb strings.Builder
	cfg := a.ConfigStore.Snapshot()
	servers := make([]string, 0, len(cfg.Upstream))
	for _, upstream := range cfg.Upstream {
		if a.canUseAggregatedServer(reqCtx, upstream.ID) {
			servers = append(servers, upstream.ID)
		}
	}
	sort.Strings(servers)
	sb.WriteString(strings.Join(servers, ","))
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

// catalogBrowseWindow reads the requested page window. A missing limit keeps
// the existing "everything from the offset" behaviour of paginateItems.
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

// catalogBrowseRequest builds the identity a round must match.
func (a *App) catalogBrowseRequest(reqCtx *RequestContext, path string, query url.Values) catalogBrowseRequest {
	return catalogBrowseRequest{
		Owner:  browseOwnerDigest(reqCtx),
		Query:  browseQueryDigest(path, query),
		Policy: a.browsePolicyDigest(reqCtx),
	}
}

// stripBrowsePersonalState removes the upstream account's personal fields from a
// frozen item. A round is shared by the whole request and reused across pages,
// so it must never carry one user's UserData; the overlay re-applies the
// requesting user's state on every page.
func stripBrowsePersonalState(items []map[string]any) []map[string]any {
	for _, item := range items {
		delete(item, "UserData")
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

// serveCatalogBrowsePage is the shared handler tail for a frozen page: it
// writes the annotated page and reports whether the caller should keep the
// response.
func (a *App) serveCatalogBrowsePage(w http.ResponseWriter, r *http.Request, view catalogBrowseView) {
	payload := writeCatalogBrowsePage(w, view)
	if !a.strictSanitizedUserDataItems(w, r, view.Items) {
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// browseUnavailableReason formats a diagnostic reason without leaking ids.
func browseUnavailableReason(status catalogBrowseStatus) string {
	return fmt.Sprintf("browse-round:%s", catalogBrowseErrorKind(status))
}
