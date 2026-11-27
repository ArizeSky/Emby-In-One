package backend

// SSE transport for a watch party room. The store owns the bounded replay ring
// and the per-connection queue; this file only turns events into the HTTP
// stream, keeps the connection healthy and re-validates the local session on a
// timer. No room state is written from here.

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// watchRoomSSEHeartbeat keeps intermediaries from closing an idle stream.
	// It is deliberately independent of the room revision.
	watchRoomSSEHeartbeat = 10 * time.Second
	// watchRoomSSERevalidate re-checks the local token, account and current
	// source grant of a long-lived connection. A revoked member must stop
	// receiving room state even if it never issues another POST.
	watchRoomSSERevalidate = 20 * time.Second
	// watchRoomSSEWriteTimeout bounds one blocked write; a client that cannot
	// drain its socket is dropped instead of pinning the handler forever.
	watchRoomSSEWriteTimeout = 15 * time.Second
)

// handleWatchRoomEvents is `GET /eio/watch/v1/Rooms/{roomID}/Events`.
func (a *App) handleWatchRoomEvents(w http.ResponseWriter, r *http.Request) {
	if a.WatchRooms == nil || !a.watchRoomsEnabled() {
		writeWatchRoomError(w, http.StatusNotFound, "watch-room-disabled", "一起看未启用")
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		writeWatchRoomError(w, http.StatusUnauthorized, "watch-room-auth-required", "需要登录")
		return
	}
	identity := a.watchRoomIdentityFor(reqCtx)
	if identity.UserID == "" {
		writeWatchRoomError(w, http.StatusUnauthorized, "watch-room-auth-required", "需要登录")
		return
	}
	roomID := r.PathValue("roomID")
	lastEventID := watchRoomLastEventID(r)
	subscription, err := a.WatchRooms.AttachSubscriber(roomID, identity, lastEventID)
	if err != nil {
		a.writeWatchRoomStoreError(w, err)
		return
	}
	defer subscription.Detach()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeWatchRoomError(w, http.StatusInternalServerError, "watch-room-stream-unsupported", "当前连接不支持事件流")
		return
	}
	// private no-store keeps the per-account stream out of every cache; the SSE
	// MIME type and no-transform hint stop proxies from buffering it.
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	write := func(eventType string, seq uint64, data []byte) bool {
		if err := writeWatchRoomSSEEvent(w, controller, eventType, seq, data); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if len(subscription.Snapshot) > 0 {
		if !write(watchRoomEventSnapshot, subscription.LastSeq, subscription.Snapshot) {
			return
		}
	}
	for _, event := range subscription.Replay {
		if !write(event.Type, event.Seq, event.Data) {
			return
		}
	}
	heartbeat := time.NewTicker(watchRoomSSEHeartbeat)
	defer heartbeat.Stop()
	revalidate := time.NewTicker(watchRoomSSERevalidate)
	defer revalidate.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case event, open := <-subscription.Events:
			if !open {
				// The room was closed or the connection was dropped as a slow
				// consumer; either way this handler is finished.
				return
			}
			if !write(event.Type, event.Seq, event.Data) {
				return
			}
		case <-heartbeat.C:
			if !a.watchRoomHeartbeat(w, controller, flusher) {
				return
			}
		case <-revalidate.C:
			if a.watchRoomAccessRevoked(r, reqCtx, identity) {
				// A revoked member leaves through the same unified removal path as
				// an explicit leave: the host's leaves close the room.
				_ = a.WatchRooms.RemoveMember(roomID, identity)
				return
			}
		}
	}
}

// watchRoomLastEventID reads the SSE Last-Event-ID header (or the repeated
// ?lastEventId query used by tests and fetch implementations that cannot set
// the header on reconnect).
func watchRoomLastEventID(r *http.Request) uint64 {
	raw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("lastEventId"))
	}
	if raw == "" {
		return 0
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return value
}

func writeWatchRoomSSEEvent(w http.ResponseWriter, controller *http.ResponseController, eventType string, seq uint64, data []byte) error {
	// The write deadline is refreshed per event: a live stream is allowed to
	// stay open, a stuck write is not.
	_ = controller.SetWriteDeadline(time.Now().Add(watchRoomSSEWriteTimeout))
	var frame bytes.Buffer
	if seq > 0 {
		fmt.Fprintf(&frame, "id: %d\n", seq)
	}
	if eventType != "" {
		fmt.Fprintf(&frame, "event: %s\n", eventType)
	}
	// Every event is a compact JSON object; split on newlines defensively so a
	// future payload cannot break the frame format.
	for _, line := range bytes.Split(data, []byte("\n")) {
		frame.WriteString("data: ")
		frame.Write(line)
		frame.WriteByte('\n')
	}
	frame.WriteByte('\n')
	_, err := w.Write(frame.Bytes())
	return err
}

func (a *App) watchRoomHeartbeat(w http.ResponseWriter, controller *http.ResponseController, flusher http.Flusher) bool {
	_ = controller.SetWriteDeadline(time.Now().Add(2 * watchRoomSSEWriteTimeout))
	if _, err := w.Write([]byte(": ping\n\n")); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

// watchRoomAccessRevoked re-checks the three facts a long-lived stream must
// uphold: the local token still resolves to the same account, that account is
// still enabled, and the room's frozen source is still one this account may use.
func (a *App) watchRoomAccessRevoked(r *http.Request, reqCtx *RequestContext, identity watchRoomIdentity) bool {
	if reqCtx.ProxyToken == "" || identity.UserID == "" {
		return true
	}
	current := a.Auth.ValidateToken(reqCtx.ProxyToken)
	if current == nil || current.UserID != identity.UserID || current.Role != reqCtx.ProxyUser.Role {
		return true
	}
	if current.Role == "user" {
		if a.UserStore == nil {
			return true
		}
		if _, ok := a.UserStore.LiveGrants(identity.UserID); !ok {
			return true
		}
	}
	serverID, err := a.WatchRooms.SourceServerID(r.PathValue("roomID"), identity)
	if err != nil {
		return true
	}
	if !a.isServerAggregationEnabled(serverID) {
		return true
	}
	if current.Role != "user" {
		// Admin tokens are not limited by per-user server grants.
		return false
	}
	grants, ok := a.UserStore.LiveGrants(identity.UserID)
	if !ok {
		return true
	}
	if grants == nil {
		return false // nil means every server in this permission model
	}
	for _, granted := range grants {
		if granted == serverID {
			return false
		}
	}
	return true
}

// watchRoomIdentityFor builds the authenticated member handle of a request.
// The display name is the local account name: no upstream user name, item
// metadata or credential becomes part of room state.
func (a *App) watchRoomIdentityFor(reqCtx *RequestContext) watchRoomIdentity {
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return watchRoomIdentity{}
	}
	userID := streamResourceUserID(reqCtx)
	if userID == "" {
		return watchRoomIdentity{}
	}
	displayName := reqCtx.ProxyUser.Username
	if displayName == "" {
		displayName = reqCtx.ProxyUser.Role
	}
	return newWatchRoomIdentity(userID, displayName, reqCtx.ProxyToken)
}

func (a *App) watchRoomsEnabled() bool {
	if a.WatchRooms == nil || a.ConfigStore == nil {
		return false
	}
	return a.ConfigStore.Snapshot().Playback.WatchPartyEnabled
}
