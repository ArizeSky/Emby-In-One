package backend

// B-1 wiring between the session-event handlers and the per-item progress
// owner.
//
// The tracker and its attempt state machine live in progress_owner.go. This
// file is the App-facing layer the handlers use:
//
//   - a started event reserves its admission order *before* the upstream
//     request is sent (admitSessionStart) and turns it into a start order only
//     when the upstream accepted the start or its outcome is unknown but
//     delivered (confirmSessionStart); a refused start releases its place
//     (abortSessionStart) and confirms nothing;
//   - every local progress write goes through one commit that runs the
//     ownership check, the WatchStore write and the attempt bookkeeping under
//     the tracker's single commit lock (commitSessionProgress), with all
//     forwarding and metadata work already done outside it.
//
// The concurrency slot decisions stay in PlaybackLimiter and are independent:
// a written local position is not a slot claim, and a slot claim is not a
// permission to write another item's progress (design §5.1/§5.6).

import (
	"net/http"
	"time"
)

// recordSessionToWatchStore writes one session event's position to the local
// WatchStore for non-admin users. virtualItemID is the pre-translation virtual
// ID; identity and strictAttemptID are the playback identity the event proved.
//
// Preparation (reading the stored row, the field-presence decisions and the
// metadata enrichment) happens outside the tracker's commit lock, because the
// enrichment may talk to the upstream. Only the ownership check, the store
// write and the attempt bookkeeping run inside it, so an event that a newer
// attempt superseded between preparation and commit is dropped instead of
// overwriting the new owner's position (design §5.5).
//
// Field presence governs position updates: a body that does not carry
// PositionTicks (or carries an invalid one) must not overwrite the stored
// value, while an explicit 0 is a real position — rewind-to-start and the
// end-of-playback reset both rely on it.
func (a *App) recordSessionToWatchStore(r *http.Request, virtualItemID string, body map[string]any, serverID string, kind playbackEventKind, identity playbackSessionIdentity, strictAttemptID string) bool {
	return a.recordSessionWatchProgress(r, virtualItemID, body, serverID, kind, identity, strictAttemptID, false) == progressCommitWritten
}

// recordSessionWatchProgress is the outcome-aware form of
// recordSessionToWatchStore. A stop whose local write failed has to reach the
// client as a retryable failure instead of an accepted stop, which is why the
// ignored and failed cases are distinct (design §5.5).
func (a *App) recordSessionWatchProgress(r *http.Request, virtualItemID string, body map[string]any, serverID string, kind playbackEventKind, identity playbackSessionIdentity, strictAttemptID string, retryFinal bool) progressCommitOutcome {
	finishRebuildOperation := a.IDStore.beginRebuildOperation()
	defer finishRebuildOperation()
	reqCtx := requestContextFrom(r.Context())
	userID := playbackProgressUserID(r)
	if reqCtx == nil || userID == "" {
		return progressCommitIgnored
	}
	ownerEvent := progressOwnerEvent{Kind: kind, Identity: identity, StrictAttemptID: strictAttemptID, RetryFinal: retryFinal}
	if a.WatchStore == nil || virtualItemID == "" || reqCtx.ProxyUser.Role == "admin" {
		// No local watch record is written for an admin (unchanged behaviour) or
		// without a store, but the ownership order still advances without a write.
		// That keeps the upstream-activity gate's superseded-session decision, which
		// must not depend on whether this deployment persists a watch store.
		a.commitSessionProgress(userID, virtualItemID, ownerEvent, nil)
		return progressCommitIgnored
	}

	// Read the existing record first: it is the metadata window for enrichment
	// and the "keep known values" fallback. A read error is not "no record" —
	// skip the enrichment decision on failure rather than treating the item as
	// unseen.
	existing, progressErr := a.WatchStore.GetProgress(userID, virtualItemID)
	if progressErr != nil && a.Logger != nil {
		a.Logger.Warnf("WatchStore progress read error: %s", redactURLInError(progressErr))
	}

	update := &sessionWatchUpdate{
		userID:        userID,
		virtualItemID: virtualItemID,
		serverID:      serverID,
		isStopped:     kind == playbackEventStopped,
	}
	update.originalItemID, _ = body["ItemId"].(string)
	if positionRaw, ok := numericInt64(body["PositionTicks"]); ok && positionRaw >= 0 {
		update.position = &positionRaw
	}
	if runtimeRaw, ok := numericInt64(body["RunTimeTicks"]); ok && runtimeRaw >= 0 {
		update.runtime = &runtimeRaw
	}

	// Enrich with item metadata if not already stored. The upstream request must
	// stay outside the commit lock, so it fills a scratch record and the commit
	// reuses only the metadata fields.
	if !retryFinal && a.watchMetadataNeedsRefresh(existing, serverID, update.originalItemID) {
		scratch := &WatchProgress{ProxyUserID: userID, VirtualItemID: virtualItemID, ServerID: update.serverID, OriginalItemID: update.originalItemID}
		if existing != nil {
			scratch.PositionTicks, scratch.RuntimeTicks = existing.PositionTicks, existing.RuntimeTicks
		}
		if update.position != nil {
			scratch.PositionTicks = *update.position
		}
		if update.runtime != nil {
			scratch.RuntimeTicks = *update.runtime
		}
		a.enrichWatchProgressMetadata(r, reqCtx, scratch, update.originalItemID, serverID)
		update.enrichment = scratch
	}

	ownerEvent.Update = update
	return a.commitSessionProgressOutcome(userID, virtualItemID, ownerEvent, func(aliases []string, update *sessionWatchUpdate) bool {
		return a.applyPreparedWatchProgress(update, aliases)
	})
}

// sessionWatchUpdate is one prepared local progress write. It carries what the
// event itself proved plus the metadata discovered outside the commit lock; the
// stored row is read again inside the lock, so a position the event does not
// carry is never taken from a stale read.
type sessionWatchUpdate struct {
	userID         string
	virtualItemID  string
	serverID       string
	originalItemID string
	position       *int64
	runtime        *int64
	isStopped      bool
	enrichment     *WatchProgress
}

// applyPreparedWatchProgress performs the store write under the tracker's commit
// lock. It never performs network, metadata or image work.
func (a *App) applyPreparedWatchProgress(update *sessionWatchUpdate, aliases []string) bool {
	if a.WatchStore == nil {
		return false
	}
	existing, err := a.WatchStore.GetProgress(update.userID, update.virtualItemID)
	if err != nil && a.Logger != nil {
		a.Logger.Warnf("WatchStore progress read error: %s", redactURLInError(err))
	}
	p := &WatchProgress{
		ProxyUserID:    update.userID,
		VirtualItemID:  update.virtualItemID,
		ServerID:       update.serverID,
		OriginalItemID: update.originalItemID,
	}
	if existing != nil {
		p.PositionTicks, p.RuntimeTicks = existing.PositionTicks, existing.RuntimeTicks
		if p.ServerID == "" {
			p.ServerID = existing.ServerID
		}
		if p.OriginalItemID == "" {
			p.OriginalItemID = existing.OriginalItemID
		}
	}
	if update.position != nil {
		p.PositionTicks = *update.position
	}
	if update.runtime != nil {
		p.RuntimeTicks = *update.runtime
	}
	if enrichment := update.enrichment; enrichment != nil {
		p.ItemType = enrichment.ItemType
		p.Name = enrichment.Name
		p.ProductionYear = enrichment.ProductionYear
		p.ProviderTmdb = enrichment.ProviderTmdb
		p.SeriesName = enrichment.SeriesName
		p.SeriesOriginalID = enrichment.SeriesOriginalID
		p.SeriesVirtualID = enrichment.SeriesVirtualID
		p.ParentIndexNumber = enrichment.ParentIndexNumber
		p.IndexNumber = enrichment.IndexNumber
		if p.RuntimeTicks == 0 {
			p.RuntimeTicks = enrichment.RuntimeTicks
		}
	}

	// Auto-mark played if stopped near end (>= 90% of runtime). The rule only
	// applies to data the event actually carries either directly or via the
	// existing record; a stop without any position keeps what is stored.
	if update.isStopped && p.RuntimeTicks > 0 && p.PositionTicks > 0 {
		ratio := float64(p.PositionTicks) / float64(p.RuntimeTicks)
		if ratio >= 0.90 {
			p.Played = true
			p.PositionTicks = 0
		}
	}

	if err := a.WatchStore.recordProgressWithAliases(p, aliases); err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("WatchStore record error: %s", redactURLInError(err))
		}
		return false
	}
	return true
}

// newSessionEventTracker constructs the local progress-owner registry. The name
// is historical: App.sessionEvents holds the tracker (server.go), and the field
// and constructor keep their names so the App field and the upstream-activity
// gate do not change identity.
func newSessionEventTracker() *progressOwnerTracker {
	return &progressOwnerTracker{
		attempts: map[progressAttemptID]*progressAttempt{},
		items:    map[progressItemKey]*progressItemState{},
		now:      time.Now,
	}
}

// playbackProgressUserID returns the local user whose progress state the request
// belongs to. Admins have no local watch record, but their events still take part
// in the ownership order so the upstream-activity gate can reject a superseded
// session exactly as it did before B-1; recordSessionToWatchStore only skips the
// store write for them.
func playbackProgressUserID(r *http.Request) string {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return ""
	}
	return reqCtx.ProxyUser.UserID
}

// admitSessionStart reserves the admission order of a Started event. It runs
// after the identity, permission and attribution checks and before the upstream
// request, so ownership follows the order in which the proxy accepted the start
// requests (design §5.2). A refused admission is reported as
// progress-owner-capacity and simply means this start cannot become the item's
// progress owner; the event itself keeps its existing upstream and HTTP
// behaviour.
func (a *App) admitSessionStart(r *http.Request, virtualItemID string, identity playbackSessionIdentity, strictAttemptID string) progressAdmission {
	if a == nil || a.sessionEvents == nil || virtualItemID == "" {
		return progressAdmission{}
	}
	userID := playbackProgressUserID(r)
	if userID == "" {
		return progressAdmission{}
	}
	admission := a.sessionEvents.AdmitStart(userID, virtualItemID, identity, strictAttemptID)
	if admission.refused && a.Logger != nil && a.noticeThrottle.allow("progress-owner-capacity") {
		// Capacity exhaustion is a silent progress-loss mode: keep it visible at
		// WARN, throttled so a high-churn deployment cannot flood the log.
		a.Logger.Warnf("progress-owner-capacity: no free progress-owner slot; the start keeps its slot and upstream behaviour but owns no local progress")
	}
	return admission
}

// confirmSessionStart confirms a started event whose upstream request was
// accepted (2xx) or whose outcome is unknown but delivered (transport failure).
// The attempt's start order becomes its admission order, which is what makes a
// late answer of an older start unable to take the item from a newer one.
func (a *App) confirmSessionStart(admission progressAdmission) {
	if a == nil || a.sessionEvents == nil {
		return
	}
	a.sessionEvents.ConfirmStart(admission)
}

// abortSessionStart releases the registry place of a start that never happened
// upstream (explicit refusal or preparation failure). The attempt confirms no
// start order, so it cannot own local progress.
func (a *App) abortSessionStart(admission progressAdmission) {
	if a == nil || a.sessionEvents == nil {
		return
	}
	a.sessionEvents.AbortStart(admission)
}

// commitSessionProgress runs one local progress commit through the tracker's
// single commit lock. write must only perform the WatchStore write: forwarding,
// metadata enrichment and every other slow operation happen before this call.
//
// It returns true when the event owned the item's progress and the write
// succeeded. When the tracker is absent (a minimal App) the write keeps the
// historical receive-order behaviour.
func (a *App) commitSessionProgress(userID, itemID string, ev progressOwnerEvent, write func() bool) bool {
	if write == nil {
		return a.commitSessionProgressOutcome(userID, itemID, ev, nil) == progressCommitWritten
	}
	return a.commitSessionProgressOutcome(userID, itemID, ev, func([]string, *sessionWatchUpdate) bool { return write() }) == progressCommitWritten
}

// commitSessionProgressOutcome is the outcome-aware form of
// commitSessionProgress. It reports whether the event owned the item's progress
// and whether the store write succeeded, and reports the tracker's own refusals
// (capacity) and drops (bounded final-position retry) on the way.
func (a *App) commitSessionProgressOutcome(userID, itemID string, ev progressOwnerEvent, write func([]string, *sessionWatchUpdate) bool) progressCommitOutcome {
	if a == nil || a.sessionEvents == nil || userID == "" || itemID == "" {
		if write == nil || write(nil, ev.Update) {
			return progressCommitWritten
		}
		return progressCommitWriteFailed
	}
	refused := a.sessionEvents.capacityRefusals()
	abandoned := a.sessionEvents.finalWriteAbandons()
	outcome := a.sessionEvents.withCommitAliases(userID, itemID, ev, write)
	if a.Logger != nil {
		if a.sessionEvents.capacityRefusals() != refused && a.noticeThrottle.allow("progress-owner-capacity") {
			a.Logger.Warnf("progress-owner-capacity: no free progress-owner slot; the event keeps its upstream behaviour but owns no local progress")
		}
		if a.sessionEvents.finalWriteAbandons() != abandoned {
			a.Logger.Warnf("progress-final-abandoned: the final position of item %s was not stored after %d attempts", itemID, maxFinalWriteAttempts)
		}
	}
	return outcome
}
