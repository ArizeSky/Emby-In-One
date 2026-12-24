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
	"strings"
	"time"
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
	kind, verified := a.containerEpisodeKindFor(r, reqCtx, userID, virtualItemID)
	if !verified {
		return containerPlaybackSet{Result: unknownEpisodeUnplayed("item-type-unconfirmed", nil)}
	}
	if kind == "" {
		return containerPlaybackSet{Result: episodeUnplayedResult{Known: true}}
	}
	groups, proof := a.proveEpisodeInventoryGroups(r.Context(), reqCtx, userID, virtualItemID, kind)
	if !proof.Known {
		return containerPlaybackSet{Kind: kind, Result: proof}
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
	return containerPlaybackSet{Kind: kind, Aliases: aliases, Result: proof}
}

// containerEpisodeKindFor distinguishes a verified leaf from an item whose
// type is unknown. Containers can also be identified by inventory or season ownership.
func (a *App) containerEpisodeKindFor(r *http.Request, reqCtx *RequestContext, userID, virtualItemID string) (episodeCountKind, bool) {
	if a == nil || a.IDStore == nil || virtualItemID == "" {
		return "", false
	}
	if a.WatchStore != nil {
		if progress, err := a.WatchStore.GetProgress(userID, virtualItemID); err == nil && progress != nil && progress.ItemType != "" {
			kind, _ := containerEpisodeKind(progress.ItemType)
			return kind, true
		}
	}
	for _, instance := range a.IDStore.PhysicalInstances(virtualItemID) {
		if !a.episodeInventoryServerUsable(reqCtx, instance.ServerID) {
			continue
		}
		if len(a.IDStore.resourceParentIDs("season", instance.ServerID, instance.OriginalID)) > 0 {
			return episodeCountSeason, true
		}
		if a.EpisodeInventory != nil {
			if source, _ := a.episodeInventorySourceFor(instance.ServerID, instance.OriginalID); source != nil {
				if _, found, err := a.EpisodeInventory.head(source.key); err == nil && found {
					return episodeCountSeries, true
				}
			}
		}
	}
	resolved, status := a.resolveRouteForRequest(reqCtx, virtualItemID)
	if status != 0 {
		return "", false
	}
	scratch := &WatchProgress{ProxyUserID: userID, VirtualItemID: virtualItemID, ServerID: resolved.ServerID, OriginalItemID: resolved.OriginalID}
	a.enrichWatchProgressMetadata(r, reqCtx, scratch, resolved.OriginalID, resolved.ServerID)
	kind, _ := containerEpisodeKind(scratch.ItemType)
	return kind, strings.TrimSpace(scratch.ItemType) != ""
}

// verifyContainerPlayed checks the set before forwarding an explicit change.
func (a *App) verifyContainerPlayed(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext, userID, virtualItemID string) (containerPlaybackSet, bool) {
	set := a.containerPlaybackSetFor(r, reqCtx, userID, virtualItemID)
	if set.Result.Known {
		return set, true
	}
	if a.Logger != nil {
		a.Logger.Warnf("mark-played on %s (%s) needs a provable episode set: %s", virtualItemID, set.Kind, set.Result.Reason)
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{
		"message":   "the media type or episode set is not verified yet; retry the request",
		"kind":      "watch-container-write-failed",
		"retryable": true,
	})
	return set, false
}

// applyContainerPlayed persists the verified decision after the upstream accepts it.
//
// It is the single local-persistence point of one played-state operation: every
// entry point (POST /Users/{id}/Items/{item}/UserData and the PlayedItems
// compatibility routes) calls it exactly once, after the effective upstream write
// was accepted. datePlayed carries an explicit client-reported playback date when
// the request names one; a zero time keeps the store's receive clock. The write
// covers the verified visible episode set of a container and the alias family of
// the addressed item, so a client holding another alias sees the same decision.
func (a *App) applyContainerPlayed(w http.ResponseWriter, userID, virtualItemID string, played bool, set containerPlaybackSet, datePlayed time.Time) bool {
	finishRebuildOperation := a.IDStore.beginRebuildOperation()
	defer finishRebuildOperation()
	var err error
	if set.Kind == "" {
		err = a.WatchStore.MarkPlayedAt(userID, virtualItemID, played, datePlayed)
	} else {
		aliases := append(set.Aliases, a.IDStore.AliasVirtualIDs(virtualItemID)...)
		err = a.WatchStore.MarkPlayedAliasesAt(userID, aliases, played, datePlayed)
	}
	if err == nil {
		return true
	}
	if a.Logger != nil {
		a.Logger.Warnf("WatchStore MarkPlayed error: %s", redactURLInError(err))
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{
		"message":   "the played state could not be stored; retry the request",
		"kind":      "watch-container-write-failed",
		"retryable": true,
	})
	return false
}
