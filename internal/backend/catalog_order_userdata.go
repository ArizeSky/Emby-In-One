package backend

import (
	"net/http"
	"net/url"
)

// catalogUserSortState is the local user state the user-state sort keys read
// for a regular proxy user. A missing record is the zero value: not favorite,
// not played, never played.
type catalogUserSortState struct {
	favorite   bool
	played     bool
	lastPlayed int64
}

// catalogHasUserStateSort reports whether the requested order contains a key
// that only the viewer's own record can answer.
func catalogHasUserStateSort(query url.Values) bool {
	fields, err := catalogSortFields(query)
	if err != nil {
		return false
	}
	for _, field := range fields {
		switch field.name {
		case "isfavoriteorliked", "dateplayed", "playcount":
			return true
		}
	}
	return false
}

// prepareUpstreamCatalogUserStateSort keeps the shared upstream account's user
// state out of the scan order: an upstream sorted by it would choose a truncated
// prefix from someone else's favorites, plays and dates. The candidate scan then
// uses a neutral deterministic order and the final order is computed locally.
func prepareUpstreamCatalogUserStateSort(query url.Values) {
	if !catalogHasUserStateSort(query) {
		return
	}
	setQueryValue(query, "SortBy", "SortName")
	setQueryValue(query, "SortOrder", "Ascending")
}

// sortCatalogItemsForRequest sorts a request's candidate set. A regular user's
// user-state keys are answered from the local record, never from the shared
// upstream account's UserData; an administrator keeps the UserData they see.
func (a *App) sortCatalogItemsForRequest(r *http.Request, items []map[string]any, query url.Values) error {
	return a.sortCatalogItemsWithServer(r, items, query, "")
}

// sortCatalogItemsWithServer is sortCatalogItemsForRequest for items that still
// carry physical upstream IDs from one server (the single-library Latest path).
func (a *App) sortCatalogItemsWithServer(r *http.Request, items []map[string]any, query url.Values, physicalServerID string) error {
	if !isRegularProxyUser(r) || !catalogHasUserStateSort(query) {
		return sortCatalogItems(items, query)
	}
	entries, err := a.localCatalogSortEntries(r, items, physicalServerID)
	if err != nil {
		return err
	}
	if err := sortCatalogEntries(entries, query); err != nil {
		return err
	}
	for i := range entries {
		items[i] = entries[i].item
	}
	return nil
}

// localCatalogSortEntries loads the requesting user's local state for every item
// in one batch and attaches it to the sort entries. Items already rewritten to
// virtual IDs are resolved through their alias family; items still carrying a
// physical ID from physicalServerID are resolved through the existing mapping
// without minting new virtual IDs.
func (a *App) localCatalogSortEntries(r *http.Request, items []map[string]any, physicalServerID string) ([]catalogSortEntry, error) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return nil, &localWatchReadError{}
	}
	userID := reqCtx.ProxyUser.UserID
	identities := make([]privacyItem, len(items))
	ids := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		id := itemID(item)
		virtualID := id
		var aliases []string
		if physicalServerID != "" {
			virtualID = ""
			if a.IDStore != nil {
				if mapped := a.IDStore.existingVirtualID(id, physicalServerID); mapped != "" {
					virtualID = mapped
				} else if a.IDStore.ResolveVirtualID(id) != nil {
					virtualID = id
				}
			}
		}
		if virtualID != "" {
			aliases = a.privacyAliases(virtualID)
		}
		identity := privacyItem{virtualID: virtualID, aliases: aliases}
		identities[i] = identity
		for _, recordID := range identity.recordIDs() {
			if recordID == "" || seen[recordID] {
				continue
			}
			seen[recordID] = true
			ids = append(ids, recordID)
		}
	}
	batch, err := a.readLocalUserStateBatch(userID, ids)
	if err != nil {
		return nil, &localWatchReadError{cause: err}
	}
	entries := make([]catalogSortEntry, len(items))
	for i, item := range items {
		var state catalogUserSortState
		if record := batch.record(identities[i]); record != nil {
			state = catalogUserSortState{favorite: record.IsFavorite, played: record.Played, lastPlayed: record.LastPlayed}
		}
		entries[i] = catalogSortEntry{item: item, state: state, local: true}
	}
	return entries, nil
}

// writeCatalogSortFailure answers a sort failure, keeping a local state read
// failure a 502 instead of a 400 sort error.
func (a *App) writeCatalogSortFailure(w http.ResponseWriter, err error) {
	if _, ok := asLocalWatchReadError(err); ok {
		a.writeLocalWatchReadError(w, err)
		return
	}
	writeCatalogSortError(w, err)
}

// localCatalogSortEntriesFromStates builds the sort entries for the local
// listing paths that already loaded the user's state while filtering.
func localCatalogSortEntriesFromStates(items []map[string]any, states map[string]catalogUserSortState) []catalogSortEntry {
	entries := make([]catalogSortEntry, len(items))
	for i, item := range items {
		entries[i] = catalogSortEntry{item: item, state: states[itemID(item)], local: true}
	}
	return entries
}

// sortCatalogItemsWithStates sorts items whose local user state is already
// loaded. It is used by the local listing sort and its tests.
func sortCatalogItemsWithStates(items []map[string]any, query url.Values, states map[string]catalogUserSortState) error {
	entries := localCatalogSortEntriesFromStates(items, states)
	if err := sortCatalogEntries(entries, query); err != nil {
		return err
	}
	for i := range entries {
		items[i] = entries[i].item
	}
	return nil
}
