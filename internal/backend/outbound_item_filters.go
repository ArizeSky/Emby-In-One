package backend

import (
	"net/http"
	"net/url"
	"strings"
)

func itemFilterKey(key string) bool {
	switch strings.ToLower(key) {
	case "ancestorids", "albumids", "excludeitemids", "listitemids", "seriesid", "seasonid", "adjacentto", "startitemid":
		return true
	}
	return false
}

func requestFilterKey(key string) bool {
	return itemFilterKey(key) || isTaxonomyFilterQueryKey(key)
}

func fallbackFilterKey(key string) bool {
	return requestFilterKey(key) || isBatchIDQueryKey(key)
}

// translateItemFilters leaves taxonomy filters to the catalog scan, which
// treats an unknown taxonomy ID as an incomplete result.
func translateItemFilters(query url.Values, server string, store *IDStore) bool {
	return translateFilters(query, server, store, itemFilterKey)
}

// translateRequestFilters serves handlers that send the client query without
// that scan.
func translateRequestFilters(query url.Values, server string, store *IDStore) bool {
	return translateFilters(query, server, store, requestFilterKey)
}

// Query belongs to one candidate server. A positive filter with no surviving
// IDs proves an empty intersection. Only an exclusion may disappear entirely.
func translateFilters(query url.Values, server string, store *IDStore, match func(string) bool) bool {
	for key, values := range query {
		if !match(key) {
			continue
		}
		translated, provided := translateItemValues(values, server, store)
		if !provided {
			continue
		}
		if len(translated) == 0 {
			if !strings.EqualFold(key, "ExcludeItemIds") {
				return false
			}
			delete(query, key)
		} else {
			query[key] = translated
		}
	}
	return true
}

func translateItemValues(values []string, server string, store *IDStore) ([]string, bool) {
	var out []string
	provided := false
	for _, value := range values {
		value, _ = rewriteWireList(value, func(id string) (string, bool) {
			provided = true
			return wireID(store, server, id)
		})
		if strings.Trim(value, ",| ") != "" {
			out = append(out, value)
		}
	}
	return out, provided
}

// offlineFilterOwners counts the unavailable servers that could still
// contribute rows. A server that owns none of a positive filter's IDs has
// provably nothing to add, so its outage does not make the result partial.
// Without a filter every authorized unavailable server counts. Only a new round
// may use this: a frozen one keeps serving its stored result through an outage.
func (a *App) offlineFilterOwners(req *RequestContext, query url.Values, match func(string) bool) int {
	online := map[string]bool{}
	for _, client := range a.allowedClients(req) {
		online[client.ID] = true
	}
	missing := 0
	for _, server := range a.browsePolicyServers(req) {
		if !online[server] && translateFilters(cloneValues(query), server, a.IDStore, match) {
			missing++
		}
	}
	return missing
}

// filterResultPartial reports whether an ID filter names media on a server that
// is currently unavailable. Unfiltered requests keep their own rules.
func (a *App) filterResultPartial(req *RequestContext, query url.Values, match func(string) bool) bool {
	for key := range query {
		if match(key) && !strings.EqualFold(key, "ExcludeItemIds") && strings.TrimSpace(query.Get(key)) != "" {
			return a.offlineFilterOwners(req, query, match) > 0
		}
	}
	return false
}

// An empty list answers a read. It must not report a write as successful.
func (a *App) writeUnmatchedFallbackFilter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found on the selected upstream"})
		return
	}
	payload := map[string]any{"Items": []any{}, "TotalRecordCount": 0}
	if a.filterResultPartial(requestContextFrom(r.Context()), r.URL.Query(), fallbackFilterKey) {
		markIncompleteResults(w, payload)
	}
	writeJSON(w, http.StatusOK, payload)
}
