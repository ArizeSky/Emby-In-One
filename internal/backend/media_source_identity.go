package backend

import "strings"

// Some upstreams (Jellyfin and servers modelled on it) give a media source the
// ID of its item. Virtualized as a plain ID, such a source gets the virtual ID
// of the merged item, which resolves to the item's preferred copy: selecting
// that version then asked another server for a source it never issued. These
// sources get a mapping of their own, stored under the marked original ID.
// ResolveVirtualID removes the marker, so it never leaves the ID store.
const ownSourceMarker = "eio-source|"

func unmarkedSourceID(originalID string) string {
	return strings.TrimPrefix(originalID, ownSourceMarker)
}

// virtualSourceID returns the client-facing ID of one media source. itemID is
// the upstream ID of the item that lists it, or empty when unknown. Every place
// that publishes a source ID must use it, so that lists, details and
// PlaybackInfo name one version identically.
func (s *IDStore) virtualSourceID(sourceID, itemID, serverID string, batch *idWriteBatch) string {
	if sourceID == "" {
		return ""
	}
	if s.sourceNeedsOwnID(sourceID, itemID, serverID) {
		return s.getOrCreateVirtualID(ownSourceMarker+sourceID, serverID, idKindResource, batch)
	}
	return s.getOrCreateVirtualID(sourceID, serverID, idKindResource, batch)
}

func (s *IDStore) sourceNeedsOwnID(sourceID, itemID, serverID string) bool {
	if sourceID == itemID {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.originalToVirtual[compositeKey(ownSourceMarker+sourceID, serverID)] != "" {
		return true
	}
	// The ID of another item, merged under a different preferred copy.
	entry := s.virtualToOriginal[s.originalToVirtual[compositeKey(sourceID, serverID)]]
	return entry != nil && (entry.OriginalID != sourceID || s.serverIDLocked(entry.server) != serverID)
}

// virtualizeSourceIDs replaces the source IDs of one item before the generic
// rewrite runs, and returns a function that puts them back afterwards: the
// generic rewrite treats every "Id" as an item ID.
func virtualizeSourceIDs(item map[string]any, serverID string, store *IDStore, batch *idWriteBatch) func() {
	sources := asItems(map[string]any{"Items": item["MediaSources"]})
	if len(sources) == 0 {
		return func() {}
	}
	itemID, _ := item["Id"].(string)
	ids := make([]string, len(sources))
	for index, source := range sources {
		if id, _ := source["Id"].(string); id != "" && id != "0" {
			ids[index] = store.virtualSourceID(id, itemID, serverID, batch)
		}
	}
	return func() {
		for index, source := range sources {
			if ids[index] != "" {
				source["Id"] = ids[index]
			}
		}
	}
}
