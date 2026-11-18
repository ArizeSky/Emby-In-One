package backend

import (
	"net/http"
	"net/url"
)

// catalogBrowseBuild collects one listing from the upstreams and returns the
// merged, parental-filtered, locally filtered and sorted member set together
// with the existing incomplete flag. It is only called when a new round has to
// be built; a page of an existing round never rebuilds anything.
//
// When the build cannot produce a member set at all it must have written its
// own error response and return ok=false, so a failed build is never published
// as an empty round.
type catalogBrowseBuild func() (items []map[string]any, incomplete bool, ok bool)

// catalogBrowseListing is one paged listing request.
type catalogBrowseListing struct {
	// Path identifies the route in the query digest (e.g. "/Users/{user}/Items").
	Path string
	// Query is the request query with the round id already removed.
	Query url.Values
	// RoundID is the id the client sent, if any.
	RoundID string
	// Start and Limit are the client's page window, captured before the handler
	// rewrites the query for scanning.
	Start int
	Limit int
	// ViewServers names the servers whose upstream account identity the frozen
	// members depend on. An empty list means every server this request may use
	// (the root listings, which read all of them).
	ViewServers []string
	// BuildOnMiss freezes a fresh round for a request that presents no round id
	// even at a non-zero offset. A bounded container (one library, one show) is
	// read as exactly the candidate set a fresh round holds, so answering its
	// offset page from that new round is honest; a client that pages without our
	// id must not be refused on a listing whose candidate set is one container.
	BuildOnMiss bool
	// Build is the fresh-round collector.
	Build catalogBrowseBuild
}

// serveCatalogBrowseListing answers one page of a frozen browse round.
//
// It returns true when the response has been written (including every
// catalog-browse error), and false when the caller must fall back to its own
// path because rounds are unavailable for this request (no authenticated owner
// context, which keeps anonymous and minimal test apps on the legacy path).
func (a *App) serveCatalogBrowseListing(w http.ResponseWriter, r *http.Request, listing catalogBrowseListing) bool {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return false
	}
	request := a.catalogBrowseRequest(reqCtx, listing.Path, listing.Query, listing.ViewServers)
	if request.Owner == "" || request.Query == "" {
		return false
	}
	start, limit := listing.Start, listing.Limit

	// A client that presents a round must be answered from that round or not at
	// all: falling back to a fresh page would move members under the reader.
	if listing.RoundID != "" {
		view, status := a.catalogBrowse.Lookup(listing.RoundID, request, start, limit)
		if status != catalogBrowseOK {
			writeCatalogBrowseError(w, status)
			return true
		}
		a.writeCatalogBrowseView(w, r, view)
		return true
	}

	// A non-zero offset without a round belongs to a client that only sends
	// StartIndex. Serve the implicit round of this owner+query; never scan again.
	// A bounded container listing that has no implicit round yet freezes the one
	// its page needs instead of refusing the offset, because one container is
	// exactly the candidate set a fresh round holds.
	if start > 0 {
		view, status := a.catalogBrowse.LookupImplicit(request, start, limit)
		if status == catalogBrowseOK {
			a.writeCatalogBrowseView(w, r, view)
			return true
		}
		if !listing.BuildOnMiss {
			writeCatalogBrowseError(w, status)
			return true
		}
	}

	if listing.Build == nil {
		return false
	}
	items, incomplete, ok := listing.Build()
	if !ok {
		return true
	}
	// A round is read only by its owner, but a restricted user's page must not
	// carry the shared account's personal values: the block is emptied here and
	// rebuilt from this user's local record on every served page.
	stripPersonal := a.responsePrivacyMode(r) != privacyPassThrough
	snapshot, err := a.catalogBrowse.Put(request, freezeBrowseItems(items, stripPersonal), incomplete, "")
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"kind":            "catalog-browse-capacity",
			"message":         "当前列表无法建立固定浏览轮次，请稍后重试",
			"retryable":       true,
			"restartRequired": false,
		})
		return true
	}
	view, status := a.catalogBrowse.Lookup(snapshot.id, request, start, limit)
	if status != catalogBrowseOK {
		writeCatalogBrowseError(w, status)
		return true
	}
	a.writeCatalogBrowseView(w, r, view)
	return true
}

// writeCatalogBrowseView writes one frozen page after re-applying the current
// user's personal state. The overlay is the only personal stage left: the round
// itself holds no UserData.
func (a *App) writeCatalogBrowseView(w http.ResponseWriter, r *http.Request, view catalogBrowseView) {
	payload := writeCatalogBrowsePage(w, view)
	if !a.strictSanitizedUserDataItems(w, r, view.Items) {
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// serveItemsListing answers one listing request from a frozen browse round when
// rounds are available for this request, and otherwise from the historical
// build-then-paginate path (an app without an authenticated owner context, e.g.
// a minimal test app, keeps exactly the previous behaviour).
func (a *App) serveItemsListing(w http.ResponseWriter, r *http.Request, listing catalogBrowseListing) {
	if a.serveCatalogBrowseListing(w, r, listing) {
		return
	}
	items, incomplete, ok := listing.Build()
	if !ok {
		return
	}
	if !a.strictSanitizedUserDataItems(w, r, items) {
		return
	}
	payload := paginateItems(items, listing.Query)
	if incomplete {
		markIncompleteResults(w, payload)
	}
	writeJSON(w, http.StatusOK, payload)
}
