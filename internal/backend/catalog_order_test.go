package backend

import (
	"net/url"
	"reflect"
	"testing"
)

func TestCatalogSortArtistUsesArtistsNotAlbumArtist(t *testing.T) {
	items := []map[string]any{
		{"Id": "album-artist", "Artists": []any{"Zed"}, "AlbumArtist": "Alpha"},
		{"Id": "album-artist-2", "Artists": []any{"Alpha"}, "AlbumArtist": "Zed"},
	}
	if err := sortCatalogItems(items, url.Values{"SortBy": {"Artist"}}); err != nil {
		t.Fatal(err)
	}
	if got := items[0]["Id"]; got != "album-artist-2" {
		t.Fatalf("Artist sort used %v first, want Artists[0]", got)
	}

	if err := sortCatalogItems(items, url.Values{"SortBy": {"AlbumArtist"}}); err != nil {
		t.Fatal(err)
	}
	if got := items[0]["Id"]; got != "album-artist" {
		t.Fatalf("AlbumArtist sort used %v first, want AlbumArtist", got)
	}
}

func TestCatalogSortFavoriteOrLikedIncludesLikes(t *testing.T) {
	items := []map[string]any{
		{"Id": "unmarked", "UserData": map[string]any{}},
		{"Id": "liked", "UserData": map[string]any{"Likes": true}},
	}
	// Emby IsFavoriteOrLikeComparer: Ascending puts favorite/liked items first.
	if err := sortCatalogItems(items, url.Values{"SortBy": {"IsFavoriteOrLiked"}, "SortOrder": {"Ascending"}}); err != nil {
		t.Fatal(err)
	}
	if got := items[0]["Id"]; got != "liked" {
		t.Fatalf("liked item sorted as %v, want first", got)
	}
}

func TestCatalogSortAiredEpisodeOrderSpecialsAndFallback(t *testing.T) {
	items := []map[string]any{
		{"Id": "after", "ParentIndexNumber": 0, "IndexNumber": 1, "AirsAfterSeasonNumber": 1},
		{"Id": "episode", "ParentIndexNumber": 1, "IndexNumber": 2},
		{"Id": "before", "ParentIndexNumber": 0, "IndexNumber": 1, "AirsBeforeSeasonNumber": 1, "AirsBeforeEpisodeNumber": 2},
	}
	if err := sortCatalogItems(items, url.Values{"SortBy": {"AiredEpisodeOrder"}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"before", "episode", "after"}
	for i, item := range items {
		if got := item["Id"]; got != want[i] {
			t.Fatalf("aired order at %d = %v, want %v", i, got, want[i])
		}
	}

	fallback := []map[string]any{
		{"Id": "episode-2", "ParentIndexNumber": 1, "IndexNumber": 2},
		{"Id": "episode-1", "ParentIndexNumber": 1, "IndexNumber": 1},
	}
	if err := sortCatalogItems(fallback, url.Values{"SortBy": {"AiredEpisodeOrder"}}); err != nil {
		t.Fatal(err)
	}
	if got := fallback[0]["Id"]; got != "episode-1" {
		t.Fatalf("fallback aired order = %v, want episode-1", got)
	}
}

func TestAddCatalogSortFieldsRequestsSortData(t *testing.T) {
	query := url.Values{
		"SortBy":    {"Budget,Revenue,Album,AlbumArtist,Artist,AiredEpisodeOrder,DatePlayed,PlayCount,IsFavoriteOrLiked"},
		"SortOrder": {"Ascending"},
		"Fields":    {"Name"},
	}
	addCatalogSortFields(query, query)
	got := splitQueryList(query.Get("Fields"))
	want := []string{"Name", "Budget", "Revenue", "Album", "AlbumArtist", "Artists", "ParentIndexNumber", "IndexNumber", "SpecialEpisodeNumbers", "PremiereDate"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Fields = %v, want %v", got, want)
	}
	if got := query.Get("EnableUserData"); got != "true" {
		t.Fatalf("EnableUserData = %q, want true", got)
	}
}
