package backend

import "strings"

// simpleIDFields lists the response fields this proxy rewrites to virtual IDs.
// Every entry must be a field clients actually echo back in a route path or
// query string: each rewritten value mints a persistent id_mappings row, so a
// field no route ever consumes grows the store without bound (one row per
// item for PresentationUniqueKey/RemoteId-style metadata keys alone).
// Internal-only and provider-side identifiers (InternalId, BaseItemId,
// CollectionItemId, LibraryItemId, StreamId, RemoteId, PresentationUniqueKey)
// are deliberately absent: no route in this proxy or client resolves them.
var simpleIDFields = map[string]struct{}{
	"Id":                   {},
	"ItemId":               {},
	"ParentId":             {},
	"SeriesId":             {},
	"SeasonId":             {},
	"MediaSourceId":        {},
	"PlaylistItemId":       {},
	"DisplayPreferencesId": {},
	"ParentLogoItemId":     {},
	"ParentBackdropItemId": {},
	"ParentThumbItemId":    {},
	"ChannelId":            {},
	"AlbumId":              {},
	"ArtistId":             {},
	"PlaylistId":           {},
	"CollectionId":         {},
	"BoxSetId":             {},
	"ThemeSongId":          {},
	"ThemeVideoId":         {},
	"TopParentId":          {},
	"LiveStreamId":         {},
}

// rewriteResponseIDs rewrites one response's IDs. It is the batching boundary for
// the mappings the response mints: every new mapping goes into one transaction
// that commits before this returns, i.e. before the caller can send the response
// the IDs appear in. Durability is still synchronous — only the number of
// commits drops, from one per new ID to one per response.
func rewriteResponseIDs(value any, serverID string, idStore *IDStore, proxyServerID, proxyUserID string) any {
	batch := idStore.beginWriteBatch()
	defer batch.commit()
	return rewriteResponseIDsInto(value, serverID, idStore, proxyServerID, proxyUserID, batch)
}

// rewriteResponseIDsInto rewrites value and records new mappings in batch, so a
// caller that rewrites several payloads for one response (a merged list, a page)
// commits all of them together.
func rewriteResponseIDsInto(value any, serverID string, idStore *IDStore, proxyServerID, proxyUserID string, batch *idWriteBatch) any {
	switch typed := value.(type) {
	case []any:
		for i := range typed {
			typed[i] = rewriteResponseIDsInto(typed[i], serverID, idStore, proxyServerID, proxyUserID, batch)
		}
		return typed
	case map[string]any:
		registerResponseRelations(typed, serverID, idStore, batch)
		restoreSourceIDs := virtualizeSourceIDs(typed, serverID, idStore, batch)
		itemID, _ := typed["Id"].(string) // the loop below replaces it
		for key, raw := range typed {
			switch key {
			case "ServerId":
				if _, ok := raw.(string); ok {
					typed[key] = proxyServerID
				}
				continue
			case "UserId":
				if text, ok := raw.(string); ok {
					if proxyUserID != "" {
						typed[key] = proxyUserID
					} else if text != "" {
						typed[key] = batch.GetOrCreateVirtualID(text, serverID)
					}
				}
				continue
			case "SessionId", "PlaySessionId":
				if text, ok := raw.(string); ok && text != "" {
					// Sessions are the only identity class a client drops after one use,
					// so they carry a life cycle instead of a permanent row each.
					typed[key] = batch.GetOrCreateSessionVirtualID(text, serverID)
				}
				continue
			case "ImageTags", "BackdropImageTags", "ParentBackdropImageTags", "ImageBlurHashes":
				continue
			case "UserData":
				if block, ok := raw.(map[string]any); ok {
					if itemID, ok := block["ItemId"].(string); ok && itemID != "" {
						block["ItemId"] = batch.GetOrCreateVirtualID(itemID, serverID)
					}
				}
				// The UserData block carries a single ID field (ItemId); recursing into it would
				// rewrite the virtual ID we just minted a second time (Node reference does the same).
				continue
			}

			if key == "MediaSourceId" {
				if text, ok := raw.(string); ok && text != "" && text != "0" {
					typed[key] = idStore.virtualSourceID(text, "", serverID, batch)
				}
				continue
			}

			if _, ok := simpleIDFields[key]; ok {
				if text, ok := raw.(string); ok && text != "" && text != "0" {
					typed[key] = batch.GetOrCreateVirtualID(text, serverID)
				}
				continue
			}

			if key == "Trickplay" {
				if block, ok := raw.(map[string]any); ok {
					rewritten := map[string]any{}
					for oldKey, blockValue := range block {
						rewritten[idStore.virtualSourceID(oldKey, itemID, serverID, batch)] = blockValue
					}
					typed[key] = rewritten
				}
				continue
			}

			typed[key] = rewriteResponseIDsInto(raw, serverID, idStore, proxyServerID, proxyUserID, batch)
		}
		restoreSourceIDs()
		return typed
	default:
		return value
	}
}

func rewriteIDQueryValues(values map[string][]string, idStore *IDStore) (map[string][]string, string, bool) {
	if values == nil {
		return map[string][]string{}, "", false
	}
	out := map[string][]string{}
	serverID := ""
	serverDetected := false
	for key, rawValues := range values {
		cloned := append([]string(nil), rawValues...)
		for i, raw := range cloned {
			if _, ok := simpleIDFields[key]; ok || key == "PlaySessionId" || key == "SessionId" || strings.EqualFold(key, "MediaSourceId") {
				if resolved := idStore.ResolveVirtualID(raw); resolved != nil {
					cloned[i] = resolved.OriginalID
					if !serverDetected {
						serverID = resolved.ServerID
						serverDetected = true
					}
				}
			}
		}
		out[key] = cloned
	}
	return out, serverID, serverDetected
}
