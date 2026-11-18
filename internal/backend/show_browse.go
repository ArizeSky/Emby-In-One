package backend

import (
	"errors"
	"strings"
)

// errShowBrowseRoundPresent reports that the request carried one of our browse
// round ids. The page is answered from the frozen round by the listing handler,
// so the upstream scan is skipped entirely; this error is never written out.
var errShowBrowseRoundPresent = errors.New("show list is served from a frozen browse round")

// showBrowsePath names a season or episode listing in the round's query digest.
// The route series id is a client-facing virtual id and differs per copy
// discovery, so the digest uses the route template instead of the raw path: a
// continuation page is the same listing even after identity completion.
func showBrowsePath(path string) string {
	switch {
	case strings.HasSuffix(path, "/Seasons"):
		return "/Shows/{seriesId}/Seasons"
	case strings.HasSuffix(path, "/Episodes"):
		return "/Shows/{seriesId}/Episodes"
	default:
		return path
	}
}
