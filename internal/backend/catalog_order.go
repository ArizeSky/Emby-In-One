package backend

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

var catalogRandomProcessSeed = newCatalogRandomProcessSeed()

func newCatalogRandomProcessSeed() string {
	var seed [32]byte
	if _, err := rand.Read(seed[:]); err == nil {
		return string(seed[:])
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

func catalogRandomScore(seed, id string) [32]byte {
	return sha256.Sum256([]byte(seed + "\x00" + id))
}

type catalogSortField struct {
	name       string
	descending bool
}

type unsupportedCatalogSortKeyError struct {
	key string
}

func (e unsupportedCatalogSortKeyError) Error() string {
	return fmt.Sprintf("unsupported catalog sort key %q", e.key)
}

func catalogSortFields(query url.Values) ([]catalogSortField, error) {
	sortByKey := queryKey(query, "SortBy")
	if sortByKey == "" {
		return nil, nil
	}
	keys := splitQueryList(strings.Join(query[sortByKey], ","))
	if len(keys) == 0 {
		return nil, nil
	}

	orderKey := queryKey(query, "SortOrder")
	orders := []string(nil)
	if orderKey != "" {
		orders = splitQueryList(strings.Join(query[orderKey], ","))
	}
	fields := make([]catalogSortField, 0, len(keys))
	for i, key := range keys {
		normalized := strings.ToLower(strings.TrimSpace(key))
		switch normalized {
		case "name", "sortname", "productionyear", "year", "datecreated", "communityrating", "seriessortname", "random",
			"datelastcontentadded", "datelastmediaadded", "premieredate", "runtime", "criticrating",
			"indexnumber", "parentindexnumber", "airedepisodeorder",
			"isfavoriteorliked", "dateplayed", "playcount",
			"album", "albumartist", "artist", "budget", "revenue":
		default:
			return nil, unsupportedCatalogSortKeyError{key: key}
		}

		order := "ascending"
		if len(orders) > 0 {
			orderIndex := min(i, len(orders)-1)
			order = strings.ToLower(orders[orderIndex])
			if order != "ascending" && order != "descending" {
				return nil, fmt.Errorf("unsupported sort order %q", orders[orderIndex])
			}
		}
		fields = append(fields, catalogSortField{name: normalized, descending: order == "descending"})
	}
	return fields, nil
}

func validateCatalogSort(query url.Values) error {
	_, err := catalogSortFields(query)
	return err
}

// sortCatalogItems globally orders the merged, filtered, deduplicated candidate
// set. Random uses an ID-derived pseudorandom key, so paging and upstream arrival
// order do not affect the result. RandomSeed opts into a reproducible sequence;
// without it, the process-random seed keeps a sequence stable for this process.
func sortCatalogItems(items []map[string]any, query url.Values) error {
	entries := make([]catalogSortEntry, len(items))
	for i, item := range items {
		entries[i] = catalogSortEntry{item: item}
	}
	if err := sortCatalogEntries(entries, query); err != nil {
		return err
	}
	for i := range entries {
		items[i] = entries[i].item
	}
	return nil
}

// catalogSortEntry pairs one candidate with the local user-state values the
// sort uses for a regular user. A nil local flag keeps the item's own UserData
// (the administrator's view).
type catalogSortEntry struct {
	item  map[string]any
	state catalogUserSortState
	local bool
}

func sortCatalogEntries(entries []catalogSortEntry, query url.Values) error {
	fields, err := catalogSortFields(query)
	if err != nil || len(fields) == 0 {
		return err
	}
	seed := catalogRandomProcessSeed
	if key := queryKey(query, "RandomSeed"); key != "" && len(query[key]) > 0 {
		seed = query[key][0]
	}
	sort.SliceStable(entries, func(i, j int) bool {
		for _, field := range fields {
			var cmp int
			if field.name == "random" {
				left, right := catalogRandomScore(seed, itemID(entries[i].item)), catalogRandomScore(seed, itemID(entries[j].item))
				switch {
				case bytes.Compare(left[:], right[:]) < 0:
					cmp = -1
				case bytes.Compare(left[:], right[:]) > 0:
					cmp = 1
				}
			} else {
				cmp = compareCatalogEntryField(entries[i], entries[j], field.name)
			}
			if cmp == 0 {
				continue
			}
			if field.descending {
				return cmp > 0
			}
			return cmp < 0
		}
		leftID, rightID := itemID(entries[i].item), itemID(entries[j].item)
		if leftID == rightID {
			return false
		}
		if leftID == "" {
			return false
		}
		if rightID == "" {
			return true
		}
		return leftID < rightID
	})
	return nil
}

// compareCatalogEntryField answers a user-state sort key from the local record
// when the entry carries one. All other keys compare the item DTO itself.
func compareCatalogEntryField(left, right catalogSortEntry, key string) int {
	if left.local && right.local {
		switch key {
		case "isfavoriteorliked":
			return compareCatalogBool(left.state.favorite, right.state.favorite)
		case "dateplayed":
			return compareCatalogInt64(left.state.lastPlayed, right.state.lastPlayed)
		case "playcount":
			return compareCatalogNumber(localPlayCount(left.state), localPlayCount(right.state))
		}
	}
	return compareCatalogField(left.item, right.item, key)
}

func localPlayCount(state catalogUserSortState) float64 {
	if state.played {
		return 1
	}
	return 0
}

func compareCatalogField(left, right map[string]any, key string) int {
	switch key {
	case "name":
		return compareCatalogText(itemText(left, "Name"), itemText(right, "Name"))
	case "sortname":
		return compareCatalogText(itemSortName(left), itemSortName(right))
	case "seriessortname":
		return compareCatalogText(itemText(left, "SeriesSortName"), itemText(right, "SeriesSortName"))
	case "productionyear", "year":
		return compareCatalogNumber(catalogYear(left), catalogYear(right))
	case "communityrating":
		return compareCatalogNumber(itemNumber(left, "CommunityRating"), itemNumber(right, "CommunityRating"))
	case "runtime":
		return compareCatalogNumber(itemNumber(left, "RunTimeTicks"), itemNumber(right, "RunTimeTicks"))
	case "criticrating":
		return compareCatalogNumber(itemNumber(left, "CriticRating"), itemNumber(right, "CriticRating"))
	case "premieredate":
		return compareCatalogDates(itemText(left, "PremiereDate"), itemText(right, "PremiereDate"))
	case "datelastcontentadded", "datelastmediaadded":
		field := "DateLastContentAdded"
		if key == "datelastmediaadded" {
			field = "DateLastMediaAdded"
		}
		return compareCatalogDates(catalogAddedDate(left, field), catalogAddedDate(right, field))
	case "datecreated":
		return compareCatalogDates(itemText(left, "DateCreated"), itemText(right, "DateCreated"))
	case "indexnumber":
		return compareCatalogNumber(itemNumber(left, "IndexNumber"), itemNumber(right, "IndexNumber"))
	case "parentindexnumber":
		return compareCatalogNumber(itemNumber(left, "ParentIndexNumber"), itemNumber(right, "ParentIndexNumber"))
	case "airedepisodeorder":
		leftSeason, leftEpisode := airedEpisodeOrderKey(left)
		rightSeason, rightEpisode := airedEpisodeOrderKey(right)
		if cmp := compareCatalogNumber(float64(leftSeason), float64(rightSeason)); cmp != 0 {
			return cmp
		}
		if cmp := compareCatalogNumber(float64(leftEpisode), float64(rightEpisode)); cmp != 0 {
			return cmp
		}
		// Several specials can share one airing position.
		return compareCatalogNumber(itemNumber(left, "IndexNumber"), itemNumber(right, "IndexNumber"))
	case "isfavoriteorliked":
		return compareCatalogBool(catalogUserDataFavoriteOrLiked(left), catalogUserDataFavoriteOrLiked(right))
	case "dateplayed":
		return compareCatalogDates(catalogUserDataText(left, "LastPlayedDate"), catalogUserDataText(right, "LastPlayedDate"))
	case "playcount":
		return compareCatalogNumber(catalogUserDataNumber(left, "PlayCount"), catalogUserDataNumber(right, "PlayCount"))
	case "album":
		return compareCatalogText(itemText(left, "Album"), itemText(right, "Album"))
	case "albumartist":
		return compareCatalogText(itemText(left, "AlbumArtist"), itemText(right, "AlbumArtist"))
	case "artist":
		return compareCatalogText(catalogArtistName(left), catalogArtistName(right))
	case "budget":
		return compareCatalogNumber(itemNumber(left, "Budget"), itemNumber(right, "Budget"))
	case "revenue":
		return compareCatalogNumber(itemNumber(left, "Revenue"), itemNumber(right, "Revenue"))
	case "random":
		return compareCatalogText(itemID(left), itemID(right))
	default:
		return 0
	}
}

// airedEpisodeOrderKey places an episode by season and episode number. A special
// uses its airing coordinates: before the target season episode, or after the
// whole target season. Regular episodes sit at even positions so a before-special
// sorts directly ahead of its target episode.
func airedEpisodeOrderKey(item map[string]any) (int, int) {
	if before := int(itemNumber(item, "AirsBeforeSeasonNumber")); before > 0 {
		episode := int(itemNumber(item, "AirsBeforeEpisodeNumber"))
		if episode <= 0 {
			episode = 1
		}
		return before, episode*2 - 1
	}
	if after := int(itemNumber(item, "AirsAfterSeasonNumber")); after > 0 {
		return after, 1 << 30
	}
	season := int(itemNumber(item, "ParentIndexNumber"))
	episode := int(itemNumber(item, "IndexNumber"))
	return season, episode * 2
}

func catalogUserData(item map[string]any) map[string]any {
	userData, _ := item["UserData"].(map[string]any)
	return userData
}

func catalogUserDataText(item map[string]any, key string) string {
	return itemText(catalogUserData(item), key)
}

func catalogUserDataNumber(item map[string]any, key string) float64 {
	return itemNumber(catalogUserData(item), key)
}

func catalogUserDataFavoriteOrLiked(item map[string]any) bool {
	userData := catalogUserData(item)
	if userData == nil {
		return false
	}
	favorite, _ := userData["IsFavorite"].(bool)
	liked, _ := userData["Likes"].(bool)
	return favorite || liked
}

func catalogArtistName(item map[string]any) string {
	if name := itemText(item, "Artist"); name != "" {
		return name
	}
	switch artists := item["Artists"].(type) {
	case []string:
		if len(artists) > 0 {
			return artists[0]
		}
	case []any:
		for _, artist := range artists {
			if name, ok := artist.(string); ok && name != "" {
				return name
			}
		}
	case string:
		return artists
	}
	return ""
}

func compareCatalogBool(left, right bool) int {
	switch {
	case left == right:
		return 0
	case !left:
		return -1
	default:
		return 1
	}
}

func compareCatalogInt64(left, right int64) int {
	switch {
	case left < right:
		return -1
	case left > right:
		return 1
	default:
		return 0
	}
}

func catalogAddedDate(item map[string]any, field string) string {
	if date := strings.TrimSpace(itemText(item, field)); date != "" {
		return date
	}
	return itemText(item, "DateCreated")
}

func catalogYear(item map[string]any) float64 {
	if _, ok := item["ProductionYear"]; ok {
		return itemNumber(item, "ProductionYear")
	}
	return itemNumber(item, "Year")
}

func compareCatalogText(left, right string) int {
	left, right = strings.ToLower(left), strings.ToLower(right)
	switch {
	case left < right:
		return -1
	case left > right:
		return 1
	default:
		return 0
	}
}

func compareCatalogNumber(left, right float64) int {
	switch {
	case left < right:
		return -1
	case left > right:
		return 1
	default:
		return 0
	}
}

func compareCatalogDates(left, right string) int {
	leftTime, leftOK := parseCatalogDate(left)
	rightTime, rightOK := parseCatalogDate(right)
	if leftOK && rightOK {
		if leftTime.Before(rightTime) {
			return -1
		}
		if leftTime.After(rightTime) {
			return 1
		}
		return 0
	}
	return compareCatalogText(left, right)
}

func parseCatalogDate(value string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func ensureCatalogSortFields(values url.Values) {
	addCatalogSortFields(values, values)
}

// Resume and NextUp build their own metadata requests. The client's final
// sort can differ from the order used to collect those candidates.
func addCatalogSortFields(values, requestedOrder url.Values) {
	fields, err := catalogSortFields(requestedOrder)
	if err != nil || len(fields) == 0 {
		return
	}
	key := queryKey(values, "Fields")
	if key == "" {
		key = "Fields"
	}
	existing := splitQueryList(strings.Join(values[key], ","))
	seen := make(map[string]bool, len(existing))
	for _, field := range existing {
		seen[strings.ToLower(field)] = true
	}
	for _, sortField := range fields {
		for _, requested := range catalogSortFieldNames(sortField.name) {
			if requested == "" || seen[strings.ToLower(requested)] {
				continue
			}
			existing = append(existing, requested)
			seen[strings.ToLower(requested)] = true
		}
	}
	values.Set(key, strings.Join(existing, ","))
}

// catalogSortFieldNames lists the upstream ItemFields one sort key reads.
// User-state keys come with the item's UserData when UserId is supplied, so they
// need no extra field.
func catalogSortFieldNames(name string) []string {
	switch name {
	case "name":
		return []string{"Name"}
	case "sortname":
		return []string{"SortName"}
	case "seriessortname":
		return []string{"SeriesSortName"}
	case "productionyear", "year":
		return []string{"ProductionYear"}
	case "datecreated", "datelastcontentadded", "datelastmediaadded":
		// Neither last-added date is an Emby ItemFields option. Use it when
		// supplied by the server and always ask for the fallback.
		return []string{"DateCreated"}
	case "premieredate":
		return []string{"PremiereDate"}
	case "runtime":
		return []string{"RunTimeTicks"}
	case "criticrating":
		return []string{"CriticRating"}
	case "communityrating":
		return []string{"CommunityRating"}
	case "indexnumber":
		return []string{"IndexNumber"}
	case "parentindexnumber":
		return []string{"ParentIndexNumber"}
	case "airedepisodeorder":
		return []string{"IndexNumber", "ParentIndexNumber", "AirsBeforeSeasonNumber", "AirsAfterSeasonNumber", "AirsBeforeEpisodeNumber"}
	case "album":
		return []string{"Album"}
	case "albumartist":
		return []string{"AlbumArtist"}
	case "artist":
		return []string{"Artists"}
	case "budget":
		return []string{"Budget"}
	case "revenue":
		return []string{"Revenue"}
	default:
		return nil
	}
}

func sortResumeItemsByLastPlayed(items []map[string]any) {
	sort.SliceStable(items, func(i, j int) bool {
		left, right := resumeLastPlayedDate(items[i]), resumeLastPlayedDate(items[j])
		if cmp := compareCatalogDates(left, right); cmp != 0 {
			return cmp > 0
		}
		leftID, rightID := itemID(items[i]), itemID(items[j])
		if leftID == "" || rightID == "" {
			return false
		}
		return leftID < rightID
	})
}

func resumeLastPlayedDate(item map[string]any) string {
	userData, _ := item["UserData"].(map[string]any)
	return itemText(userData, "LastPlayedDate")
}

func writeCatalogSortError(w http.ResponseWriter, err error) {
	var unsupported unsupportedCatalogSortKeyError
	if ok := errors.As(err, &unsupported); ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"message": "Unsupported catalog sort key",
			"code":    "UnsupportedSortKey",
			"key":     unsupported.key,
		})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{
		"message": "Invalid catalog sort order",
		"code":    "InvalidSortOrder",
	})
}
