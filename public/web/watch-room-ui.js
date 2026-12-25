/*!
 * EIO watch party UI controller (UMD).
 *
 * Exposed as `window.EIOWatchRoomUI`. It is the Vue-facing half of the watch
 * party MVP: it owns only presentation state and user actions, drives
 * `window.EIOWatchRoom` for transport/state, and reads playback facts through
 * the four narrow playback-session seams. It never talks to the room API
 * directly (except the authenticated feature advertisement) and never builds a
 * media URL.
 *
 * Wiring (app.js): `create({api, ref, reactive, computed, playback, getToken,
 * features, toasts, location, history})` returns the object bound in the
 * template as `watchRoom`.
 */
(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = api;
  }
  if (root && typeof root === 'object') {
    root.EIOWatchRoomUI = api;
  }
}(
  typeof window !== 'undefined' ? window : (typeof globalThis !== 'undefined' ? globalThis : this),
  function () {
    'use strict';

    // `#eio-watch=<roomId>:<invite>`: the invite lives in the fragment, so it is
    // never sent to the server and never lands in a referrer.
    var INVITE_FRAGMENT = /(?:^#|&)eio-watch=([^:&]+):([^&]+)/;

    var PHASE_TEXT = {
      waiting: '等待成员准备',
      playing: '同步播放中',
      paused: '已暂停',
      closed: '房间已关闭'
    };

    function safeText(value, limit) {
      return String(value == null ? '' : value).slice(0, limit || 120);
    }

    function blankRoomView() {
      return {
        status: 'idle',
        roomId: '',
        memberId: '',
        phase: '',
        playing: false,
        positionTicks: 0,
        runtimeTicks: 0,
        members: [],
        ready: false,
        isOwner: false,
        invite: '',
        inviteLink: '',
        pending: null,
        synced: false,
        clockTrusted: false,
        commandInFlight: false,
        canCommand: false,
        local: null
      };
    }

    function create(deps) {
      deps = deps || {};
      var ref = deps.ref;
      var reactive = deps.reactive;
      var computed = deps.computed;
      var apiFn = deps.api;
      var mod = (typeof window !== 'undefined' && window.EIOWatchRoom) || deps.engineModule;
      if (!ref || !reactive || typeof apiFn !== 'function') {
        throw new TypeError('watch-room-ui: api/ref/reactive are required');
      }
      if (!mod || typeof mod.create !== 'function') {
        throw new TypeError('watch-room-ui: watch-room.js must load first');
      }
      var playback = deps.playback || null;
      var features = typeof deps.features === 'function' ? deps.features : function () { return {}; };
      var toasts = deps.toasts || { push: function () {} };
      var locationRef = deps.location || (typeof location !== 'undefined' ? location : null);
      var historyRef = deps.history || (typeof history !== 'undefined' ? history : null);
      var documentRef = deps.document || (typeof document !== 'undefined' ? document : null);
      var clipboard = deps.clipboard || (typeof navigator !== 'undefined' ? navigator.clipboard : null);

      var session = 0;
      var enabled = ref(false);
      var panel = ref(null);
      var busy = ref(false);
      var error = ref('');
      var notice = ref('');
      var inviteInput = ref('');
      var copied = ref(false);
      var room = reactive(blankRoomView());
      var itemContext = ref(null);
      var pendingJoin = ref(null);
      var joinRoomId = ref('');

      var engineOptions = {
        api: apiFn,
        fetch: deps.fetch,
        now: deps.now,
        timers: deps.timers,
        getToken: deps.getToken,
        playback: playback,
        location: locationRef,
        onCorrection: deps.onCorrection
      };
      var engine = mod.create(engineOptions);

      function applyState(state) {
        room.status = state.status;
        room.roomId = state.roomId;
        room.memberId = state.memberId;
        room.phase = state.phase;
        room.playing = !!(state.timeline && state.timeline.playing);
        room.positionTicks = state.positionTicks;
        room.runtimeTicks = state.runtimeTicks;
        if (room.members !== state.members) room.members = state.members;
        room.ready = state.ready;
        room.isOwner = state.isOwner;
        room.invite = state.invite;
        room.inviteLink = state.inviteLink;
        room.pending = state.pending;
        room.synced = state.synced;
        room.clockTrusted = state.clock.trusted;
        room.commandInFlight = state.commandInFlight;
        room.canCommand = state.canCommand;
        room.local = state.local;
        error.value = state.error || '';
        notice.value = state.notice || '';
        if (state.status === 'active' && panel.value === null) panel.value = 'room';
        if (state.status === 'closed' && panel.value !== null) {
          panel.value = null;
          pushToast('一起看房间已结束', 'error');
        }
        syncLocalControlLock(state.status === 'active' && !!state.roomId);
      }

      // I2: while a room is active the room timeline is authoritative, so the
      // ordinary player controls (progress, play/pause, episode stepping, rate)
      // must not move the local engine directly. The playback session turns this
      // flag into disabled template controls plus behavioural guards; the room's
      // own command channel never passes through it. Leaving/teardown emits an
      // idle state, which restores the ordinary controls.
      function syncLocalControlLock(active) {
        if (!playback || typeof playback.setWatchRoomControl !== 'function') return;
        try {
          playback.setWatchRoomControl(active === true);
        } catch (e) { /* presentation lock must never break the room */ }
      }

      var unsubscribe = engine.subscribe(applyState);

      function clearTransient() {
        error.value = '';
        notice.value = '';
      }

      function pushToast(message, kind) {
        try { toasts.push({ message: message, kind: kind || '' }); } catch (e) {}
      }

      function refreshEnabled() {
        var generation = session;
        var current = features();
        if (current && current.watchParty === true) {
          enabled.value = true;
          return Promise.resolve(true);
        }
        return apiFn('/System/PlaybackFeatures').then(function (payload) {
          if (generation !== session) return false;
          var on = !!(payload && payload.watchParty === true);
          enabled.value = on;
          if (current && typeof current === 'object') current.watchParty = on;
          return on;
        }).catch(function () {
          if (generation === session) enabled.value = false;
          return false;
        });
      }

      function itemTypePlayable(item) {
        if (!item || !item.Id) return false;
        var type = item.Type || '';
        return type === 'Movie' || type === 'Episode' || type === 'Video' || type === 'MusicVideo';
      }

      // canCreate drives the detail-page entry: only a concrete playable item
      // with an explicit version can freeze a room source.
      var canCreate = computed(function () {
        var context = itemContext.value;
        return !!enabled.value && !!(context && context.itemId && context.mediaSourceId);
      });

      var available = computed(function () {
        return !!enabled.value && !!(deps.getToken && deps.getToken());
      });

      var active = computed(function () {
        return room.status === 'active' && !!room.roomId;
      });

      var statusText = computed(function () {
        if (!room.roomId) return '';
        if (room.status === 'closed') return '房间已关闭';
        if (room.phase === 'playing') return '同步播放中';
        if (room.phase === 'paused') return room.isOwner ? '已暂停（房主可继续）' : '已暂停';
        if (room.ready) return '已准备，等待其他成员';
        return PHASE_TEXT[room.phase] || '等待成员准备';
      });

      var readyCount = computed(function () {
        var ready = 0;
        room.members.forEach(function (member) { if (member.ready) ready += 1; });
        return ready;
      });

      var onlineCount = computed(function () {
        var online = 0;
        room.members.forEach(function (member) { if (member.online) online += 1; });
        return online;
      });

      function openCreate(item, mediaSourceId) {
        clearTransient();
        if (!item || !item.Id) {
          error.value = '当前没有可创建房间的条目';
          return;
        }
        var sourceId = mediaSourceId;
        if (!sourceId && Array.isArray(item.MediaSources) && item.MediaSources.length) {
          sourceId = item.MediaSources[0].Id;
        }
        if (!sourceId) {
          error.value = '该条目没有可用的媒体版本';
          return;
        }
        itemContext.value = {
          itemId: item.Id,
          mediaSourceId: sourceId,
          title: safeText(item.Name, 80),
          positionTicks: Number(item.UserData && item.UserData.PlaybackPositionTicks) || 0
        };
        panel.value = 'create';
        engine.setPlayback(playback);
      }

      function createRoom() {
        var context = itemContext.value;
        if (!context || busy.value) return Promise.resolve(null);
        var generation = session;
        busy.value = true;
        clearTransient();
        return engine.createRoom({
          itemId: context.itemId,
          mediaSourceId: context.mediaSourceId,
          positionTicks: context.positionTicks
        }).then(function (state) {
          if (generation !== session) return null;
          busy.value = false;
          if (state) {
            panel.value = 'room';
            pushToast('一起看房间已创建');
          } else {
            error.value = '创建房间失败，请稍后重试';
          }
          return state;
        }).catch(function () {
          if (generation !== session) return null;
          busy.value = false;
          return null;
        });
      }

      function openJoin(prefill) {
        clearTransient();
        inviterCandidate(prefill);
        panel.value = 'join';
        engine.setPlayback(playback);
      }

      function decodeInvite(match) {
        try {
          if (match) return { roomId: decodeURIComponent(match[1]), invite: decodeURIComponent(match[2]) };
        } catch (e) { /* malformed percent encoding */ }
        error.value = '邀请链接无效';
        return null;
      }

      function inviterCandidate(prefill) {
        var text = String(prefill || '').trim();
        joinRoomId.value = '';
        inviteInput.value = text;
        if (!text) return;
        var hash = text.indexOf('#');
        var fragment = hash < 0 ? '#' + text : text.slice(hash);
        var parsed = decodeInvite(INVITE_FRAGMENT.exec(fragment) || /^([^:]+):([^:]+)$/.exec(text));
        if (!parsed) return;
        joinRoomId.value = parsed.roomId;
        inviteInput.value = parsed.invite;
      }

      function joinRoom() {
        if (busy.value) return Promise.resolve(null);
        if (!String(inviteInput.value || '').trim()) {
          error.value = '请填写邀请链接或邀请码';
          return Promise.resolve(null);
        }
        if (!joinRoomId.value || /[:#]/.test(inviteInput.value)) inviterCandidate(inviteInput.value);
        var roomId = joinRoomId.value;
        var invite = inviteInput.value;
        if (!roomId) return Promise.resolve(null);
        var generation = session;
        busy.value = true;
        clearTransient();
        return engine.joinRoom(roomId, invite).then(function (state) {
          if (generation !== session) return null;
          busy.value = false;
          if (state) {
            panel.value = 'room';
            pendingJoin.value = null;
            pushToast('已加入一起看房间');
          } else {
            error.value = '加入房间失败，请检查邀请是否有效';
          }
          return state;
        }).catch(function () {
          if (generation !== session) return null;
          busy.value = false;
          return null;
        });
      }

      function joinPending() {
        var pending = pendingJoin.value;
        if (!pending) return Promise.resolve(null);
        joinRoomId.value = pending.roomId;
        inviteInput.value = pending.invite;
        return joinRoom();
      }

      function toggleReady() {
        if (busy.value) return Promise.resolve(false);
        busy.value = true;
        var generation = session;
        var action = room.ready ? engine.sendReady(false) : engine.userReady();
        return Promise.resolve(action).then(function (ok) {
          if (generation !== session) return false;
          busy.value = false;
          if (!ok && !room.ready) error.value = '准备失败，请稍后重试';
          return ok;
        }).catch(function () {
          if (generation !== session) return false;
          busy.value = false;
          return false;
        });
      }

      function play() { clearTransient(); return engine.play(); }
      function pause() { clearTransient(); return engine.pause(); }

      function seekBy(seconds) {
        var delta = Number(seconds) || 0;
        var target = engine.currentPositionTicks() + Math.round(delta * mod.TICKS_PER_SECOND);
        if (target < 0) target = 0;
        if (room.runtimeTicks > 0 && target > room.runtimeTicks) target = room.runtimeTicks;
        clearTransient();
        return engine.seek(target);
      }

      function retryCommand() { clearTransient(); return engine.retryCommand(); }

      // Re-enter the room source after the local player stopped (the room keeps
      // the membership; only this member's attempt is gone).
      function restartPlayback() {
        clearTransient();
        return engine.restartPlayback();
      }

      function leaveRoom(exitPlayerPage) {
        var generation = session;
        pendingJoin.value = null;
        panel.value = null;
        var promise = engine.leaveRoom();
        if (exitPlayerPage !== false && playback && typeof playback.exitPlayer === 'function') {
          try { playback.exitPlayer(); } catch (e) {}
        }
        return promise.then(function () {
          if (generation !== session) return false;
          pushToast('已退出一起看房间');
          return true;
        }, function (error) {
          if (generation !== session) return false;
          throw error;
        });
      }

      function closeRoom() {
        var generation = session;
        var promise = engine.closeRoom();
        return promise.then(function (ok) {
          if (generation !== session) return false;
          if (ok) {
            panel.value = null;
            pushToast('房间已关闭');
          }
          return ok;
        }, function (error) {
          if (generation !== session) return false;
          throw error;
        });
      }

      function copyInvite() {
        var generation = session;
        var link = room.inviteLink;
        if (!link) { inviteInput.value = room.invite || ''; return Promise.resolve(false); }
        copied.value = false;
        if (!clipboard || typeof clipboard.writeText !== 'function') {
          inviteInput.value = link;
          return Promise.resolve(false);
        }
        return Promise.resolve(clipboard.writeText(link)).then(function () {
          if (generation !== session) return false;
          copied.value = true;
          pushToast('邀请链接已复制（短期有效，请勿公开分享）');
          return true;
        }).catch(function () {
          if (generation !== session) return false;
          inviteInput.value = link;
          return false;
        });
      }

      function refresh() {
        return engine.refresh().then(function () { return true; }).catch(function () { return false; });
      }

      function dismissMessages() {
        error.value = '';
        notice.value = '';
      }

      // Read the invite fragment once, move it out of the address bar and keep
      // the two opaque values in memory. A refresh without the fragment still
      // restores the room through the current login (the server keeps the
      // membership), so nothing is persisted client-side.
      function consumeInviteFragment() {
        if (!locationRef || typeof locationRef.hash !== 'string') return false;
        var hash = locationRef.hash;
        var parameter = /(?:^#|&)eio-watch=[^&]*/;
        if (!parameter.test(hash)) return false;
        var match = INVITE_FRAGMENT.exec(hash);
        pendingJoin.value = decodeInvite(match);
        if (pendingJoin.value) {
          joinRoomId.value = pendingJoin.value.roomId;
          inviteInput.value = pendingJoin.value.invite;
          panel.value = 'join';
        } else {
          if (deps.onInvalidInvite) deps.onInvalidInvite(error.value);
          else pushToast(error.value, 'error');
        }
        var clean = hash.replace(parameter, '').replace(/#$/, '');
        if (!clean || clean === '#') clean = '#/home';
        try {
          if (historyRef && typeof historyRef.replaceState === 'function') {
            historyRef.replaceState(null, '', (locationRef.pathname || '/web/') + (locationRef.search || '') + clean);
          } else {
            locationRef.hash = clean;
          }
        } catch (e) {
          locationRef.hash = clean;
        }
        return true;
      }

      function reset() {
        pendingJoin.value = null;
        itemContext.value = null;
        panel.value = null;
        clearTransient();
        copied.value = false;
        inviteInput.value = '';
        joinRoomId.value = '';
      }

      function onSessionEnded(localOnly) {
        session++;
        busy.value = false;
        // A late close can emit through the subscription before its promise
        // settles. Retire the old engine together with its playback adapter.
        unsubscribe();
        if (!localOnly) {
          try { Promise.resolve(engine.leaveRoom()).catch(function () {}); } catch (e) {}
        }
        engine.setPlayback(null);
        engine.destroy();
        syncLocalControlLock(false);
        reset();
        enabled.value = false;
        engine = mod.create(engineOptions);
        unsubscribe = engine.subscribe(applyState);
      }

      function handleVisibilityChange() {
        if (!documentRef || !active.value) return;
        var hidden = !!documentRef.hidden;
        if (!hidden) engine.handleVisibility(true);
      }

      if (documentRef && typeof documentRef.addEventListener === 'function') {
        documentRef.addEventListener('visibilitychange', handleVisibilityChange);
      }

      function dispose() {
        session++;
        if (documentRef && typeof documentRef.removeEventListener === 'function') {
          documentRef.removeEventListener('visibilitychange', handleVisibilityChange);
        }
        try { unsubscribe(); } catch (e) {}
        engine.destroy();
        // No further engine emit can arrive after destroy: leave the ordinary
        // player controls unlocked for whatever page remains mounted.
        syncLocalControlLock(false);
      }

      // One reactive view for the template: Vue unwraps the nested refs and
      // computed values inside `reactive()`, so the markup reads plain values
      // (watchRoom.error, watchRoom.room.members, ...) and assignments such as
      // watchRoom.panel = null keep working.
      return reactive({
        enabled: enabled,
        available: available,
        canCreate: canCreate,
        panel: panel,
        busy: busy,
        error: error,
        notice: notice,
        inviteInput: inviteInput,
        room: room,
        itemContext: itemContext,
        pendingJoin: pendingJoin,
        copied: copied,
        active: active,
        statusText: statusText,
        readyCount: readyCount,
        onlineCount: onlineCount,
        refreshEnabled: refreshEnabled,
        openCreate: openCreate,
        createRoom: createRoom,
        openJoin: openJoin,
        joinRoom: joinRoom,
        joinPending: joinPending,
        toggleReady: toggleReady,
        play: play,
        pause: pause,
        seekBy: seekBy,
        retryCommand: retryCommand,
        restartPlayback: restartPlayback,
        leaveRoom: leaveRoom,
        closeRoom: closeRoom,
        copyInvite: copyInvite,
        refresh: refresh,
        dismissMessages: dismissMessages,
        consumeInviteFragment: consumeInviteFragment,
        onSessionEnded: onSessionEnded,
        reset: reset,
        dispose: dispose
      });
    }

    return Object.freeze({
      create: create,
      INVITE_FRAGMENT: INVITE_FRAGMENT,
      PHASE_TEXT: PHASE_TEXT
    });
  }
));
