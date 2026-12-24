package backend

import (
	"net/url"
	"strconv"
	"strings"
)

// mediaSourceVersion is the identity of one MediaSource exactly as the upstream
// declared it in the PlaybackInfo answer for the requested item.
//
// An item with several versions, and any item of an aggregating upstream, may
// keep each file under an item ID of its own. The addresses of such a source
// then name that ID instead of the requested one. They are still this item's
// media when the same answer says so; nothing is inferred from the ID itself.
type mediaSourceVersion struct {
	sourceID string
	itemID   string
}

// mediaSourceVersionOf must read the source before its IDs are virtualized.
func mediaSourceVersionOf(source map[string]any) mediaSourceVersion {
	return mediaSourceVersion{sourceID: playbackStringField(source, "Id"), itemID: playbackStringField(source, "ItemId")}
}

// addresses reports whether an address below /Videos|/Audio/{itemID}/ belongs to
// this source: the ID is the source's declared ItemId or its own Id (with or
// without Emby's "mediasource_" prefix), or the address names the source, as the
// MediaSourceId parameter or as the first segment of a subtitle route. An
// address naming a different source is always refused.
func (v mediaSourceVersion) addresses(itemID string, rest []string, rawQuery string) bool {
	if itemID == "" {
		return false
	}
	named := false
	if v.sourceID != "" {
		query, err := url.ParseQuery(rawQuery)
		if err != nil {
			return false
		}
		if source := queryValue(query, "MediaSourceId"); source != "" {
			if source != v.sourceID {
				return false
			}
			named = true
		}
		if len(rest) > 1 && strings.EqualFold(rest[1], "Subtitles") {
			source, err := url.PathUnescape(rest[0])
			if err != nil || source != v.sourceID {
				return false
			}
			named = true
		}
	}
	return named || itemID == v.itemID || (v.sourceID != "" && itemID == strings.TrimPrefix(v.sourceID, "mediasource_"))
}

// describeItemIDShape tells apart ID formats in the log without repeating one.
func describeItemIDShape(id string) string {
	kind := "digits"
	for _, c := range id {
		switch {
		case c >= '0' && c <= '9':
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			if kind == "digits" {
				kind = "hex"
			}
		default:
			return "text-" + strconv.Itoa(len(id))
		}
	}
	return kind + "-" + strconv.Itoa(len(id))
}
