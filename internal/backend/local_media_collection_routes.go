package backend

// Administrator-managed shared collections (execution package H).
//
// A collection is a local container all authenticated accounts may read, but only
// an administrator may create, modify or delete. Its members are deduplicated by
// verified alias family, and every read filters the members through the reading
// user's own grants and parental policy, so the shared title never discloses an
// item a given account may not see. Collection reads travel the ordinary local
// container path (/Items?ParentId={id}); this file only wires the admin
// mutations and the explicit 501 capability stubs.

import (
	"net/http"
	"strings"
)

// registerLocalMediaCollectionRoutes wires the official CollectionService
// surface. Reads intentionally have no /Collections/{id}/Items listing: clients
// browse a collection as a local container through /Items?ParentId={id}.
func (a *App) registerLocalMediaCollectionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /Collections", a.withContext(a.requireAdmin(a.handleLocalCollectionCreate)))
	// Reads are also wired for the collection-scoped URLs some clients probe: a
	// local container ID must be answered locally rather than fall through to the
	// pass-through proxy and reach an upstream as an unknown container.
	mux.HandleFunc("GET /Collections/{id}", a.withContext(a.requireAuth(a.handleLocalCollectionDetail)))
	mux.HandleFunc("GET /Collections/{id}/Items", a.withContext(a.requireAuth(a.handleLocalCollectionItems)))
	mux.HandleFunc("DELETE /Collections/{id}", a.withContext(a.requireAdmin(a.handleLocalCollectionDelete)))
	mux.HandleFunc("POST /Collections/{id}/Items", a.withContext(a.requireAdmin(a.handleLocalCollectionAddItems)))
	mux.HandleFunc("DELETE /Collections/{id}/Items", a.withContext(a.requireAdmin(a.handleLocalCollectionRemoveItems)))
	// The post-delete alias some clients use for a body-free DELETE.
	mux.HandleFunc("POST /Collections/{id}/Items/Delete", a.withContext(a.requireAdmin(a.handleLocalCollectionRemoveItems)))
	// Provider-derived collection views need real provider metadata this proxy
	// does not own; an explicit 501 is the documented first-version answer
	// instead of inventing an empty list or proxying the admin's upstream account.
	mux.HandleFunc("GET /Collections/{id}/Missing", a.withContext(a.requireAuth(a.handleLocalCollectionProviderUnsupported)))
	mux.HandleFunc("GET /Collections/{id}/ProviderItems", a.withContext(a.requireAuth(a.handleLocalCollectionProviderUnsupported)))
}

// localCollectionSnapshotForRequest reads a shared collection snapshot; the
// caller has already been authenticated, and every authenticated account may
// read a collection. It writes the error response itself.
func (a *App) localCollectionSnapshotForRequest(w http.ResponseWriter, listID string) (*localMediaListSnapshot, bool) {
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return nil, false
	}
	snapshot, err := a.LocalMediaLists.Get(listID)
	if err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return nil, false
	}
	if snapshot.List.Kind != localMediaListKindCollection {
		a.writeRouteAccessError(w, http.StatusNotFound)
		return nil, false
	}
	return snapshot, true
}

func (a *App) handleLocalCollectionCreate(w http.ResponseWriter, r *http.Request) {
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return
	}
	query := r.URL.Query()
	rawIDs := localMediaListQueryIDs(query, "Ids", "ids")
	validated, status, message := a.validateLocalListMemberIDs(r, rawIDs)
	if status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	members := a.dedupeLocalCollectionMembers(nil, validated)
	list, err := a.LocalMediaLists.Create(localMediaListKindCollection, "",
		firstQueryValue(query, "Name", "name"), "", members)
	if err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Id":             list.ID,
		"Name":           list.Name,
		"ItemAddedCount": len(members),
	})
}

func (a *App) handleLocalCollectionDetail(w http.ResponseWriter, r *http.Request) {
	container, ok := a.localContainerKindForRoute(w, r.PathValue("id"), localMediaListKindCollection)
	if !ok {
		return
	}
	a.serveLocalMediaContainerDetail(w, r, container)
}

func (a *App) handleLocalCollectionItems(w http.ResponseWriter, r *http.Request) {
	container, ok := a.localContainerKindForRoute(w, r.PathValue("id"), localMediaListKindCollection)
	if !ok {
		return
	}
	query := cloneValues(r.URL.Query())
	roundID := takeCatalogBrowseID(query)
	start, limit := catalogBrowseWindow(query)
	a.serveLocalMediaContainerItems(w, r, container, "/Collections/"+container.ID+"/Items", query, roundID, start, limit)
}

func (a *App) handleLocalCollectionAddItems(w http.ResponseWriter, r *http.Request) {
	finishRebuildOperation := a.IDStore.beginRebuildOperation()
	defer finishRebuildOperation()
	snapshot, ok := a.localCollectionSnapshotForRequest(w, r.PathValue("id"))
	if !ok {
		return
	}
	rawIDs := localMediaListQueryIDs(r.URL.Query(), "Ids", "ids")
	if len(rawIDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Ids is required"})
		return
	}
	validated, status, message := a.validateLocalListMemberIDs(r, rawIDs)
	if status != 0 {
		writeJSON(w, status, map[string]any{"message": message})
		return
	}
	members := a.dedupeLocalCollectionMembers(snapshot.Entries, validated)
	if _, err := a.LocalMediaLists.AddEntries(snapshot.List.ID, localMediaListKindCollection,
		"", snapshot.List.Revision, members); err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleLocalCollectionRemoveItems(w http.ResponseWriter, r *http.Request) {
	snapshot, ok := a.localCollectionSnapshotForRequest(w, r.PathValue("id"))
	if !ok {
		return
	}
	requested := localMediaListQueryIDs(r.URL.Query(), "Ids", "ids")
	if len(requested) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Ids is required"})
		return
	}
	entryIDs := a.localCollectionEntryIDsForItems(snapshot, requested)
	if len(entryIDs) == 0 {
		// Removing an item that is not a member is the same end state: idempotent
		// success rather than a revision bump for a no-op.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if _, err := a.LocalMediaLists.RemoveEntries(snapshot.List.ID, localMediaListKindCollection,
		"", snapshot.List.Revision, entryIDs); err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// localCollectionEntryIDsForItems resolves requested item IDs to the collection
// occurrences that represent them. A member that arrived under another verified
// alias is removed as well, because the collection deduplicated the family when
// it was created.
func (a *App) localCollectionEntryIDsForItems(snapshot *localMediaListSnapshot, itemIDs []string) []string {
	if snapshot == nil {
		return nil
	}
	families := make(map[string]bool, len(itemIDs))
	exact := make(map[string]bool, len(itemIDs))
	for _, raw := range itemIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		exact[id] = true
		if family := a.localListAliasFamilyKey(id); family != "" {
			families[family] = true
		}
	}
	matched := make([]string, 0, len(snapshot.Entries))
	seen := make(map[string]bool, len(snapshot.Entries))
	for _, entry := range snapshot.Entries {
		if seen[entry.ID] {
			continue
		}
		remove := exact[entry.ItemVirtualID]
		if !remove && len(families) > 0 {
			if family := a.localListAliasFamilyKey(entry.ItemVirtualID); family != "" {
				remove = families[family]
			}
		}
		if !remove {
			continue
		}
		seen[entry.ID] = true
		matched = append(matched, entry.ID)
	}
	return matched
}

func (a *App) handleLocalCollectionDelete(w http.ResponseWriter, r *http.Request) {
	if a.LocalMediaLists == nil {
		writeLocalMediaListsUnavailable(w)
		return
	}
	if err := a.LocalMediaLists.Delete(r.PathValue("id"), localMediaListKindCollection, ""); err != nil {
		a.writeLocalMediaListStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleLocalCollectionProviderUnsupported(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotImplemented, map[string]any{
		"kind":    "collections-provider-items-unsupported",
		"message": "Collection provider items are not available from this proxy",
	})
}
