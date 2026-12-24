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

const (
	transcodingField      = "TranscodingUrl"
	subtitleDeliveryField = "DeliveryUrl"
)

// takeVersionResourceFields plans the transcoding and subtitle addresses that
// name the version's own item ID, for clients outside strict negotiation. Their
// ordinary rewrite swaps the requested item's ID for the virtual one and routes
// back by it, which cannot express another upstream ID; these addresses become
// controlled resources instead, so the upstream is asked for exactly the address
// it issued. Each planned field is removed here and written back once the
// resource is registered. Every other address is left to the ordinary rewrite.
func takeVersionResourceFields(source map[string]any, client *UpstreamClient, originalItemID string, version mediaSourceVersion) []playbackDirectStream {
	var plans []playbackDirectStream
	take := func(target map[string]any, field string) {
		raw := playbackStringField(target, field)
		if raw == "" {
			return
		}
		if _, _, own := resolveDirectStreamResourceURL(raw, client, originalItemID, mediaSourceVersion{}); own {
			return
		}
		plan := planPlaybackDirectStream(target, raw, client, originalItemID, version)
		if plan.resourceURL == "" {
			return
		}
		plan.field = field
		delete(target, field)
		plans = append(plans, plan)
	}
	take(source, transcodingField)
	for _, stream := range asItems(map[string]any{"Items": source["MediaStreams"]}) {
		take(stream, subtitleDeliveryField)
	}
	return plans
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

// addressShapeWords are route words that may appear in the log as they are.
var addressShapeWords = map[string]bool{
	"emby": true, "mediabrowser": true, "videos": true, "audio": true, "items": true, "download": true,
	"file": true, "subtitles": true, "stream": true, "original": true, "master": true, "main": true, "hls": true,
}

// describeAddressShape renders the structure of a refused address so one log
// line shows which rule refused it. Known route words, and which identity each
// segment matches, are kept; every other value is reduced to its format.
func describeAddressShape(raw, original string, version mediaSourceVersion) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "unparsable"
	}
	parts := strings.Split(parsed.EscapedPath(), "/")
	for index, part := range parts {
		value, _ := url.PathUnescape(part)
		name, _, _ := strings.Cut(strings.ToLower(value), ".")
		switch {
		case value == "":
		case value == original:
			parts[index] = "{item}"
		case value == version.itemID:
			parts[index] = "{version-item}"
		case value == version.sourceID:
			parts[index] = "{source}"
		case addressShapeWords[name]:
			parts[index] = name
		default:
			parts[index] = "{" + describeItemIDShape(value) + "}"
		}
	}
	source := "absent"
	if id := queryValue(parsed.Query(), "MediaSourceId"); id == version.sourceID && id != "" {
		source = "same"
	} else if id != "" {
		source = "other"
	}
	return strings.Join(parts, "/") + "?source=" + source
}
