package backend

// HTTP surface of the watch party MVP: `/eio/watch/v1`.
//
// The routes are ordinary authenticated EIO endpoints: withContext resolves the
// local token, its live grants and the parental policy, and every response is
// private no-store. Creating a room validates the exact physical source behind
// a virtual media source (grant, hidden library, parental policy, runtime) and
// freezes it; nothing physical or credential-like is ever echoed back.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	watchRoomAPIPrefix = "/eio/watch/v1"
	// watchRoomAncestryTimeout bounds the library-visibility ancestor read. The
	// data decorates room creation only; a slow upstream must not make the
	// endpoint hang.
	watchRoomAncestryTimeout = 3 * time.Second
)

type watchRoomCreateBody struct {
	ItemID        string `json:"itemId"`
	MediaSourceID string `json:"mediaSourceId"`
	PositionTicks int64  `json:"positionTicks"`
}

type watchRoomJoinBody struct {
	Invite string `json:"invite"`
}

type watchRoomReadyBody struct {
	SourceEpoch uint64 `json:"sourceEpoch"`
	AttemptID   string `json:"attemptId"`
	Ready       bool   `json:"ready"`
}

type watchRoomCommandBody struct {
	ExpectedRevision uint64 `json:"expectedRevision"`
	CommandID        string `json:"commandId"`
	Action           string `json:"action"`
	PositionTicks    int64  `json:"positionTicks"`
}

func (a *App) registerWatchRoomRoutes(mux *http.ServeMux) {
	prefix := watchRoomAPIPrefix
	mux.HandleFunc("GET "+prefix+"/Clock", a.withContext(a.requireAuth(a.watchRoomRoute(a.handleWatchRoomClock))))
	mux.HandleFunc("POST "+prefix+"/Rooms", a.withContext(a.requireAuth(a.watchRoomRoute(a.handleWatchRoomCreate))))
	mux.HandleFunc("POST "+prefix+"/Rooms/{roomID}/Join", a.withContext(a.requireAuth(a.watchRoomRoute(a.handleWatchRoomJoin))))
	mux.HandleFunc("GET "+prefix+"/Rooms/{roomID}", a.withContext(a.requireAuth(a.watchRoomRoute(a.handleWatchRoomGet))))
	mux.HandleFunc("GET "+prefix+"/Rooms/{roomID}/Events", a.withContext(a.requireAuth(a.watchRoomRoute(a.handleWatchRoomEvents))))
	mux.HandleFunc("POST "+prefix+"/Rooms/{roomID}/Ready", a.withContext(a.requireAuth(a.watchRoomRoute(a.handleWatchRoomReady))))
	mux.HandleFunc("POST "+prefix+"/Rooms/{roomID}/Commands", a.withContext(a.requireAuth(a.watchRoomRoute(a.handleWatchRoomCommands))))
	mux.HandleFunc("POST "+prefix+"/Rooms/{roomID}/Leave", a.withContext(a.requireAuth(a.watchRoomRoute(a.handleWatchRoomLeave))))
	mux.HandleFunc("DELETE "+prefix+"/Rooms/{roomID}", a.withContext(a.requireAuth(a.watchRoomRoute(a.handleWatchRoomClose))))
	// Unknown watch routes must not fall through to the legacy proxy.
	mux.HandleFunc(prefix+"/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		writeWatchRoomError(w, http.StatusNotFound, "watch-room-not-found", "房间不存在")
	})
}

// watchRoomRoute applies the endpoint-independent response policy: the feature
// switch is re-read per request (disabling closes every live room through the
// store ticker) and no response is cacheable.
func (a *App) watchRoomRoute(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if !a.watchRoomsEnabled() || a.WatchRooms == nil {
			writeWatchRoomError(w, http.StatusNotFound, "watch-room-disabled", "一起看未启用")
			return
		}
		next(w, r)
	}
}

func writeWatchRoomError(w http.ResponseWriter, status int, kind, message string) {
	writeJSON(w, status, map[string]any{"kind": kind, "message": message})
}

// writeWatchRoomStoreError maps store sentinels to the stable HTTP contract. The
// not-found family is deliberately indistinguishable: an unknown room and a
// room the caller may not see answer identically.
func (a *App) writeWatchRoomStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errWatchRoomDisabled):
		writeWatchRoomError(w, http.StatusNotFound, "watch-room-disabled", "一起看未启用")
	case errors.Is(err, errWatchRoomNotFound):
		writeWatchRoomError(w, http.StatusNotFound, "watch-room-not-found", "房间不存在或无权访问")
	case errors.Is(err, errWatchRoomInviteInvalid):
		writeWatchRoomError(w, http.StatusNotFound, "watch-room-invite-invalid", "房间不存在或邀请已失效")
	case errors.Is(err, errWatchRoomCapacity):
		writeWatchRoomError(w, http.StatusServiceUnavailable, "watch-room-capacity", "房间容量已满，请稍后重试")
	case errors.Is(err, errWatchRoomMemberCapacity):
		writeWatchRoomError(w, http.StatusConflict, "watch-room-member-capacity", "房间人数已满")
	case errors.Is(err, errWatchRoomAlreadyInRoom):
		writeWatchRoomError(w, http.StatusConflict, "watch-room-account-in-room", "当前账号已在另一个房间中")
	case errors.Is(err, errWatchRoomStaleRevision):
		writeWatchRoomError(w, http.StatusConflict, "watch-room-stale-revision", "房间状态已更新，请重试")
	case errors.Is(err, errWatchRoomStaleSource):
		writeWatchRoomError(w, http.StatusConflict, "watch-room-stale-source", "播放源已更新，请重新准备")
	case errors.Is(err, errWatchRoomCommandConflict):
		writeWatchRoomError(w, http.StatusConflict, "watch-room-command-conflict", "命令编号已被不同的操作占用")
	case errors.Is(err, errWatchRoomMemberNotReady):
		writeWatchRoomError(w, http.StatusConflict, "watch-room-member-not-ready", "仍有成员未准备")
	case errors.Is(err, errWatchRoomHostOnly):
		writeWatchRoomError(w, http.StatusForbidden, "watch-room-host-only", "只有房主可以执行该操作")
	case errors.Is(err, errWatchRoomSourceInvalid):
		writeWatchRoomError(w, http.StatusBadRequest, "watch-room-source-invalid", "指定的媒体源无效")
	case errors.Is(err, watchRoomClosedError):
		writeWatchRoomError(w, http.StatusConflict, "watch-room-closed", "房间已关闭")
	default:
		writeWatchRoomError(w, http.StatusInternalServerError, "watch-room-failed", "房间操作失败")
	}
}

// watchRoomClosedError is written directly by handlers when the store reports a
// room that is currently closing.
var watchRoomClosedError = errors.New("watch room: closed")

// handleWatchRoomClock answers the authenticated calibration endpoint. The boot
// ID lets a client discard samples from a previous process.
func (a *App) handleWatchRoomClock(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"serverTimeMs": a.WatchRooms.nowMs(),
		"bootId":       a.WatchRooms.BootID(),
	})
}

// handleWatchRoomCreate creates a room for one frozen source. All upstream IO
// (item read, hidden-library ancestry, parental confirmation) happens before the
// store insert, and the store re-checks capacity/per-account atomically.
func (a *App) handleWatchRoomCreate(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	identity := a.watchRoomIdentityFor(reqCtx)
	if identity.UserID == "" {
		writeWatchRoomError(w, http.StatusUnauthorized, "watch-room-auth-required", "需要登录")
		return
	}
	var body watchRoomCreateBody
	if err := decodeJSONBody(r, &body); err != nil {
		writeWatchRoomError(w, http.StatusBadRequest, "watch-room-invalid-request", "请求内容无效")
		return
	}
	body.ItemID = strings.TrimSpace(body.ItemID)
	body.MediaSourceID = strings.TrimSpace(body.MediaSourceID)
	if body.ItemID == "" || body.MediaSourceID == "" {
		writeWatchRoomError(w, http.StatusBadRequest, "watch-room-invalid-request", "缺少条目或媒体源")
		return
	}
	identity.policy = a.watchRoomPolicy(reqCtx, a.parentalSessionFor(r))
	source, status, kind, message := a.resolveWatchRoomSource(r, reqCtx, body.ItemID, body.MediaSourceID)
	if status != 0 {
		writeWatchRoomError(w, status, kind, message)
		return
	}
	result, err := a.WatchRooms.Create(identity, source, body.PositionTicks)
	if err != nil {
		a.writeWatchRoomStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"roomId":            result.RoomID,
		"bootId":            result.BootID,
		"memberId":          result.MemberID,
		"invite":            result.Invite,
		"inviteExpiresAtMs": result.InviteExpiresAtMs,
		"snapshot":          result.Snapshot,
	})
}

// resolveWatchRoomSource turns the virtual item + media source into the frozen
// physical source: ownership, grants, online instance, hidden library, parental
// policy and a bounded runtime. Every failure is fail-closed.
func (a *App) resolveWatchRoomSource(r *http.Request, reqCtx *RequestContext, itemID, mediaSourceID string) (watchRoomSource, int, string, string) {
	if a.IDStore == nil || a.Upstream == nil {
		return watchRoomSource{}, http.StatusServiceUnavailable, "watch-room-unavailable", "一起看暂不可用"
	}
	source := a.IDStore.ResolveVirtualID(mediaSourceID)
	if source == nil || source.ServerID == "" {
		return watchRoomSource{}, http.StatusBadRequest, "watch-room-source-invalid", "指定的媒体源无效"
	}
	originalItemID, ok := a.IDStore.ResourceItem(itemID, source, "source")
	if !ok || originalItemID == "" {
		return watchRoomSource{}, http.StatusBadRequest, "watch-room-source-invalid", "媒体源不属于该条目"
	}
	if !a.canUseAggregatedServer(reqCtx, source.ServerID) {
		return watchRoomSource{}, http.StatusForbidden, "watch-room-source-forbidden", "该版本对当前账号不可用"
	}
	client := a.Upstream.ClientByID(source.ServerID)
	if client == nil || !client.IsOnline() {
		return watchRoomSource{}, http.StatusServiceUnavailable, "watch-room-source-unavailable", "该版本暂时不可用，请稍后重试"
	}
	if hidden, err := a.watchRoomSourceHidden(r, reqCtx, client, originalItemID); err != nil {
		return watchRoomSource{}, http.StatusBadGateway, "watch-room-library-unverified", "暂时无法确认片库可见性，请稍后重试"
	} else if hidden {
		return watchRoomSource{}, http.StatusForbidden, "watch-room-source-forbidden", "该内容所在的片库已隐藏"
	}
	meta, err := a.fetchWatchRoomItem(r, reqCtx, client, originalItemID)
	if err != nil {
		return watchRoomSource{}, http.StatusBadGateway, "watch-room-item-unavailable", "暂时无法读取条目信息，请稍后重试"
	}
	if s := a.parentalSessionFor(r); s.restricted() {
		switch decision := a.decideConfirmedItem(r, s, client, meta); decision {
		case parentalDeny:
			return watchRoomSource{}, http.StatusForbidden, "watch-room-parental-denied", "内容受家长控制限制"
		case parentalUnconfirmed:
			return watchRoomSource{}, http.StatusBadGateway, "watch-room-rating-unconfirmed", "暂时无法确认内容分级，请稍后重试"
		}
	}
	runtimeTicks, _ := numericInt64(meta["RunTimeTicks"])
	if runtimeTicks <= 0 {
		return watchRoomSource{}, http.StatusBadRequest, "watch-room-source-invalid", "该媒体源没有可用的时长信息"
	}
	if runtimeTicks > watchRoomMaxRuntimeTicks {
		runtimeTicks = watchRoomMaxRuntimeTicks
	}
	mediaSourceName := watchRoomMediaSourceName(meta, source.OriginalID)
	if mediaSourceName == "" {
		return watchRoomSource{}, http.StatusBadRequest, "watch-room-source-invalid", "该媒体源已不属于此条目，请刷新后重试"
	}
	itemName, _ := meta["Name"].(string)
	if len([]rune(itemName)) > 200 {
		itemName = string([]rune(itemName)[:200])
	}
	return watchRoomSource{
		VirtualItemID:        itemID,
		VirtualMediaSourceID: mediaSourceID,
		ServerID:             source.ServerID,
		OriginalItemID:       originalItemID,
		OriginalSourceID:     source.OriginalID,
		RuntimeTicks:         runtimeTicks,
		ItemName:             itemName,
		MediaSourceName:      mediaSourceName,
	}, 0, "", ""
}

// watchRoomMediaSourceName verifies that the upstream item still lists the
// frozen physical source and returns its display name. An empty result means the
// source is stale (the upstream changed its versions).
func watchRoomMediaSourceName(meta map[string]any, originalSourceID string) string {
	for _, source := range asItems(map[string]any{"Items": meta["MediaSources"]}) {
		if playbackStringField(source, "Id") != originalSourceID {
			continue
		}
		if name := playbackStringField(source, "Name"); name != "" {
			return name
		}
		return "默认版本"
	}
	return ""
}

// fetchWatchRoomItem reads the one item the room will play. The field list is
// fixed: rating fields for the parental decision plus the runtime and the
// current media source list.
func (a *App) fetchWatchRoomItem(r *http.Request, reqCtx *RequestContext, client *UpstreamClient, originalItemID string) (map[string]any, error) {
	query := url.Values{}
	setQueryValue(query, "Fields", "RunTimeTicks,MediaSources,Name,Type,OfficialRating,CustomRating,SeriesId,SeasonId,ParentId")
	payload, err := client.RequestJSON(r.Context(), reqCtx, a.Identity,
		http.MethodGet, "/Users/"+client.clientUserID()+"/Items/"+url.PathEscape(originalItemID), query, nil)
	if err != nil {
		return nil, err
	}
	item, ok := payload.(map[string]any)
	if !ok {
		return nil, errors.New("watch room: item payload shape")
	}
	return item, nil
}

// watchRoomSourceHidden reports whether the item lives in a library the current
// account hides. The item DTO carries no LibraryId, so the ancestry chain is the
// only proof; an unreadable chain fails closed.
func (a *App) watchRoomSourceHidden(r *http.Request, reqCtx *RequestContext, client *UpstreamClient, originalItemID string) (bool, error) {
	hidden := a.hiddenLibrariesFor(reqCtx)
	libraries := hidden[client.ID]
	if len(libraries) == 0 {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), watchRoomAncestryTimeout)
	defer cancel()
	query := url.Values{}
	setQueryValue(query, "UserId", client.clientUserID())
	payload, err := client.RequestJSON(ctx, reqCtx, a.Identity,
		http.MethodGet, "/Items/"+url.PathEscape(originalItemID)+"/Ancestors", query, nil)
	if err != nil {
		return false, err
	}
	ids := episodeLibraryIDsFromAncestors(payload)
	if len(ids) == 0 {
		return false, errors.New("watch room: library ancestry unverified")
	}
	for _, id := range ids {
		if _, ok := libraries[id]; ok {
			return true, nil
		}
	}
	return false, nil
}

func (a *App) handleWatchRoomJoin(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	identity := a.watchRoomIdentityFor(reqCtx)
	if identity.UserID == "" {
		writeWatchRoomError(w, http.StatusUnauthorized, "watch-room-auth-required", "需要登录")
		return
	}
	var body watchRoomJoinBody
	if err := decodeJSONBody(r, &body); err != nil {
		writeWatchRoomError(w, http.StatusBadRequest, "watch-room-invalid-request", "请求内容无效")
		return
	}
	invite := strings.TrimSpace(body.Invite)
	roomID := r.PathValue("roomID")
	joinCtx, err := a.WatchRooms.JoinContext(roomID, invite, identity)
	if err != nil {
		a.writeWatchRoomStoreError(w, err)
		return
	}
	// A joining account must be able to reach the very same frozen source. The
	// check happens before the seat is consumed; the source epoch captured in
	// JoinContext makes a source change during the IO a stale-source conflict.
	if joinCtx.AlreadyMember && a.watchRoomAccessRevoked(r, reqCtx, identity) {
		a.writeWatchRoomStoreError(w, errWatchRoomNotFound)
		return
	}
	if !joinCtx.AlreadyMember {
		identity.policy = a.watchRoomPolicy(reqCtx, a.parentalSessionFor(r))
		if status, kind, message := a.validateWatchRoomGuestSource(r, reqCtx, joinCtx.Source); status != 0 {
			writeWatchRoomError(w, status, kind, message)
			return
		}
	}
	result, err := a.WatchRooms.Join(roomID, invite, identity, joinCtx.SourceEpoch)
	if err != nil {
		a.writeWatchRoomStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"roomId":   result.RoomID,
		"memberId": result.MemberID,
		"snapshot": result.Snapshot,
	})
}

// validateWatchRoomGuestSource re-checks the joining account's own grants,
// hidden libraries and parental policy for the room's frozen source. Nothing
// physical is read from the joining client; the server re-derives it.
func (a *App) validateWatchRoomGuestSource(r *http.Request, reqCtx *RequestContext, source watchRoomSource) (int, string, string) {
	if !a.canUseAggregatedServer(reqCtx, source.ServerID) {
		return http.StatusForbidden, "watch-room-source-forbidden", "该版本对当前账号不可用"
	}
	client := a.Upstream.ClientByID(source.ServerID)
	if client == nil || !client.IsOnline() {
		return http.StatusServiceUnavailable, "watch-room-source-unavailable", "该版本暂时不可用，请稍后重试"
	}
	if hidden, err := a.watchRoomSourceHidden(r, reqCtx, client, source.OriginalItemID); err != nil {
		return http.StatusBadGateway, "watch-room-library-unverified", "暂时无法确认片库可见性，请稍后重试"
	} else if hidden {
		return http.StatusForbidden, "watch-room-source-forbidden", "该内容所在的片库已隐藏"
	}
	if allowed, confirmed := a.checkInstanceParentalAccess(r, client, source.OriginalItemID); !allowed {
		if !confirmed {
			return http.StatusBadGateway, "watch-room-rating-unconfirmed", "暂时无法确认内容分级，请稍后重试"
		}
		return http.StatusForbidden, "watch-room-parental-denied", "内容受家长控制限制"
	}
	return 0, "", ""
}

func (a *App) handleWatchRoomGet(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	identity := a.watchRoomIdentityFor(reqCtx)
	if a.watchRoomAccessRevoked(r, reqCtx, identity) {
		// The long-lived stream already re-checks grants/visibility on a timer; the
		// one-shot read must apply the same rule instead of serving a snapshot of a
		// source this account may no longer see (review 06b / 04 P3-3).
		writeWatchRoomError(w, http.StatusNotFound, "watch-room-not-found", "房间不存在或无权访问")
		return
	}
	snapshot, err := a.WatchRooms.Snapshot(r.PathValue("roomID"), identity)
	if err != nil {
		a.writeWatchRoomStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshot": snapshot})
}

// handleWatchRoomReady requires the caller's own strict attempt of the frozen
// source. Permission re-checks happen here, before the store's sourceEpoch CAS,
// so a late result can never confirm a stale source.
func (a *App) handleWatchRoomReady(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	identity := a.watchRoomIdentityFor(reqCtx)
	var body watchRoomReadyBody
	if err := decodeJSONBody(r, &body); err != nil {
		writeWatchRoomError(w, http.StatusBadRequest, "watch-room-invalid-request", "请求内容无效")
		return
	}
	roomID := r.PathValue("roomID")
	readyCtx, err := a.WatchRooms.ReadyContext(roomID, identity)
	if err != nil {
		a.writeWatchRoomStoreError(w, err)
		return
	}
	// Both directions carry the epoch the client acted on. A late Ready(false) for
	// an older source must not clear the readiness of the source the room moved to
	// (review W-06 backend half).
	if body.SourceEpoch != readyCtx.SourceEpoch {
		writeWatchRoomError(w, http.StatusConflict, "watch-room-stale-source", "播放源已更新，请重新准备")
		return
	}
	if body.Ready {
		if status, kind, message := a.validateWatchRoomAttempt(r, reqCtx, identity, readyCtx, body.AttemptID); status != 0 {
			writeWatchRoomError(w, status, kind, message)
			return
		}
	} else if body.AttemptID != "" {
		// A cancellation may name its attempt; when it does, prove it belongs to the
		// caller so one member cannot clear another member's readiness by guessing.
		if status, kind, message := a.validateWatchRoomAttempt(r, reqCtx, identity, readyCtx, body.AttemptID); status != 0 {
			writeWatchRoomError(w, status, kind, message)
			return
		}
	}
	snapshot, err := a.WatchRooms.SetReady(roomID, identity, readyCtx.SourceEpoch, body.AttemptID, body.Ready)
	if err != nil {
		a.writeWatchRoomStoreErrorWithSnapshot(w, r, identity, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshot": snapshot})
}

// validateWatchRoomAttempt checks one member's strict attempt against the frozen
// room source and the still-live account permissions. It returns status 0 when
// the attempt is acceptable.
func (a *App) validateWatchRoomAttempt(r *http.Request, reqCtx *RequestContext, identity watchRoomIdentity, readyCtx watchRoomReadyContext, attemptID string) (int, string, string) {
	if attemptID == "" || a.PlaybackIdentities == nil {
		return http.StatusConflict, "watch-room-attempt-invalid", "缺少有效的播放尝试"
	}
	owner := newPlaybackIdentityOwner(identity.UserID, reqCtx.ProxyToken)
	binding, err := a.PlaybackIdentities.resolve(attemptID, owner)
	if err != nil {
		return http.StatusConflict, "watch-room-attempt-invalid", "播放尝试无效或已过期"
	}
	if binding.ServerID != readyCtx.Source.ServerID ||
		binding.VirtualItemID != readyCtx.Source.VirtualItemID ||
		binding.SourceID != readyCtx.Source.OriginalSourceID {
		return http.StatusConflict, "watch-room-attempt-mismatch", "播放尝试与房间选定的版本不一致"
	}
	if !a.canUseAggregatedServer(reqCtx, binding.ServerID) {
		return http.StatusForbidden, "watch-room-source-forbidden", "该版本对当前账号不可用"
	}
	client := a.Upstream.ClientByID(binding.ServerID)
	if client == nil || !client.IsOnline() {
		return http.StatusBadGateway, "watch-room-source-unavailable", "该版本暂时不可用，请稍后重试"
	}
	allowed, confirmed := a.checkInstanceParentalAccess(r, client, readyCtx.Source.OriginalItemID)
	if !allowed {
		if !confirmed {
			return http.StatusBadGateway, "watch-room-rating-unconfirmed", "暂时无法确认内容分级，请稍后重试"
		}
		return http.StatusForbidden, "watch-room-parental-denied", "内容受家长控制限制"
	}
	return 0, "", ""
}

func (a *App) handleWatchRoomCommands(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	identity := a.watchRoomIdentityFor(reqCtx)
	var body watchRoomCommandBody
	if err := decodeJSONBody(r, &body); err != nil {
		writeWatchRoomError(w, http.StatusBadRequest, "watch-room-invalid-request", "请求内容无效")
		return
	}
	roomID := r.PathValue("roomID")
	if a.watchRoomAccessRevoked(r, reqCtx, identity) {
		// A command applies room state for everyone; a member whose access to the
		// frozen source was revoked must not keep controlling it (P3-3).
		writeWatchRoomError(w, http.StatusNotFound, "watch-room-not-found", "房间不存在或无权访问")
		return
	}
	snapshot, err := a.WatchRooms.Command(roomID, identity, body.ExpectedRevision, body.CommandID, body.Action, body.PositionTicks)
	if err != nil {
		a.writeWatchRoomStoreErrorWithSnapshot(w, r, identity, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshot": snapshot})
}

// writeWatchRoomStoreErrorWithSnapshot attaches the latest snapshot to a
// conflict response: the caller is already a member, so this is the documented
// "409 与最新快照" behaviour and never leaks state to an outsider.
func (a *App) writeWatchRoomStoreErrorWithSnapshot(w http.ResponseWriter, r *http.Request, identity watchRoomIdentity, err error) {
	payload := map[string]any{}
	switch {
	case errors.Is(err, errWatchRoomStaleRevision):
		payload = map[string]any{"kind": "watch-room-stale-revision", "message": "房间状态已更新，请重试"}
	case errors.Is(err, errWatchRoomStaleSource):
		payload = map[string]any{"kind": "watch-room-stale-source", "message": "播放源已更新，请重新准备"}
	case errors.Is(err, errWatchRoomCommandConflict):
		payload = map[string]any{"kind": "watch-room-command-conflict", "message": "命令编号已被不同的操作占用"}
	case errors.Is(err, errWatchRoomMemberNotReady):
		payload = map[string]any{"kind": "watch-room-member-not-ready", "message": "仍有成员未准备"}
	default:
		a.writeWatchRoomStoreError(w, err)
		return
	}
	status := http.StatusConflict
	if snapshot, snapErr := a.WatchRooms.Snapshot(r.PathValue("roomID"), identity); snapErr == nil {
		payload["snapshot"] = snapshot
	}
	writeJSON(w, status, payload)
}

func (a *App) handleWatchRoomLeave(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	identity := a.watchRoomIdentityFor(reqCtx)
	if err := a.WatchRooms.RemoveMember(r.PathValue("roomID"), identity); err != nil {
		// Leave is idempotent: a room that is already gone is a successful leave.
		if errors.Is(err, errWatchRoomNotFound) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		a.writeWatchRoomStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleWatchRoomClose(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	identity := a.watchRoomIdentityFor(reqCtx)
	if err := a.WatchRooms.CloseRoom(r.PathValue("roomID"), identity); err != nil {
		if errors.Is(err, errWatchRoomNotFound) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		a.writeWatchRoomStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
