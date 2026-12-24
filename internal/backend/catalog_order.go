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
		case "indexnumber", "parentindexnumber", "airedepisodeorder",
			"name", "sortname", "productionyear", "year", "datecreated", "communityrating", "seriessortname", "random",
			"datelastcontentadded", "datelastmediaadded", "premieredate", "runtime", "criticrating", "isfavoriteorliked", "album", "albumartist", "artist", "budget", "dateplayed", "playcount", "revenue":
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
	fields, err := catalogSortFields(query)
	if err != nil || len(fields) == 0 {
		return err
	}
	seed := catalogRandomProcessSeed
	if key := queryKey(query, "RandomSeed"); key != "" && len(query[key]) > 0 {
		seed = query[key][0]
	}
	sort.SliceStable(items, func(i, j int) bool {
		for _, field := range fields {
			var cmp int
			if field.name == "random" {
				left, right := catalogRandomScore(seed, itemID(items[i])), catalogRandomScore(seed, itemID(items[j]))
				switch {
				case bytes.Compare(left[:], right[:]) < 0:
					cmp = -1
				case bytes.Compare(left[:], right[:]) > 0:
					cmp = 1
				}
			} else {
				cmp = compareCatalogField(items[i], items[j], field.name)
			}
			if cmp == 0 {
				continue
			}
			if field.descending {
				return cmp > 0
			}
			return cmp < 0
		}
		leftID, rightID := itemID(items[i]), itemID(items[j])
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

func compareCatalogField(left, right map[string]any, key string) int {
	switch key {
	case "name":
		return compareCatalogText(itemText(left, "Name"), itemText(right, "Name"))
	case "sortname":
		return compareCatalogText(itemSortName(left), itemSortName(right))
	case "seriessortname":
		return compareCatalogText(itemText(left, "SeriesSortName"), itemText(right, "SeriesSortName"))
	case "parentindexnumber":
		return compareCatalogNumber(itemNumber(left, "ParentIndexNumber"), itemNumber(right, "ParentIndexNumber"))
	case "airedepisodeorder":
		return compareCatalogAiredEpisodeOrder(left, right)
	case "indexnumber":
		return compareCatalogNumber(itemNumber(left, "IndexNumber"), itemNumber(right, "IndexNumber"))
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
	case "album":
		return compareCatalogText(itemText(left, "Album"), itemText(right, "Album"))
	case "albumartist":
		return compareCatalogText(itemText(left, "AlbumArtist"), itemText(right, "AlbumArtist"))
	case "artist":
		return compareCatalogText(catalogArtist(left), catalogArtist(right))
	case "budget":
		return compareCatalogNumber(itemNumber(left, "Budget"), itemNumber(right, "Budget"))
	case "revenue":
		return compareCatalogNumber(itemNumber(left, "Revenue"), itemNumber(right, "Revenue"))
	case "playcount":
		return compareCatalogNumber(catalogPlayCount(left), catalogPlayCount(right))
	case "dateplayed":
		return compareCatalogDates(resumeLastPlayedDate(left), resumeLastPlayedDate(right))
	case "isfavoriteorliked":
		return compareCatalogNumber(catalogFavorite(left), catalogFavorite(right))
	case "random":
		return compareCatalogText(itemID(left), itemID(right))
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

func catalogArtist(item map[string]any) string {
	if artists, ok := item["Artists"].([]any); ok && len(artists) > 0 {
		if artist, ok := artists[0].(string); ok {
			return artist
		}
		if artist, ok := artists[0].(map[string]any); ok {
			return itemText(artist, "Name")
		}
	}
	if artists, ok := item["Artists"].([]string); ok && len(artists) > 0 {
		return artists[0]
	}
	return itemText(item, "Artist")
}

func compareCatalogAiredEpisodeOrder(left, right map[string]any) int {
	if !catalogHasAirOrderFields(left) && !catalogHasAirOrderFields(right) {
		return compareCatalogEpisodeCoordinates(left, right)
	}

	leftSpecial := catalogEpisodeIsSpecial(left)
	rightSpecial := catalogEpisodeIsSpecial(right)
	switch {
	case leftSpecial && rightSpecial:
		return compareCatalogNumber(catalogSpecialEpisodeOrder(left), catalogSpecialEpisodeOrder(right))
	case !leftSpecial && !rightSpecial:
		return compareCatalogEpisodeCoordinates(left, right)
	case !leftSpecial:
		return compareCatalogEpisodeToSpecial(left, right)
	default:
		return -compareCatalogEpisodeToSpecial(right, left)
	}
}

// SpecialEpisodeNumbers is optional on older servers and is omitted unless the
// corresponding field is requested. If neither item carries it, the safe
// fallback is the ordinary season/episode coordinates.
func catalogHasAirOrderFields(item map[string]any) bool {
	for _, key := range []string{"AirsAfterSeasonNumber", "AirsAfterEpisodeNumber", "AirsBeforeEpisodeNumber", "AirsBeforeSeasonNumber"} {
		if _, ok := catalogOptionalNumber(item, key); ok {
			return true
		}
	}
	return false
}

func catalogEpisodeIsSpecial(item map[string]any) bool {
	return catalogHasAirOrderFields(item)
}

func catalogSpecialEpisodeOrder(item map[string]any) float64 {
	season, _ := catalogFirstOptionalNumber(item, "AirsAfterSeasonNumber", "AirsBeforeSeasonNumber")
	order := season * 1000000000
	if _, ok := catalogOptionalNumber(item, "AirsAfterSeasonNumber"); ok {
		order += 1000000
	}
	if episode, ok := catalogOptionalNumber(item, "AirsAfterEpisodeNumber"); ok {
		order += episode * 1000
	}
	if episode, ok := catalogOptionalNumber(item, "AirsBeforeEpisodeNumber"); ok {
		order += episode * 1000
	}
	if episode, ok := catalogOptionalNumber(item, "IndexNumber"); ok {
		order += episode
	}
	return order
}

func compareCatalogEpisodeToSpecial(episode, special map[string]any) int {
	episodeSeason := catalogNumberOrDefault(episode, "ParentIndexNumber", -1)
	specialSeason, _ := catalogFirstOptionalNumber(special, "AirsAfterSeasonNumber", "AirsBeforeSeasonNumber")
	if !catalogHasAirOrderFields(special) {
		specialSeason = -1
	}
	if cmp := compareCatalogNumber(episodeSeason, specialSeason); cmp != 0 {
		return cmp
	}
	if _, ok := catalogOptionalNumber(special, "AirsAfterSeasonNumber"); ok {
		return -1
	}
	specialEpisode, ok := catalogOptionalNumber(special, "AirsBeforeEpisodeNumber")
	if !ok {
		return 1
	}
	episodeNumber, ok := catalogOptionalNumber(episode, "IndexNumber")
	if !ok {
		return 0
	}
	if episodeNumber == specialEpisode {
		return 1
	}
	return compareCatalogNumber(episodeNumber, specialEpisode)
}

func compareCatalogEpisodeCoordinates(left, right map[string]any) int {
	leftValue := catalogNumberOrDefault(left, "ParentIndexNumber", -1)*1000 + catalogNumberOrDefault(left, "IndexNumber", -1)
	rightValue := catalogNumberOrDefault(right, "ParentIndexNumber", -1)*1000 + catalogNumberOrDefault(right, "IndexNumber", -1)
	if cmp := compareCatalogNumber(leftValue, rightValue); cmp != 0 {
		return cmp
	}
	leftDate, rightDate := itemText(left, "PremiereDate"), itemText(right, "PremiereDate")
	if leftDate != "" && rightDate != "" {
		return compareCatalogDates(leftDate, rightDate)
	}
	return 0
}

func catalogNumberOrDefault(item map[string]any, key string, fallback float64) float64 {
	if value, ok := catalogOptionalNumber(item, key); ok {
		return value
	}
	return fallback
}

func catalogFirstOptionalNumber(item map[string]any, keys ...string) (float64, bool) {
	for _, key := range keys {
		if value, ok := catalogOptionalNumber(item, key); ok {
			return value, true
		}
	}
	return 0, false
}

func catalogOptionalNumber(item map[string]any, key string) (float64, bool) {
	if _, ok := item[key]; !ok {
		return 0, false
	}
	switch typed := item[key].(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int32:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	default:
		return 0, false
	}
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
		for _, requested := range catalogSortFieldRequests(sortField.name) {
			if !seen[strings.ToLower(requested)] {
				existing = append(existing, requested)
				seen[strings.ToLower(requested)] = true
			}
		}
	}
	values.Set(key, strings.Join(existing, ","))
	if catalogSortNeedsUserData(fields) {
		setQueryValue(values, "EnableUserData", "true")
	}
}

func catalogSortFieldRequests(name string) []string {
	switch name {
	case "indexnumber":
		return []string{"IndexNumber"}
	case "parentindexnumber":
		return []string{"ParentIndexNumber"}
	case "airedepisodeorder":
		return []string{"ParentIndexNumber", "IndexNumber", "SpecialEpisodeNumbers", "PremiereDate"}
	case "name":
		return []string{"Name"}
	case "sortname":
		return []string{"SortName"}
	case "seriessortname":
		return []string{"SeriesSortName"}
	case "productionyear", "year":
		return []string{"ProductionYear"}
	case "datecreated", "datelastcontentadded":
		return []string{"DateCreated"}
	case "datelastmediaadded":
		return []string{"DateLastMediaAdded", "DateCreated"}
	case "premieredate":
		return []string{"PremiereDate"}
	case "runtime":
		return []string{"RunTimeTicks"}
	case "criticrating":
		return []string{"CriticRating"}
	case "communityrating":
		return []string{"CommunityRating"}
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

func catalogSortNeedsUserData(fields []catalogSortField) bool {
	for _, field := range fields {
		switch field.name {
		case "dateplayed", "playcount", "isfavoriteorliked":
			return true
		}
	}
	return false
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

func catalogFavorite(item map[string]any) float64 {
	// Match Emby's IsFavoriteOrLikeComparer: 0 for favorite/liked, 1 otherwise,
	// so SortOrder=Ascending puts favorite/liked items first like upstream.
	userData, _ := item["UserData"].(map[string]any)
	if fav, _ := userData["IsFavorite"].(bool); fav {
		return 0
	}
	if liked, _ := userData["Likes"].(bool); liked {
		return 0
	}
	return 1
}

func catalogPlayCount(item map[string]any) float64 {
	userData, _ := item["UserData"].(map[string]any)
	return itemNumber(userData, "PlayCount")
}
