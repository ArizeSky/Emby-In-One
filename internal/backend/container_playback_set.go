package backend

// N-4 follow-up: one explicit played decision on a Series/Season.
//
// Emby stores the watched state of a container twice: on the container row and on
// every episode under it. The proxy answered the upstream call and wrote only the
// container row, while the per-episode overlay derives the container's Played flag
// and unplayed count from its episode inventory. A user who marked a whole series
// as watched therefore kept seeing every episode as unplayed — the action
// succeeded and had no visible effect (design §6.5).
//
// One user action is applied to the logical episodes the proxy can prove for that
// viewer. When that set is not provable (no inventory, stale inventory,
// unverifiable ancestry) the answer is an explicit retryable failure instead of a
// success that leaves the page showing the opposite, and the refresh queue is
// asked for the inventory the retry needs.

import (
	"net/http"
	"sort"
)

// containerPlaybackSet is the episode set one container action applies to.
type containerPlaybackSet struct {
	// Kind is empty when the target is not a Series/Season (a leaf item keeps the
	// plain one-item write).
	Kind episodeCountKind
	// Aliases is every public ID of every visible logical episode, sorted. It is
	// empty unless Result.Known is true.
	Aliases []string
	// Result is the proof that the set is the viewer's complete visible set. Only
	// a Known result may be written: a partial set would mark a container played
	// while episodes of it stay unplayed.
	Result episodeUnplayedResult
}

// containerPlaybackSetFor resolves the visible episode set of one container for
// one viewer. It performs no writes.
func (a *App) containerPlaybackSetFor(r *http.Request, reqCtx *RequestContext, userID, virtualItemID string) containerPlaybackSet {
	kind := a.containerEpisodeKindFor(r, reqCtx, userID, virtualItemID)
	if kind == "" {
		return containerPlaybackSet{}
	}
	sources, failure := a.episodeInventorySources(reqCtx, virtualItemID, kind)
	if sources == nil {
		a.enqueueContainerEpisodeRefresh(userID, virtualItemID, kind, reqCtx)
		return containerPlaybackSet{Kind: kind, Result: failure}
	}
	snapshots, failure := a.episodeInventorySnapshotSources(userID, sources)
	if snapshots == nil {
		return containerPlaybackSet{Kind: kind, Result: failure}
	}
	groups, unproven := a.episodeInventoryGroups(reqCtx, sources, snapshots, kind)
	if unproven != "" {
		return containerPlaybackSet{Kind: kind, Result: unknownEpisodeUnplayed(unproven, nil)}
	}
	aliases := make([]string, 0, len(groups))
	seen := make(map[string]struct{}, len(groups))
	for _, group := range groups {
		for _, alias := range a.groupAliases(group) {
			if _, ok := seen[alias]; ok {
				continue
			}
			seen[alias] = struct{}{}
			aliases = append(aliases, alias)
		}
	}
	sort.Strings(aliases)
	return containerPlaybackSet{Kind: kind, Aliases: aliases, Result: episodeUnplayedResult{Known: true, Total: len(groups)}}
}

// containerEpisodeKindFor reports whether the target is a Series or a Season.
//
// Three sources answer it, in increasing cost: the viewer's own watched row, the
// shared inventory (a collected series proves its own type), and one bounded
// upstream read of the item. A missing inventory is never read as "not a
// container": that would silently keep the container-only write this fix exists
// to remove.
func (a *App) containerEpisodeKindFor(r *http.Request, reqCtx *RequestContext, userID, virtualItemID string) episodeCountKind {
	if a == nil || a.IDStore == nil || virtualItemID == "" || a.EpisodeInventory == nil {
		return ""
	}
	if a.WatchStore != nil {
		if progress, err := a.WatchStore.GetProgress(userID, virtualItemID); err == nil && progress != nil {
			if kind, ok := containerEpisodeKind(progress.ItemType); ok {
				return kind
			}
		}
	}
	instance := a.IDStore.ResolveVirtualID(virtualItemID)
	if instance == nil {
		return ""
	}
	if len(a.IDStore.resourceParentIDs("season", instance.ServerID, instance.OriginalID)) > 0 {
		return episodeCountSeason
	}
	// A series' inventory is keyed by its physical ID, so a collected copy proves
	// the type without any request.
	if sources, _ := a.episodeInventorySources(reqCtx, virtualItemID, episodeCountSeries); sources != nil {
		for _, source := range sources {
			if _, found, err := a.EpisodeInventory.snapshot(source.key); err == nil && found {
				return episodeCountSeries
			}
		}
	}
	if r == nil || !a.canUseAggregatedServer(reqCtx, instance.ServerID) {
		return ""
	}
	client := a.Upstream.ClientByID(instance.ServerID)
	if client == nil || !client.IsOnline() {
		return ""
	}
	scratch := &WatchProgress{ProxyUserID: userID, VirtualItemID: virtualItemID, ServerID: instance.ServerID, OriginalItemID: instance.OriginalID}
	a.enrichWatchProgressMetadata(r, reqCtx, scratch, instance.OriginalID, instance.ServerID)
	kind, _ := containerEpisodeKind(scratch.ItemType)
	return kind
}

// enqueueContainerEpisodeRefresh asks the shared inventory for the container's
// episodes after a missing or unprovable set, so the client's retry can succeed
// without waiting for a browse.
func (a *App) enqueueContainerEpisodeRefresh(userID, virtualItemID string, kind episodeCountKind, reqCtx *RequestContext) {
	if a == nil || a.EpisodeInventory == nil {
		return
	}
	sources, failure := a.episodeInventorySources(reqCtx, virtualItemID, kind)
	if sources == nil {
		_ = failure
		return
	}
	for _, source := range sources {
		a.enqueueEpisodeInventoryRefresh(userID, source.key)
	}
}

// applyContainerPlayed writes one explicit played decision for a container.
//
// It returns true when the caller may answer success. A container whose visible
// episode set cannot be proven returns false with a retryable error already
// written: the container row is deliberately not written either, because it is
// derived from the episodes and a half-applied action is exactly the state this
// fix removes.
func (a *App) applyContainerPlayed(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext, userID, virtualItemID string, played bool) bool {
	if a.WatchStore == nil {
		return true
	}
	set := a.containerPlaybackSetFor(r, reqCtx, userID, virtualItemID)
	if set.Kind == "" {
		if err := a.WatchStore.MarkPlayed(userID, virtualItemID, played); err != nil && a.Logger != nil {
			a.Logger.Warnf("WatchStore MarkPlayed error: %s", redactURLInError(err))
		}
		return true
	}
	if !set.Result.Known {
		if a.Logger != nil {
			a.Logger.Warnf("mark-played on %s (%s) needs a provable episode set: %s", virtualItemID, set.Kind, set.Result.Reason)
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"message":   "the episode set of this container is not verified yet; retry the request",
			"kind":      "watch-container-write-failed",
			"retryable": true,
		})
		return false
	}
	aliases := append(append([]string(nil), set.Aliases...), a.IDStore.AliasVirtualIDs(virtualItemID)...)
	if err := a.WatchStore.MarkPlayedAliases(userID, aliases, played); err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("WatchStore MarkPlayed container error: %s", redactURLInError(err))
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"message":   "the container played state could not be stored; retry the request",
			"kind":      "watch-container-write-failed",
			"retryable": true,
		})
		return false
	}
	return true
}
