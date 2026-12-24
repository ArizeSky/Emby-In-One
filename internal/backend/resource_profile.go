package backend

import "context"

const (
	standardProfile = "standard"
	lowProfile      = "low"
)

// Resolved once per App. A live settings edit only changes the next startup.
type resourceProfile struct {
	scan, localScan, shows, fanout         int
	snapshotEntries, browseEntries, builds int
	snapshotBytes, browseBytes             int64
	latestEntries                          int
	latestBytes                            int64
	images, display                        int
	stageBytes                             int64
	refreshers, queue                      int
	sqlitePragmas                          string
	compressBrowse                         bool
}

func profileFor(name string) resourceProfile {
	if name == lowProfile {
		return resourceProfile{
			scan: 2000, localScan: 2000, shows: 4, fanout: 3,
			snapshotEntries: 32, snapshotBytes: 32 << 20,
			browseEntries: 16, browseBytes: 16 << 20, builds: 1, compressBrowse: true,
			latestEntries: 32, latestBytes: 4 << 20,
			images: 20000, display: 20000,
			stageBytes: 2 << 20, refreshers: 1, queue: 16,
			sqlitePragmas: "PRAGMA cache_size=-4096; PRAGMA temp_store=DEFAULT;",
		}
	}
	return resourceProfile{
		scan: mergedItemsScanLimit, localScan: localFilterScanLimit, shows: showConcurrentRequests,
		snapshotEntries: catalogSnapshotMaxEntries, snapshotBytes: catalogSnapshotMaxBytes,
		browseEntries: catalogBrowseMaxEntries, browseBytes: catalogBrowseMaxBytes, builds: catalogBrowseMaxConcurrentBuilds,
		latestEntries: latestLibraryMaxEntries, latestBytes: latestLibraryMaxBytes,
		images: imageSourceMaxEntries, display: displaySourceMaxEntries,
		stageBytes: episodeInventoryStageBytes, refreshers: episodeInventoryRefreshConcurrency, queue: episodeInventoryRefreshQueueLimit,
	}
}

func (a *App) limits() resourceProfile {
	if a == nil || a.profile.scan == 0 {
		return profileFor(standardProfile)
	}
	return a.profile
}

func (a *App) initResourceLimits(p resourceProfile) {
	a.profile = p
	a.catalogSnapshots.maxEntries, a.catalogSnapshots.maxBytes = p.snapshotEntries, p.snapshotBytes
	a.latestLibrary.maxEntries, a.latestLibrary.maxBytes = p.latestEntries, p.latestBytes
	a.catalogBrowse.maxEntries, a.catalogBrowse.maxBytes = p.browseEntries, p.browseBytes
	a.catalogBrowse.builds.maxBuilds = p.builds
	a.catalogBrowse.compressBlocks = p.compressBrowse
	if p.fanout > 0 {
		a.catalogSlots = make(chan struct{}, p.fanout)
		a.stalledSlot = make(chan struct{}, 1)
	}
}

// Share a ceiling across simultaneous catalog requests, including late drains.
// Waiting consumes the original caller's budget; never start expired work.
func (a *App) takeCatalogSlot(ctx context.Context) bool {
	select {
	case a.catalogSlots <- struct{}{}:
		if ctx.Err() == nil {
			return true
		}
		<-a.catalogSlots
	case <-ctx.Done():
	}
	return false
}
