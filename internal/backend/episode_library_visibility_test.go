package backend

import (
	"testing"
)

// R11 acceptance: a viewer who hides a library must not get an exact unplayed
// count that silently counted every episode as visible. Standard episode DTOs carry
// no LibraryId, so the generation's verified library ancestry is the only
// authority; an unproven ancestry is unknown, not "visible".

// publishWithLibrary installs one complete generation that also records (or fails
// to record) the library ancestry of the series.
func (h *episodeTestHarness) publishWithLibrary(seriesOriginalID string, episodes []episodeTestEp, libraryIDs []string, verified bool) episodeInventoryKey {
	h.t.Helper()
	key := episodeInventoryKey{ServerID: h.client.ID, SeriesOriginalID: seriesOriginalID, ViewHash: h.viewHash()}
	epoch, err := h.store.refreshEpoch(key)
	if err != nil {
		h.t.Fatalf("refreshEpoch: %v", err)
	}
	if _, err := h.store.publish(episodeInventoryPublish{
		Key:             key,
		RefreshEpoch:    epoch,
		Entries:         h.entriesFor(key, episodes),
		LibraryIDs:      libraryIDs,
		LibraryVerified: verified,
		Now:             h.now,
	}); err != nil {
		h.t.Fatalf("publish: %v", err)
	}
	return key
}

// hiddenLibraryHarness returns a harness whose viewer hides one library on the
// harness's only upstream.
func hiddenLibraryHarness(t *testing.T) *episodeTestHarness {
	t.Helper()
	h := newEpisodeTestHarness(t)
	hidden, err := NewHiddenLibraryStore(h.idStore.DB(), h.app.Logger)
	if err != nil {
		t.Fatal(err)
	}
	h.app.HiddenLibraries = hidden
	if err := hidden.SetServerHidden("user-1", h.client.ID, []string{"hidden-library"}); err != nil {
		t.Fatal(err)
	}
	return h
}

func singleEpisodeFixture() []episodeTestEp {
	return []episodeTestEp{{originalID: "ep-01", seasonOriginalID: "season-1", seasonNumber: 1, episodeNumber: 1}}
}

func TestEpisodeUnplayedHiddenLibraryNeedsVerifiedAncestry(t *testing.T) {
	h := hiddenLibraryHarness(t)
	// A generation published without ancestry evidence: the old code counted it as
	// visible because the entry carries no LibraryId.
	series := countHarnessSeries(t, h, "series-1", []int{1}, "season-1")
	result := countSeries(t, h, "user-1", series)
	if result.Known || result.Reason != "library-attribution" {
		t.Fatalf("unverified library ancestry produced an exact count: %+v", result)
	}
}

func TestEpisodeUnplayedVerifiedVisibleAncestryKeepsCount(t *testing.T) {
	h := hiddenLibraryHarness(t)
	h.publishWithLibrary("series-1", singleEpisodeFixture(), []string{"visible-library"}, true)
	series := h.seriesVirtual("series-1", h.client.ID)
	result := countSeries(t, h, "user-1", series)
	if !result.Known || result.Total != 1 || result.Unplayed != 1 {
		t.Fatalf("verified visible ancestry lost the count: %+v", result)
	}
}

func TestEpisodeUnplayedVerifiedHiddenAncestryDropsTheEpisodes(t *testing.T) {
	h := hiddenLibraryHarness(t)
	h.publishWithLibrary("series-1", singleEpisodeFixture(), []string{"hidden-library"}, true)
	series := h.seriesVirtual("series-1", h.client.ID)
	result := countSeries(t, h, "user-1", series)
	if !result.Known || result.Total != 0 || result.Unplayed != 0 {
		t.Fatalf("a verified hidden library still counted its episodes: %+v", result)
	}
}

func TestEpisodeUnplayedWithoutHiddenLibrariesIgnoresAncestry(t *testing.T) {
	h := newEpisodeTestHarness(t)
	series := countHarnessSeries(t, h, "series-1", []int{1, 2}, "season-1")
	result := countSeries(t, h, "user-1", series)
	if !result.Known || result.Total != 2 {
		t.Fatalf("an unproven ancestry blocked counting with nothing hidden: %+v", result)
	}
}
