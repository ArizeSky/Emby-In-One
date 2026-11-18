// episode_library_ancestry.go owns the one bounded upstream read that proves which
// home library a physical series really belongs to. The standard episode DTO
// carries no LibraryId, so an inventory that never resolves the ancestor chain
// cannot tell whether a series lives in a library a user has hidden; that
// ambiguity is stored as unverified and is never guessed away (design 6.1).
package backend

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// episodeLibraryAncestryTimeout bounds the single ancestor read. It is
	// deliberately short: the read decorates a scan that already succeeded, so a
	// slow upstream may only cost the attribution, never the publish.
	episodeLibraryAncestryTimeout = 3 * time.Second
	// episodeLibraryRootType is the item type Emby gives a home library root. Only
	// such an ancestor proves the library; a plain Folder in between proves
	// nothing about which library the series belongs to.
	episodeLibraryRootType = "CollectionFolder"
)

// resolveSeriesLibraryAncestry reads the ancestor chain of one physical series
// through the existing upstream client and returns the library-root IDs it
// proves. verified is false whenever the chain could not be read or held no
// library root: the caller must store "unknown attribution", never "belongs to
// no hidden library" (design 6.1).
//
// The read is bounded on purpose: one request under UpstreamClient.RequestJSON,
// no retry, wrapped in min(configured global timeout, episodeLibraryAncestryTimeout).
// A caller without a request context (the request-owned scan publishes on the
// response goroutine) still gets the timeout bound, so it cannot hang on a silent
// upstream.
func (a *App) resolveSeriesLibraryAncestry(ctx context.Context, client *UpstreamClient, seriesOriginalID string) ([]string, bool) {
	seriesOriginalID = strings.TrimSpace(seriesOriginalID)
	if a == nil || client == nil || seriesOriginalID == "" || !client.IsOnline() {
		return nil, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := a.episodeInventoryRefreshTimeout()
	if timeout <= 0 || timeout > episodeLibraryAncestryTimeout {
		timeout = episodeLibraryAncestryTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	query := url.Values{}
	if userID := client.clientUserID(); userID != "" {
		setQueryValue(query, "UserId", userID)
	}
	payload, err := client.RequestJSON(callCtx, nil, a.Identity, http.MethodGet,
		"/Items/"+url.PathEscape(seriesOriginalID)+"/Ancestors", query, nil)
	if err != nil {
		return nil, false
	}
	ids := episodeLibraryIDsFromAncestors(payload)
	if len(ids) == 0 {
		return nil, false
	}
	return ids, true
}

// episodeLibraryIDsFromAncestors keeps only the library roots of one ancestor
// chain. The response may be a bare array (Emby's /Items/{id}/Ancestors) or an
// envelope, and both shapes go through the same item reader.
func episodeLibraryIDsFromAncestors(payload any) []string {
	items := asItems(payload)
	if len(items) == 0 {
		return nil
	}
	ids := make([]string, 0, 1)
	seen := map[string]struct{}{}
	for _, item := range items {
		if !strings.EqualFold(strings.TrimSpace(itemText(item, "Type")), episodeLibraryRootType) {
			continue
		}
		id := strings.TrimSpace(itemText(item, "Id"))
		if id == "" || len(id) > episodeInventoryMaxLibraryIDLen {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
		if len(ids) >= episodeInventoryMaxLibraries {
			break
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return ids
}
