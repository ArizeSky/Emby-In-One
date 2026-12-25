package backend

// Directory discovery of proxy-local playlists and collections (execution package H).
//
// A local container has no physical upstream counterpart, so an upstream cannot
// return it in any directory listing. Without a local candidate stage, a client
// could only reach a local container through a ParentId it already knew, i.e. it
// could create one but never discover it again after a restart.
//
// The ordinary aggregated root listing (/Items without a ParentId/root, and
// /Users/{user}/Items) is therefore the place where local containers join the
// merged candidate set: the client asks for IncludeItemTypes=Playlist/BoxSet (or
// for no type at all), and the visible local containers are appended before the
// listing is frozen into a browse round. That placement matters: a container card
// is part of the frozen member set of the round, so paging and the total follow
// the existing directory contract, and a later continuation page never rescans a
// set that may have grown or shrunk.
//
// The card is the same minimum official BaseItemDto shape the container detail
// route already serves: Id (the virtual local container ID), Name, Type
// ("Playlist"/"BoxSet"), MediaType (playlists only), ChildCount/RecursiveItemCount
// of the members this user may see, DateCreated, the cover member's image tags and
// a local UserData block. Personal playlists are owner-only; shared collections are
// visible to every authenticated account and their member count is computed under
// that account's grants and parental policy. Hidden-library semantics do not apply
// to a container that lives outside every upstream library, but the members it
// aggregates are still resolved by the same visibility rules.

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// localContainerDiscoveryMax bounds how many local containers one directory page
// contributes. A directory listing must not fan out into an unbounded number of
// container/member reads; past this bound the candidate set is a lower bound and
// the existing incomplete contract marks it as such.
const localContainerDiscoveryMax = 200

// ————— request shape ————————————————

// localContainerQueryValues reads every value of a query parameter
// case-insensitively. Emby clients send list parameters either comma delimited or
// as repeated parameters, and a strict reading of only the first key would drop
// the rest.
func localContainerQueryValues(query url.Values, name string) []string {
	values := []string{}
	for key, raw := range query {
		if strings.EqualFold(key, name) {
			values = append(values, raw...)
		}
	}
	return values
}

// localContainerQueryList splits every value of a list parameter into entries.
func localContainerQueryList(query url.Values, name string) []string {
	out := []string{}
	for _, raw := range localContainerQueryValues(query, name) {
		out = append(out, splitQueryList(raw)...)
	}
	return out
}

// localContainerDiscoveryTypes reports whether the request allows local playlists
// and/or collections. Absent IncludeItemTypes means "every type", which is the
// no-type ordinary directory the container must stay discoverable in; an explicit
// type list only admits the two container types it names.
func localContainerDiscoveryTypes(query url.Values) (playlists, boxSets bool) {
	types := localContainerQueryList(query, "IncludeItemTypes")
	if len(types) == 0 {
		playlists, boxSets = true, true
	}
	for _, itemType := range types {
		switch strings.ToLower(itemType) {
		case "playlist":
			playlists = true
		case "boxset":
			boxSets = true
		}
	}
	for _, itemType := range localContainerQueryList(query, "ExcludeItemTypes") {
		switch strings.ToLower(itemType) {
		case "playlist":
			playlists = false
		case "boxset":
			boxSets = false
		}
	}
	return playlists, boxSets
}

// localContainerDiscoveryNeutralKeys names the query parameters that describe
// paging, ordering, field selection, authentication or item-type selection rather
// than item content. A local container is a directory node without genres, years,
// ratings, people or watch state of its own, so a request carrying any other
// parameter is a filtered listing whose predicate the container cannot satisfy;
// the local candidates stay out instead of being presented as matches.
var localContainerDiscoveryNeutralKeys = map[string]struct{}{
	"startindex":             {},
	"limit":                  {},
	"sortby":                 {},
	"sortorder":              {},
	"fields":                 {},
	"recursive":              {},
	"includeitemtypes":       {},
	"excludeitemtypes":       {},
	"mediatypes":             {},
	"enableimages":           {},
	"imagetypelimit":         {},
	"enableimagetypes":       {},
	"enableuserdata":         {},
	"enabletotalrecordcount": {},
	"collapseboxsetitems":    {},
	"canedititems":           {},
	"userid":                 {},
	"parentid":               {},
	"nameprefix":             {},
	"namestartswith":         {},
	"randomseed":             {},
	"imagesizes":             {},
	"isfolder":               {},
	"api_key":                {},
	"apikey":                 {},
	"x-emby-token":           {},
}

// localContainerDiscoveryScope reports whether this request is the plain
// directory browse a local container belongs to: no search, no content filter and
// no user-state filter, only paging/ordering/field/type parameters the container
// card can answer.
func localContainerDiscoveryScope(query url.Values) bool {
	if strings.TrimSpace(firstQueryValue(query, "SearchTerm")) != "" {
		return false
	}
	for key, values := range query {
		lower := strings.ToLower(strings.TrimSpace(key))
		if _, ok := localContainerDiscoveryNeutralKeys[lower]; !ok {
			return false
		}
		if lower != "isfolder" {
			continue
		}
		// IsFolder=false asks for playable media, which a container is not.
		raw := ""
		if len(values) > 0 {
			raw = strings.TrimSpace(values[0])
		}
		if raw == "" {
			continue
		}
		parsed, err := strconv.ParseBool(raw)
		if err != nil || !parsed {
			return false
		}
	}
	return true
}

// localContainerDiscoveryMediaTypes returns the requested media types, or nil when
// the request does not restrict them. A playlist with no stored MediaType cannot
// prove that it matches a restricted MediaTypes request and is therefore left out;
// collections (BoxSets) never carry a MediaType.
func localContainerDiscoveryMediaTypes(query url.Values) map[string]bool {
	types := localContainerQueryList(query, "MediaTypes")
	if len(types) == 0 {
		return nil
	}
	allowed := make(map[string]bool, len(types))
	for _, mediaType := range types {
		allowed[strings.ToLower(mediaType)] = true
	}
	return allowed
}

// ————— candidate stage ————————————————

// localContainerDiscoveryItems is the local candidate stage of the aggregated root
// listing. It returns the container cards this user may see plus whether the local
// set could not be read completely (the listing then keeps its incomplete
// contract). A store failure only drops the local candidates: a disabled
// local-list feature must not turn the whole directory into an error.
func (a *App) localContainerDiscoveryItems(r *http.Request, query url.Values) ([]map[string]any, bool) {
	if a == nil || a.LocalMediaLists == nil {
		return nil, false
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return nil, false
	}
	if !localContainerDiscoveryScope(query) {
		return nil, false
	}
	wantPlaylists, wantBoxSets := localContainerDiscoveryTypes(query)
	if !wantPlaylists && !wantBoxSets {
		return nil, false
	}
	mediaTypes := localContainerDiscoveryMediaTypes(query)
	namePrefix := strings.TrimSpace(firstQueryValue(query, "NameStartsWith"))

	snapshots := make([]localMediaListSnapshot, 0)
	if wantPlaylists {
		playlists, err := a.LocalMediaLists.ListsByOwner(reqCtx.ProxyUser.UserID, localMediaListKindPlaylist)
		if err != nil {
			a.logLocalContainerDiscoveryFailure("playlists", err)
			return nil, false
		}
		snapshots = append(snapshots, playlists...)
	}
	if wantBoxSets {
		collections, err := a.LocalMediaLists.SnapshotsOfKind(localMediaListKindCollection)
		if err != nil {
			a.logLocalContainerDiscoveryFailure("collections", err)
			return nil, false
		}
		snapshots = append(snapshots, collections...)
	}

	incomplete := false
	items := make([]map[string]any, 0, len(snapshots))
	for index := range snapshots {
		if len(items) >= localContainerDiscoveryMax {
			// More containers than one page can describe: the callers freeze this
			// prefix and report the total as a lower bound.
			incomplete = true
			break
		}
		snapshot := &snapshots[index]
		if namePrefix != "" && !strings.HasPrefix(strings.ToLower(snapshot.List.Name), strings.ToLower(namePrefix)) {
			continue
		}
		card, cardIncomplete := a.localContainerDiscoveryItem(r, snapshot)
		// The MediaTypes filter is applied to the built card because a playlist
		// created without a stored MediaType derives it from its cover member.
		if !localContainerDiscoveryMediaTypeAllowed(snapshot, card, mediaTypes) {
			continue
		}
		incomplete = incomplete || cardIncomplete
		items = append(items, card)
	}
	return items, incomplete
}

// localContainerDiscoveryMediaTypeAllowed applies the request's MediaTypes filter
// to one built card. A BoxSet has no media type of its own, and a playlist whose
// media type could not be proven (neither stored nor derived from the cover member)
// cannot claim to match a restricted request.
func localContainerDiscoveryMediaTypeAllowed(snapshot *localMediaListSnapshot, card map[string]any, mediaTypes map[string]bool) bool {
	if mediaTypes == nil {
		return true
	}
	if snapshot == nil || snapshot.List.Kind == localMediaListKindCollection {
		return false
	}
	mediaType, _ := card["MediaType"].(string)
	if mediaType == "" {
		return false
	}
	return mediaTypes[strings.ToLower(mediaType)]
}

// localContainerDiscoveryItem builds the official minimum BaseItemDto of one
// container for the requesting user. Counts and cover come from the same visible
// member resolution the container detail/browse routes use, so a card can never
// advertise a member this account may not read; an unconfirmable member keeps the
// count a lower bound and marks the card's response incomplete.
func (a *App) localContainerDiscoveryItem(r *http.Request, snapshot *localMediaListSnapshot) (map[string]any, bool) {
	isCollection := snapshot.List.Kind == localMediaListKindCollection
	members, incomplete := a.visibleLocalContainerMembers(r, snapshot, isCollection)
	cfg := a.ConfigStore.Snapshot()
	item := map[string]any{
		"Id":                 snapshot.List.ID,
		"Name":               snapshot.List.Name,
		"SortName":           snapshot.List.Name,
		"ServerId":           cfg.Server.ID,
		"Type":               localContainerItemType(snapshot.List.Kind),
		"IsFolder":           true,
		"ChildCount":         len(members),
		"RecursiveItemCount": len(members),
		"UserData": map[string]any{
			"PlaybackPositionTicks": int64(0),
			"PlayCount":             int64(0),
			"IsFavorite":            false,
			"Played":                false,
			"PlayedPercentage":      int64(0),
		},
	}
	if created := localMediaListDateCreated(snapshot.List.CreatedAt); created != "" {
		item["DateCreated"] = created
	}
	cover := map[string]any(nil)
	if len(members) > 0 {
		cover = a.addLocalContainerCoverTags(r, item, members[0].VirtualID)
	}
	// The official client creates playlists without a MediaType; its own playlist
	// DTOs still carry one, derived from the members. The cover member is the first
	// visible member, so the card and the detail route agree.
	if snapshot.List.Kind == localMediaListKindPlaylist {
		if mediaType := localContainerPlaylistMediaType(snapshot.List.MediaType, cover); mediaType != "" {
			item["MediaType"] = mediaType
		}
	}
	return item, incomplete
}

// logLocalContainerDiscoveryFailure keeps a local-list store failure visible to
// the operator without failing the directory listing.
func (a *App) logLocalContainerDiscoveryFailure(stage string, err error) {
	if a.Logger == nil {
		return
	}
	a.Logger.Warnf("local container discovery (%s) skipped: %v", stage, redactURLInError(err))
}
