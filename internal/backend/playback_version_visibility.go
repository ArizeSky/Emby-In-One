package backend

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// A source ID can be reused by the same upstream under different items.
func versionKey(item, source string) string {
	return strconv.Itoa(len(item)) + ":" + item + source
}

func (s *IDStore) registerVersion(server, item string, version mediaSourceVersion, batch *idWriteBatch) {
	s.registerResourceParent("source", server, version.sourceID, item, batch)
	if item == "" || version.sourceID == "" || version.itemID == "" {
		return
	}
	// Persist even a main-item declaration when it overrides the ID prefix.
	inferred := mediaSourceVersion{sourceID: version.sourceID}
	if version.itemID != item || inferred.otherItem(item) != "" {
		s.registerResourceParent("source-version", server, versionKey(item, version.sourceID), version.itemID, batch)
	}
}

// Manifest children have no source query of their own. Retain the same
// selection so a later rating change also applies to their resource handles.
type streamVersionSelection struct {
	source, session string
}

func versionSelection(q url.Values) streamVersionSelection {
	return streamVersionSelection{source: queryValue(q, "MediaSourceId"), session: queryValue(q, "PlaySessionId")}
}

// Native clients can retain a source ID after the user's rating policy changes.
func (a *App) allowStreamVersion(w http.ResponseWriter, r *http.Request, client *UpstreamClient, item string, selection streamVersionSelection, rest string) bool {
	if !a.parentalSessionFor(r).restricted() {
		return true
	}
	var sources []string
	if id := selection.source; id != "" {
		sources = append(sources, id)
	}
	if session := selection.session; session != "" {
		registered := a.IDStore.resourceParentIDs("session-source", client.ID, session)
		if selection.source == "" || !slices.Contains(registered, selection.source) {
			sources = append(sources, registered...)
		}
	}
	if head, tail, ok := strings.Cut(rest, "/"); ok {
		kind, _, _ := strings.Cut(tail, "/")
		if strings.EqualFold(kind, "Subtitles") || strings.EqualFold(kind, "Attachments") {
			sources = append(sources, head)
		}
	}
	for _, id := range sources {
		owners := a.IDStore.resourceParentIDs("source-version", client.ID, versionKey(item, id))
		if len(owners) == 0 {
			owners = []string{""}
		}
		for _, owner := range owners {
			if ok, confirmed := a.checkVersionOwner(r, client, item, mediaSourceVersion{sourceID: id, itemID: owner}); !ok {
				if confirmed {
					w.WriteHeader(http.StatusForbidden)
				} else {
					w.WriteHeader(http.StatusBadGateway)
				}
				return false
			}
		}
	}
	return true
}

// List responses have already virtualized IDs. Resolve the Emby prefix locally;
// unlike detail requests, a page must not issue metadata reads for each source.
func (a *App) filterListVersions(r *http.Request, payload any) {
	if a.parentalSessionFor(r).restricted() {
		a.IDStore.filterListVersions(payload)
	}
}

func (s *IDStore) filterListVersions(payload any) {
	switch node := payload.(type) {
	case []any:
		for _, v := range node {
			s.filterListVersions(v)
		}
	case []map[string]any:
		for _, v := range node {
			s.filterListVersions(v)
		}
	case map[string]any:
		if raw, ok := node["MediaSources"]; ok {
			item := itemID(node)
			// A merged row can retain the first copy's ID while displaying
			// another copy's metadata. Both server and original ID must match.
			var instances []AdditionalInstance
			belongs := func(server, original string) bool {
				if instances == nil {
					instances = s.PhysicalInstances(item)
				}
				return slices.Contains(instances, AdditionalInstance{ServerID: server, OriginalID: original})
			}
			var kept []map[string]any
			for _, ms := range clientMediaSourceMaps(raw) {
				v := mediaSourceVersionOf(ms)
				if v.itemID != "" {
					if v.itemID != item {
						owner := s.ResolveVirtualID(v.itemID)
						if owner == nil || !belongs(owner.ServerID, owner.OriginalID) {
							continue
						}
					}
				} else if source := s.ResolveVirtualID(v.sourceID); source != nil {
					v.sourceID = source.OriginalID
					if owner := v.ownerID(); owner != "" && !belongs(source.ServerID, owner) {
						continue
					}
				} else if v.otherItem(item) != "" {
					continue
				}
				kept = append(kept, ms)
			}
			node["MediaSources"] = toAnySlice(kept)
		}
		for _, v := range node {
			s.filterListVersions(v)
		}
	}
}
