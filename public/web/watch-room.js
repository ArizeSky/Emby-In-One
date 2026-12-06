/*!
 * EIO watch party controller (UMD) — the browser half of the I1/I2 MVP.
 *
 * Exposed as `window.EIOWatchRoom` (or `globalThis` outside a browser) and as
 * `module.exports`. It owns the room connection state machine and nothing of
 * the page: the UI module (watch-room-ui.js) wires it to Vue state and the
 * playback-session seams.
 *
 * Responsibilities (docs/emby-web-roadmap-watch.md §8):
 *  - authenticated room API calls and the `fetch`-stream SSE subscription,
 *    including Last-Event-ID replay, bounded reconnect backoff and the
 *    generation-scoped idle watchdog that turns a half-open stream into a
 *    reconnect (never into a silent "room still open");
 *  - server clock calibration: three authenticated GET /Clock samples keep the
 *    lowest RTT one, later samples are smoothed with EMA 0.4;
 *  - ordering guards: bootId (process restart), sourceEpoch (source change),
 *    revision (late HTTP responses) and eventSeq (duplicate/out-of-order SSE);
 *  - authoritative position: anchor + elapsed server time at rate 1, clamped to
 *    the frozen runtime;
 *  - the member side of the state machine: start the frozen source through the
 *    exact-source playback seam, report Ready only after the engine confirmed
 *    load/pause, execute scheduled Play/Pause/Seek through the confirmed
 *    playback transport, sample drift every 2s and seek only past 0.75s with a
 *    cooldown, and re-align after the page becomes visible again;
 *  - host commands with a stable commandId so a retry is idempotent.
 *
 * Not here: room storage, authorization, SSE fan-out and media playback. The
 * module never builds a media URL, never touches an upstream and writes nothing
 * to storage.
 */
(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = api;
  }
  if (root && typeof root === 'object') {
    root.EIOWatchRoom = api;
  }
}(
  typeof window !== 'undefined' ? window : (typeof globalThis !== 'undefined' ? globalThis : this),
  function () {
    'use strict';

    var API_PREFIX = '/eio/watch/v1';
    var STATUS = Object.freeze({
      IDLE: 'idle',
      CREATING: 'creating',
      JOINING: 'joining',
      ACTIVE: 'active',
      CLOSED: 'closed',
      ERROR: 'error'
    });
    var COMMANDS = Object.freeze(['play', 'pause', 'seek']);
    var TICKS_PER_SECOND = 10000000;
    var MAX_RUNTIME_TICKS = 24 * 60 * 60 * TICKS_PER_SECOND;
    var DRIFT_THRESHOLD_TICKS = Math.round(0.75 * TICKS_PER_SECOND);
    var CORRECTION_COOLDOWN_MS = 5000;
    var SAMPLE_INTERVAL_MS = 2000;
    var CLOCK_SAMPLE_COUNT = 3;
    var CLOCK_EMA = 0.4;
    var CLOCK_TRUST_MAX_RTT_MS = 3000;
    var RECONNECT_BASE_MS = 500;
    var RECONNECT_MAX_MS = 5000;

    function number(value, fallback) {
      var parsed = Number(value);
      return Number.isFinite(parsed) ? parsed : (fallback === undefined ? 0 : fallback);
    }

    function safeMessage(error) {
      if (!error) return '未知错误';
      if (typeof error === 'string') return error.slice(0, 200);
      var message = error.payload && typeof error.payload.message === 'string'
        ? error.payload.message
        : (error.message || String(error));
      return String(message).slice(0, 200);
    }

    function create(deps) {
      deps = deps || {};
      var api = deps.api;
      if (typeof api !== 'function') throw new TypeError('watch-room: api(path, options) is required');
      var fetchImpl = deps.fetch;
      if (!fetchImpl) {
        if (typeof fetch !== 'function') throw new TypeError('watch-room: fetch is required');
        fetchImpl = function (url, options) { return fetch(url, options); };
      }
      var now = typeof deps.now === 'function' ? deps.now : function () { return Date.now(); };
      var getToken = typeof deps.getToken === 'function' ? deps.getToken : function () { return null; };
      var timers = deps.timers || {
        setTimeout: function (fn, ms) { return setTimeout(fn, ms); },
        clearTimeout: function (handle) { return clearTimeout(handle); }
      };
      var playback = deps.playback || null;
      var locationRef = deps.location || (typeof location !== 'undefined' ? location : null);

      // The server writes an SSE comment every 10s. Three missed heartbeats mean
      // the connection is half-open and read() may stay pending forever, so the
      // stream is aborted and the normal reconnect (with Last-Event-ID) runs.
      var STREAM_IDLE_TIMEOUT_MS = 35000;
      var STREAM_IDLE_POLL_MS = 5000;
      var COMMAND_TIMEOUT_MS = 15000;
      var streamLastChunkAt = 0;
      // { generation, handle }: one live watchdog per connection generation. A
      // late callback of a replaced connection must never cancel the new one.
      var idleWatchdog = null;
      var listeners = new Set();
      var sessionGeneration = 0;
      var streamAbort = null;
      var streamAttempts = 0;
      var reconnectTimer = null;
      var transitionTimer = null;
      var transitionKey = '';
      var samplerTimer = null;
      var lastCorrectionAt = 0;
      var commandSerial = 0;
      var destroyed = false;
      var unsubscribeSessionEnd = null;
      // One serial per startRoomPlayback attempt. The route generation settles
      // asynchronously (and may be superseded by a source change or a leave),
      // so every continuation checks that it is still the newest attempt before
      // it may submit Ready.
      var playbackStartSerial = 0;

      var state = blankState();

      function blankState() {
        return {
          status: STATUS.IDLE,
          roomId: '',
          memberId: '',
          ownerMemberId: '',
          bootId: '',
          revision: 0,
          sourceEpoch: 0,
          eventSeq: 0,
          phase: '',
          itemId: '',
          mediaSourceId: '',
          itemName: '',
          mediaSourceName: '',
          runtimeTicks: 0,
          timeline: null,
          pending: null,
          members: [],
          isOwner: false,
          ready: false,
          invite: '',
          inviteLink: '',
          hostGraceDeadlineServerTimeMs: 0,
          synced: false,
          streamState: 'idle',
          clock: { offsetMs: 0, rttMs: 0, samples: 0, trusted: false, bootId: '' },
          local: {
            generation: 0,
            attemptId: '',
            playing: false,
            buffering: false,
            positionTicks: 0,
            expectedTicks: 0,
            driftTicks: 0,
            corrections: 0
          },
          lastCommand: null,
          commandInFlight: false,
          notice: '',
          error: ''
        };
      }

      function isActive() {
        return state.status === STATUS.ACTIVE && !!state.roomId;
      }

      function clockTrusted() {
        return state.clock.samples > 0 && state.clock.trusted === true;
      }

      function serverNowMs() {
        return now() + number(state.clock.offsetMs, 0);
      }

      function currentPositionTicks() {
        var timeline = state.timeline;
        if (!timeline) return 0;
        var position = number(timeline.positionTicks, 0);
        if (timeline.playing && clockTrusted()) {
          var elapsed = serverNowMs() - number(timeline.serverTimeMs, 0);
          if (elapsed > 0) position += elapsed * (TICKS_PER_SECOND / 1000) * number(timeline.rate, 1);
        }
        if (state.runtimeTicks > 0 && position > state.runtimeTicks) position = state.runtimeTicks;
        return Math.max(0, Math.round(position));
      }

      // Public state is a copy: UI code can never mutate the controller.
      function getState() {
        var members = state.members.map(function (member) {
          return {
            memberId: member.memberId,
            name: member.name,
            owner: !!member.owner,
            ready: !!member.ready,
            online: !!member.online,
            self: member.memberId === state.memberId
          };
        });
        return {
          status: state.status,
          roomId: state.roomId,
          memberId: state.memberId,
          ownerMemberId: state.ownerMemberId,
          bootId: state.bootId,
          revision: state.revision,
          sourceEpoch: state.sourceEpoch,
          eventSeq: state.eventSeq,
          phase: state.phase,
          itemId: state.itemId,
          mediaSourceId: state.mediaSourceId,
          itemName: state.itemName,
          mediaSourceName: state.mediaSourceName,
          runtimeTicks: state.runtimeTicks,
          timeline: state.timeline ? {
            positionTicks: number(state.timeline.positionTicks),
            rate: number(state.timeline.rate, 1),
            playing: !!state.timeline.playing,
            serverTimeMs: number(state.timeline.serverTimeMs)
          } : null,
          positionTicks: currentPositionTicks(),
          pending: state.pending ? {
            kind: state.pending.kind,
            atServerTimeMs: number(state.pending.atServerTimeMs),
            targetPositionTicks: number(state.pending.targetPositionTicks),
            revision: number(state.pending.revision)
          } : null,
          members: members,
          isOwner: state.isOwner,
          ready: state.ready,
          invite: state.invite,
          inviteLink: state.inviteLink,
          hostGraceDeadlineServerTimeMs: state.hostGraceDeadlineServerTimeMs,
          synced: state.synced,
          streamState: state.streamState,
          clock: {
            offsetMs: number(state.clock.offsetMs),
            rttMs: number(state.clock.rttMs),
            samples: number(state.clock.samples),
            trusted: clockTrusted(),
            bootId: state.clock.bootId
          },
          local: {
            generation: number(state.local.generation),
            attemptId: state.local.attemptId,
            playing: !!state.local.playing,
            buffering: !!state.local.buffering,
            positionTicks: number(state.local.positionTicks),
            expectedTicks: number(state.local.expectedTicks),
            driftTicks: number(state.local.driftTicks),
            corrections: number(state.local.corrections)
          },
          commandInFlight: !!state.commandInFlight,
          canCommand: state.isOwner && isActive() && state.synced && clockTrusted() && !state.commandInFlight,
          notice: state.notice,
          error: state.error
        };
      }

      function emit() {
        var snapshot = getState();
        listeners.forEach(function (listener) {
          try { listener(snapshot); } catch (error) { /* listeners are UI-only */ }
        });
      }

      function subscribe(listener) {
        if (typeof listener !== 'function') return function () {};
        listeners.add(listener);
        try { listener(getState()); } catch (error) { /* UI */ }
        return function () { listeners.delete(listener); };
      }

      function setNotice(message) { state.notice = String(message || '').slice(0, 200); }
      function setError(message) { state.error = String(message || '').slice(0, 200); }
      function clearMessages() { state.notice = ''; state.error = ''; }

      function failRequest(context, error) {
        var payload = error && error.payload;
        var message = payload && typeof payload.message === 'string'
          ? payload.message
          : (error && error.message ? error.message : '请求失败');
        setError(context + '：' + String(message).slice(0, 160));
        if (payload && payload.snapshot) applySnapshot(payload.snapshot);
        emit();
      }

      /* ---------------- clock ---------------- */

      function applyClockSample(sample) {
        var clock = state.clock;
        if (clock.bootId && sample.bootId && clock.bootId !== sample.bootId) {
          onServerRestart();
          return;
        }
        if (!clock.bootId || clock.samples === 0) {
          clock.offsetMs = sample.offset;
          clock.samples = 1;
        } else {
          clock.offsetMs = CLOCK_EMA * sample.offset + (1 - CLOCK_EMA) * clock.offsetMs;
          clock.samples += 1;
        }
        clock.rttMs = sample.rtt;
        clock.bootId = sample.bootId || clock.bootId;
        clock.trusted = sample.rtt <= CLOCK_TRUST_MAX_RTT_MS;
      }

      // calibrateClock keeps the lowest-RTT of a few samples, then smooths it.
      function calibrateClock() {
        var best = null;
        function takeSample(index) {
          if (index >= CLOCK_SAMPLE_COUNT) return Promise.resolve(best);
          var started = now();
          return api(API_PREFIX + '/Clock').then(function (payload) {
            var finished = now();
            if (!payload || !Number.isFinite(Number(payload.serverTimeMs))) {
              throw new Error('clock-invalid');
            }
            var rtt = Math.max(0, finished - started);
            var offset = Number(payload.serverTimeMs) - (started + finished) / 2;
            if (!best || rtt < best.rtt) {
              best = { rtt: rtt, offset: offset, bootId: payload.bootId || '' };
            }
            return takeSample(index + 1);
          });
        }
        return takeSample(0).then(function (sample) {
          if (sample) applyClockSample(sample);
          emit();
          return sample;
        });
      }

      /* ---------------- authoritative apply ---------------- */

      function pendingKey(pending) {
        if (!pending) return '';
        return pending.kind + '@' + number(pending.atServerTimeMs) + '#' + number(pending.revision);
      }

      function applySnapshot(snapshot, meta) {
        if (!snapshot || typeof snapshot !== 'object') return false;
        meta = meta || {};
        if (meta.eventSeq && meta.eventSeq <= state.eventSeq) return false;
        if (snapshot.bootId && state.bootId && snapshot.bootId !== state.bootId) {
          onServerRestart();
          return false;
        }
        if (!state.bootId && snapshot.bootId) state.bootId = snapshot.bootId;
        if (state.roomId && snapshot.roomId && snapshot.roomId !== state.roomId) return false;
        if (state.revision && number(snapshot.revision) < state.revision &&
            number(snapshot.sourceEpoch) === state.sourceEpoch) {
          return false; // a late HTTP response must not roll the room back
        }
        var previousEpoch = state.sourceEpoch;
        state.roomId = snapshot.roomId || state.roomId;
        state.revision = number(snapshot.revision, state.revision);
        state.sourceEpoch = number(snapshot.sourceEpoch, state.sourceEpoch);
        state.eventSeq = Math.max(state.eventSeq, number(meta.eventSeq, number(snapshot.eventSeq, 0)));
        state.phase = snapshot.phase || state.phase;
        state.ownerMemberId = snapshot.ownerMemberId || state.ownerMemberId;
        state.isOwner = !!state.memberId && state.ownerMemberId === state.memberId;
        if (snapshot.item) {
          state.itemId = snapshot.item.itemId || state.itemId;
          state.mediaSourceId = snapshot.item.mediaSourceId || state.mediaSourceId;
        }
        state.itemName = snapshot.itemName || state.itemName;
        state.mediaSourceName = snapshot.mediaSourceName || state.mediaSourceName;
        state.runtimeTicks = number(snapshot.runtimeTicks, state.runtimeTicks);
        var timeline = snapshot.timeline || {};
        state.timeline = {
          positionTicks: number(timeline.positionTicks),
          rate: number(timeline.rate, 1),
          playing: !!timeline.playing,
          serverTimeMs: number(timeline.serverTimeMs, serverNowMs())
        };
        state.members = Array.isArray(snapshot.members) ? snapshot.members.map(function (member) {
          return {
            memberId: String(member.memberId || ''),
            name: String(member.name || ''),
            owner: !!member.owner,
            ready: !!member.ready,
            online: !!member.online
          };
        }) : [];
        state.pending = snapshot.pendingTransition ? {
          kind: String(snapshot.pendingTransition.kind || ''),
          atServerTimeMs: number(snapshot.pendingTransition.atServerTimeMs),
          targetPositionTicks: number(snapshot.pendingTransition.targetPositionTicks),
          revision: number(snapshot.pendingTransition.revision)
        } : null;
        state.hostGraceDeadlineServerTimeMs = number(snapshot.hostGraceDeadlineServerTimeMs);
        state.synced = true;
        for (var i = 0; i < state.members.length; i++) {
          if (state.members[i].memberId === state.memberId) state.ready = state.members[i].ready;
        }
        if (previousEpoch && previousEpoch !== state.sourceEpoch) {
          state.ready = false;
          state.local.attemptId = '';
          state.local.generation = 0;
          // A route generation that started against the previous frozen source
          // must never submit Ready for the new epoch.
          playbackStartSerial += 1;
          setNotice('播放源已更新，请重新准备');
        }
        scheduleTransition();
        emit();
        return true;
      }

      function refreshSnapshot() {
        if (!state.roomId) return Promise.resolve(null);
        return api(API_PREFIX + '/Rooms/' + encodeURIComponent(state.roomId)).then(function (payload) {
          if (payload && payload.snapshot) applySnapshot(payload.snapshot);
          return payload;
        });
      }

      function refreshSnapshotQuiet() {
        return refreshSnapshot().catch(function (error) {
          // The server may remove a member during the SSE permission re-check
          // (a hidden library or a parental ceiling tightened, or the room was
          // closed). The member can no longer read the room, so retrying the
          // reconnect loop forever would keep a dead session on screen. End the
          // local session once and tell the user why.
          var payload = error && error.payload;
          if (payload && payload.kind === 'watch-room-not-found') {
            onMembershipLost();
          }
          return null;
        });
      }

      function onMembershipLost() {
        teardownSession('removed');
        state.status = STATUS.CLOSED;
        setNotice('房间权限已变更，已退出一看');
        emit();
      }

      /* ---------------- transitions ---------------- */

      function scheduleTransition() {
        if (transitionTimer != null) {
          timers.clearTimeout(transitionTimer);
          transitionTimer = null;
        }
        transitionKey = '';
        if (!state.pending || !isActive()) return;
        transitionKey = pendingKey(state.pending);
        var delay = number(state.pending.atServerTimeMs) - serverNowMs();
        if (!clockTrusted()) delay = Math.max(delay, 0);
        if (delay < 0) delay = 0;
        transitionTimer = timers.setTimeout(function () {
          transitionTimer = null;
          runScheduledTransition(transitionKey);
        }, delay + 5);
      }

      function runScheduledTransition(key) {
        if (!state.pending || pendingKey(state.pending) !== key) return;
        var pending = state.pending;
        var generation = sessionGeneration;
        var promise;
        if (pending.kind === 'seek') {
          promise = callPlayback('externalSeek', [number(pending.targetPositionTicks) / TICKS_PER_SECOND]);
        } else if (pending.kind === 'play') {
          promise = callPlayback('externalPlay', []);
        } else if (pending.kind === 'pause') {
          promise = callPlayback('externalPause', []);
        } else {
          return;
        }
        if (!promise) return;
        promise.then(function () {
          if (generation !== sessionGeneration) return;
          setNotice('');
          if (!state.ready) sendReady(true); else alignPlayback('transition');
        }).catch(function (error) {
          if (generation !== sessionGeneration) return;
          state.ready = false;
          setNotice(pending.kind === 'play'
            ? '浏览器阻止了自动播放，请点按“准备”继续'
            : '同步操作未生效，请点按“准备”重试');
          emit();
          sendReady(false);
        });
      }

      function callPlayback(method, args) {
        if (!playback || typeof playback[method] !== 'function') return null;
        try {
          return Promise.resolve(playback[method].apply(playback, args || []));
        } catch (error) {
          return Promise.reject(error);
        }
      }

      function localSnapshot() {
        if (!playback || typeof playback.playbackSnapshot !== 'function') return null;
        try { return playback.playbackSnapshot(); } catch (error) { return null; }
      }

      // alignPlayback is the member-side correction only: the server anchor is
      // authoritative, and a member that buffered locally first resumes/aligns
      // here. Any seek is gated by the drift threshold and a cooldown.
      function alignPlayback(reason) {
        var local = localSnapshot();
        if (!local || !isActive()) return;
        if (!local.attemptId) {
          state.ready = false;
          emit();
          return;
        }
        if (local.mediaSourceId && state.mediaSourceId && local.mediaSourceId !== state.mediaSourceId) {
          state.ready = false;
          setNotice('当前播放版本已不是房间选定的版本，请重新准备');
          emit();
          return;
        }
        var expected = currentPositionTicks();
        var drift = number(local.positionTicks) - expected;
        state.local = {
          generation: number(local.generation),
          attemptId: local.attemptId,
          playing: !!local.playing,
          buffering: !!local.buffering,
          positionTicks: number(local.positionTicks),
          expectedTicks: expected,
          driftTicks: drift,
          corrections: state.local.corrections
        };
        var wantsPlaying = state.phase === 'playing';
        var trust = clockTrusted() && state.synced;
        var cooldownReady = (now() - lastCorrectionAt) > CORRECTION_COOLDOWN_MS;
        if (wantsPlaying && !local.buffering) {
          if (!local.playing) {
            callPlayback('externalPlay', []).catch(function () {
              if (!isActive()) return;
              state.ready = false;
              setNotice('播放已暂停，请点按“准备”恢复');
              emit();
            });
            return;
          }
          if (trust && cooldownReady && Math.abs(drift) > DRIFT_THRESHOLD_TICKS) {
            correctDrift(expected, reason);
          }
          return;
        }
        if (!wantsPlaying) {
          if (local.playing) {
            callPlayback('externalPause', []).catch(function () {});
            return;
          }
          if (trust && cooldownReady && Math.abs(drift) > DRIFT_THRESHOLD_TICKS) {
            correctDrift(expected, reason);
          }
        }
      }

      function correctDrift(targetTicks, reason) {
        lastCorrectionAt = now();
        state.local.corrections += 1;
        if (deps.onCorrection) {
          try { deps.onCorrection({ targetTicks: targetTicks, reason: reason, corrections: state.local.corrections }); } catch (error) {}
        }
        callPlayback('externalSeek', [targetTicks / TICKS_PER_SECOND]).then(function () {
          emit();
        }).catch(function () {
          // A rejected correction stays a visible local problem, never a fake ACK.
          setNotice('本地播放对齐失败，请点按“准备”重试');
          state.ready = false;
          emit();
        });
      }

      /* ---------------- sampler ---------------- */

      function startSampler() {
        stopSampler();
        function loop() {
          samplerTimer = timers.setTimeout(function () {
            samplerTimer = null;
            if (!isActive()) return;
            alignPlayback('sample');
            emit();
            loop();
          }, SAMPLE_INTERVAL_MS);
        }
        loop();
      }

      function stopSampler() {
        if (samplerTimer != null) {
          timers.clearTimeout(samplerTimer);
          samplerTimer = null;
        }
      }

      /* ---------------- ready ---------------- */

      function sendReady(ready, localOverride) {
        if (!isActive()) return Promise.resolve(false);
        if (!ready) {
          state.ready = false;
          var attemptId = '';
          return submitReady(state.sourceEpoch, attemptId, false);
        }
        // The route startup result is authoritative when the caller has it:
        // it was confirmed by the engine generation that is actually starting,
        // which is exactly the fact Ready must transport.
        var local = localOverride || localSnapshot();
        if (!local || !local.attemptId) {
          setNotice('播放器尚未准备好，未提交准备状态');
          emit();
          return Promise.resolve(false);
        }
        return submitReady(state.sourceEpoch, local.attemptId, true).then(function (ok) {
          if (ok) state.local.attemptId = local.attemptId;
          return ok;
        });
      }

      function submitReady(sourceEpoch, attemptId, ready) {
        if (!isActive()) return Promise.resolve(false);
        var generation = sessionGeneration;
        return api(API_PREFIX + '/Rooms/' + encodeURIComponent(state.roomId) + '/Ready', {
          method: 'POST',
          body: JSON.stringify({ sourceEpoch: sourceEpoch, attemptId: attemptId, ready: !!ready })
        }).then(function (payload) {
          if (generation !== sessionGeneration) return false;
          if (payload && payload.snapshot) applySnapshot(payload.snapshot);
          state.ready = !!ready;
          if (!ready) state.local.attemptId = '';
          emit();
          return true;
        }).catch(function (error) {
          if (generation !== sessionGeneration) return false;
          state.ready = false;
          var payload = error && error.payload;
          if (payload && payload.kind === 'watch-room-stale-source') {
            setNotice('播放源已更新，请重新准备');
          } else if (payload && typeof payload.message === 'string') {
            setNotice(payload.message);
          } else {
            setNotice('准备状态提交失败，请重试');
          }
          emit();
          return false;
        });
      }

      /* ---------------- playback start ---------------- */

      function startRoomPlayback(generation) {
        if (!playback || typeof playback.playItem !== 'function') {
          setNotice('当前页面不支持一起看播放');
          emit();
          return Promise.resolve(false);
        }
        var serial = ++playbackStartSerial;
        // A start attempt may only continue while it is still the newest one for
        // this room session. A source change or a leave bumps the serial so a
        // late route generation cannot submit Ready for a newer epoch.
        function current() {
          return serial === playbackStartSerial && generation === sessionGeneration && isActive();
        }
        var item = { Id: state.itemId };
        var startSeconds = currentPositionTicks() / TICKS_PER_SECOND;
        return Promise.resolve(playback.playItem(item, state.mediaSourceId, {
          requireExactSource: true,
          // 0 is explicit: a room at the very beginning must not fall back to
          // the account's resume position (the session treats undefined as
          // "resume from UserData").
          startSeconds: startSeconds,
          paused: true
        })).then(function () {
          if (!current()) return false;
          // playItem only navigates. The real player generation is created by
          // the router and confirms load/exact-source/pause asynchronously, so
          // the room waits for that result instead of reading a snapshot that
          // is still null, and never decides from the navigation promise alone.
          if (typeof playback.awaitPlaybackStart === 'function') {
            return Promise.resolve(playback.awaitPlaybackStart());
          }
          return localSnapshot();
        }).then(function (ready) {
          if (!current()) return false;
          if (!ready || !ready.attemptId) {
            throw new Error('播放器没有确认房间版本的就绪状态');
          }
          if (ready.itemId && state.itemId && ready.itemId !== state.itemId) {
            throw new Error('播放器启动的条目与房间选定的条目不一致');
          }
          if (ready.mediaSourceId && state.mediaSourceId && ready.mediaSourceId !== state.mediaSourceId) {
            throw new Error('播放器没有使用房间选定的版本');
          }
          // Initialise the local state from the confirmed generation; it is a
          // copy, so a later room mutation cannot reach the engine.
          state.local = {
            generation: number(ready.generation),
            attemptId: ready.attemptId,
            playing: !!ready.playing,
            buffering: ready.started === false,
            positionTicks: number(ready.positionTicks),
            expectedTicks: state.local.expectedTicks,
            driftTicks: state.local.driftTicks,
            corrections: state.local.corrections
          };
          emit();
          return sendReady(true, ready).then(function (ok) {
            if (!ok || !current()) return false;
            alignPlayback('start');
            return true;
          });
        }).catch(function (error) {
          if (!current()) return false;
          state.ready = false;
          setError('无法按房间版本启动播放：' + safeMessage(error));
          emit();
          return false;
        });
      }

      /* ---------------- commands ---------------- */

      function nextCommandId() {
        commandSerial += 1;
        return 'wrc-' + commandSerial + '-' + now().toString(36);
      }

      function command(action, positionTicks) {
        if (!isActive()) return Promise.resolve(null);
        if (!state.isOwner) {
          setNotice('只有房主可以控制播放');
          emit();
          return Promise.resolve(null);
        }
        if (!state.synced) {
          setNotice('房间状态尚未同步，请稍候');
          emit();
          return Promise.resolve(null);
        }
        if (state.commandInFlight) return Promise.resolve(null);
        if (COMMANDS.indexOf(action) < 0) return Promise.resolve(null);
        var commandObject = {
          id: nextCommandId(),
          action: action,
          positionTicks: Math.max(0, Math.round(number(positionTicks, 0))),
          fingerprint: action + ':' + Math.max(0, Math.round(number(positionTicks, 0)))
        };
        return sendCommand(commandObject);
      }

      function retryCommand() {
        if (!state.lastCommand || state.commandInFlight) return Promise.resolve(null);
        return sendCommand(state.lastCommand);
      }

      function sendCommand(commandObject) {
        var generation = sessionGeneration;
        var controller = new AbortController();
        var deadline = timers.setTimeout(function () {
          try { controller.abort(); } catch (error) {}
        }, COMMAND_TIMEOUT_MS);
        state.commandInFlight = true;
        clearMessages();
        emit();
        return api(API_PREFIX + '/Rooms/' + encodeURIComponent(state.roomId) + '/Commands', {
          method: 'POST',
          signal: controller.signal,
          body: JSON.stringify({
            expectedRevision: state.revision,
            commandId: commandObject.id,
            action: commandObject.action,
            positionTicks: commandObject.positionTicks
          })
        }).then(function (payload) {
          timers.clearTimeout(deadline);
          if (generation !== sessionGeneration) return null;
          state.commandInFlight = false;
          state.lastCommand = null;
          if (payload && payload.snapshot) applySnapshot(payload.snapshot);
          emit();
          return payload;
        }).catch(function (error) {
          timers.clearTimeout(deadline);
          if (generation !== sessionGeneration) return null;
          state.commandInFlight = false;
          var payload = (error && error.payload) || {};
          if (payload.snapshot) applySnapshot(payload.snapshot);
          if (error && error.status === 409) {
            // The command never applied: keeping the same id makes a retry
            // idempotent, a fresh revision lets it win against the new state.
            state.lastCommand = commandObject;
            if (payload.kind === 'watch-room-stale-revision') setNotice('房间状态已更新，已刷新，请重试');
            else if (payload.kind === 'watch-room-member-not-ready') setNotice('仍有成员未准备');
            else if (payload.kind === 'watch-room-command-conflict') setNotice('命令状态冲突，请重试');
            else setNotice(payload.message || '房间命令失败');
            void refreshSnapshotQuiet();
          } else {
            // A transport failure may have applied the command anyway; reusing
            // the same commandId on retry returns the original result.
            state.lastCommand = commandObject;
            setNotice('房间命令失败，可重试');
          }
          emit();
          return null;
        });
      }

      /* ---------------- SSE ---------------- */

      function armIdleWatchdog(connection) {
        // A new connection replaces the previous generation's watchdog instead
        // of sharing the single idleWatchdog slot.
        disarmIdleWatchdog();
        (function poll() {
          var handle = timers.setTimeout(function () {
            if (idleWatchdog == null || idleWatchdog.handle !== handle) return;
            idleWatchdog = null;
            if (connection.generation !== sessionGeneration || state.streamState !== 'open') return;
            if (now() - streamLastChunkAt > STREAM_IDLE_TIMEOUT_MS) {
              // Half-open stream: abort so the catch above schedules a reconnect
              // instead of leaving the room subscribed to nothing. The timeout is
              // recorded before the abort so the catch can tell this connection
              // failure apart from a deliberate stop.
              connection.idleTimedOut = true;
              try { connection.controller.abort(); } catch (error) {}
              return;
            }
            poll();
          }, STREAM_IDLE_POLL_MS);
          idleWatchdog = { generation: connection.generation, handle: handle };
        })();
      }

      function disarmIdleWatchdog(generation) {
        if (idleWatchdog == null) return;
        // A callback of a superseded generation may finish after the current
        // generation armed its watchdog: only its own timer may be cancelled.
        if (generation !== undefined && idleWatchdog.generation !== generation) return;
        timers.clearTimeout(idleWatchdog.handle);
        idleWatchdog = null;
      }

      function connectStream() {
        if (!isActive()) return;
        stopStream();
        var generation = sessionGeneration;
        var controller = new AbortController();
        // Per-connection facts: a deliberate abort (stopStream/teardown) must be
        // distinguishable from the idle watchdog's connection failure.
        var connection = { generation: generation, controller: controller, idleTimedOut: false };
        streamAbort = controller;
        var headers = { Accept: 'text/event-stream' };
        var token = getToken();
        if (token) headers['X-Emby-Token'] = token;
        if (state.eventSeq > 0) headers['Last-Event-ID'] = String(state.eventSeq);
        state.streamState = 'connecting';
        emit();
        var url = API_PREFIX + '/Rooms/' + encodeURIComponent(state.roomId) + '/Events'
          + (state.eventSeq > 0 ? '?lastEventId=' + encodeURIComponent(String(state.eventSeq)) : '');
        fetchImpl(url, { headers: headers, signal: controller.signal, cache: 'no-store' }).then(function (response) {
          if (generation !== sessionGeneration) return null;
          if (!response || !response.ok) {
            throw new Error('stream-status-' + (response ? response.status : 0));
          }
          state.streamState = 'open';
          streamLastChunkAt = now();
          streamAttempts = 0;
          emit();
          armIdleWatchdog(connection);
          return readStream(response, generation);
        }).then(function (ended) {
          disarmIdleWatchdog(generation);
          if (generation !== sessionGeneration) return;
          if (ended === null) return; // superseded
          state.streamState = 'closed';
          scheduleReconnect(generation);
        }).catch(function () {
          disarmIdleWatchdog(generation);
          if (generation !== sessionGeneration) return;
          // A deliberate abort is not a connection failure; the idle watchdog's
          // abort is. Treating both as "stopped by the caller" left the room
          // marked open over a dead stream forever.
          if (controller.signal && controller.signal.aborted && !connection.idleTimedOut) return;
          state.streamState = 'closed';
          scheduleReconnect(generation);
        });
      }

      function readStream(response, generation) {
        if (!response.body || typeof response.body.getReader !== 'function') {
          return Promise.resolve(false);
        }
        var reader = response.body.getReader();
        var decoder = typeof TextDecoder === 'function' ? new TextDecoder() : null;
        var buffer = '';
        function pump() {
          return reader.read().then(function (chunk) {
            if (generation !== sessionGeneration) {
              try { reader.cancel(); } catch (error) {}
              return null;
            }
            if (chunk.done) return true;
            if (chunk.value) {
              streamLastChunkAt = now();
              buffer += decoder ? decoder.decode(chunk.value, { stream: true }) : String(chunk.value);
            }
            var index;
            while ((index = buffer.indexOf('\n\n')) >= 0) {
              var frame = buffer.slice(0, index);
              buffer = buffer.slice(index + 2);
              handleStreamFrame(frame);
            }
            return pump();
          });
        }
        return pump();
      }

      function handleStreamFrame(frame) {
        var lines = String(frame || '').split(/\r?\n/);
        var id = 0;
        var eventType = '';
        var data = [];
        for (var i = 0; i < lines.length; i++) {
          var line = lines[i];
          if (line.indexOf('id:') === 0) id = number(line.slice(3).trim());
          else if (line.indexOf('event:') === 0) eventType = line.slice(6).trim();
          else if (line.indexOf('data:') === 0) data.push(line.slice(5).replace(/^ /, ''));
        }
        if (!data.length) return;
        var payload;
        try { payload = JSON.parse(data.join('\n')); } catch (error) { return; }
        var seq = number(payload.eventSeq, id);
        if (seq && seq <= state.eventSeq) return; // duplicate or out of order
        if (payload.roomId && state.roomId && payload.roomId !== state.roomId) return;
        if (payload.bootId && state.bootId && payload.bootId !== state.bootId) {
          onServerRestart();
          return;
        }
        if (eventType === 'closed') {
          teardownSession('closed');
          state.status = STATUS.CLOSED;
          setNotice(payload.reason === 'server-closed' ? '服务器已关闭房间' : '房间已关闭');
          emit();
          return;
        }
        if (payload.snapshot) applySnapshot(payload.snapshot, { eventSeq: seq });
        if (eventType === 'transition') {
          if (payload.committed && payload.committed.kind === 'play') setNotice('');
          if (payload.reason === 'host-disconnected') setNotice('房主已离线，房间已暂停');
          if (payload.reason === 'host-reconnected') setNotice('房主已重新连接');
        }
        alignPlayback('event');
      }

      function scheduleReconnect(generation) {
        if (generation !== sessionGeneration || !isActive()) return;
        if (reconnectTimer != null) return;
        streamAttempts += 1;
        var delay = Math.min(RECONNECT_BASE_MS * Math.pow(2, streamAttempts - 1), RECONNECT_MAX_MS);
        state.streamState = 'reconnecting';
        state.synced = false;
        emit();
        reconnectTimer = timers.setTimeout(function () {
          reconnectTimer = null;
          if (generation !== sessionGeneration) return;
          // Reconnect order: calibrate the clock, take the latest authoritative
          // snapshot, only then allow actions again.
          calibrateClock().catch(function () { return null; }).then(function () {
            return refreshSnapshotQuiet();
          }).then(function () {
            if (generation !== sessionGeneration) return;
            state.synced = true;
            emit();
            connectStream();
          }).catch(function () {
            if (generation !== sessionGeneration) return;
            scheduleReconnect(generation);
          });
        }, delay);
      }

      function stopStream() {
        disarmIdleWatchdog();
        if (streamAbort) {
          try { streamAbort.abort(); } catch (error) {}
          streamAbort = null;
        }
        if (reconnectTimer != null) {
          timers.clearTimeout(reconnectTimer);
          reconnectTimer = null;
        }
      }

      /* ---------------- lifecycle ---------------- */

      function teardownSession(reason) {
        sessionGeneration += 1;
        stopStream();
        stopSampler();
        if (transitionTimer != null) {
          timers.clearTimeout(transitionTimer);
          transitionTimer = null;
        }
        transitionKey = '';
        // Blank the room before stopping the engine: the session-end hook must
        // not report a Ready(false) for a room this generation already left.
        state = blankState();
        if (playback && typeof playback.stopPlayer === 'function') {
          try { playback.stopPlayer('watch-room-' + reason); } catch (error) {}
        }
        emit();
      }

      function onServerRestart() {
        teardownSession('restart');
        state.status = STATUS.CLOSED;
        setNotice('服务器已重启，一起看房间已结束');
        emit();
      }

      function applySession(payload) {
        state.status = STATUS.ACTIVE;
        state.roomId = String(payload.roomId || '');
        state.memberId = String(payload.memberId || '');
        state.invite = String(payload.invite || '');
        state.inviteLink = state.invite ? buildInviteLink(state.roomId, state.invite) : '';
        state.clock = { offsetMs: 0, rttMs: 0, samples: 0, trusted: false, bootId: '' };
        state.revision = 0;
        state.sourceEpoch = 0;
        state.eventSeq = 0;
        state.synced = false;
        state.local = blankState().local;
        state.ready = false;
        clearMessages();
        applySnapshot(payload.snapshot);
        state.isOwner = state.ownerMemberId === state.memberId;
        emit();
      }

      function createRoom(request) {
        request = request || {};
        if (!request.itemId || !request.mediaSourceId) {
          return Promise.reject(new Error('watch-room: itemId and mediaSourceId are required'));
        }
        teardownSession('replace');
        var generation = sessionGeneration;
        state.status = STATUS.CREATING;
        emit();
        return api(API_PREFIX + '/Rooms', {
          method: 'POST',
          body: JSON.stringify({
            itemId: String(request.itemId),
            mediaSourceId: String(request.mediaSourceId),
            positionTicks: Math.max(0, Math.round(number(request.positionTicks, 0)))
          })
        }).then(function (payload) {
          if (generation !== sessionGeneration) return null;
          applySession(payload);
          afterSessionStart(generation);
          return getState();
        }).catch(function (error) {
          if (generation !== sessionGeneration) return null;
          state.status = STATUS.IDLE;
          failRequest('创建房间失败', error);
          return null;
        });
      }

      function joinRoom(roomId, invite) {
        if (!roomId || !invite) {
          return Promise.reject(new Error('watch-room: roomId and invite are required'));
        }
        teardownSession('replace');
        var generation = sessionGeneration;
        state.status = STATUS.JOINING;
        state.roomId = String(roomId);
        emit();
        return api(API_PREFIX + '/Rooms/' + encodeURIComponent(String(roomId)) + '/Join', {
          method: 'POST',
          body: JSON.stringify({ invite: String(invite) })
        }).then(function (payload) {
          if (generation !== sessionGeneration) return null;
          applySession(payload);
          afterSessionStart(generation);
          return getState();
        }).catch(function (error) {
          if (generation !== sessionGeneration) return null;
          state.status = STATUS.IDLE;
          failRequest('加入房间失败', error);
          return null;
        });
      }

      function afterSessionStart(generation) {
        return calibrateClock().catch(function (error) {
          if (generation !== sessionGeneration) return null;
          setNotice('时钟校准失败，同步操作暂不可用');
          return null;
        }).then(function () {
          if (generation !== sessionGeneration) return null;
          return refreshSnapshotQuiet();
        }).then(function () {
          if (generation !== sessionGeneration) return null;
          connectStream();
          startSampler();
          return startRoomPlayback(generation);
        });
      }

      function leaveRoom() {
        var roomId = state.roomId;
        var wasActive = isActive();
        teardownSession('leave');
        state.status = STATUS.IDLE;
        emit();
        if (!wasActive || !roomId) return Promise.resolve(false);
        return api(API_PREFIX + '/Rooms/' + encodeURIComponent(roomId) + '/Leave', { method: 'POST' })
          .then(function () { return true; })
          .catch(function () { return false; });
      }

      function closeRoom() {
        var roomId = state.roomId;
        var isOwner = state.isOwner;
        if (!roomId || !isOwner) return Promise.resolve(false);
        return api(API_PREFIX + '/Rooms/' + encodeURIComponent(roomId), { method: 'DELETE' })
          .then(function () {
            teardownSession('close');
            state.status = STATUS.IDLE;
            setNotice('房间已关闭');
            emit();
            return true;
          }).catch(function (error) {
            failRequest('关闭房间失败', error);
            return false;
          });
      }

      // The user gesture path: a browser that blocked the scheduled Play can be
      // unlocked by the member's explicit tap.
      function userReady() {
        if (!isActive()) return Promise.resolve(false);
        if (state.phase === 'playing') {
          return callPlayback('externalPlay', []).then(function () {
            var expected = currentPositionTicks();
            return callPlayback('externalSeek', [expected / TICKS_PER_SECOND]).catch(function () { return null; });
          }).then(function () {
            return sendReady(true);
          }).catch(function () {
            setNotice('仍无法开始播放，请确认浏览器允许自动播放');
            emit();
            return false;
          });
        }
        return sendReady(true);
      }

      function handleVisibility(resumed) {
        if (!isActive()) return Promise.resolve(null);
        if (resumed === false) return Promise.resolve(null);
        // Background recovery: recalibrate, take the newest snapshot and only
        // then re-run local alignment. The stream may have died meanwhile.
        return calibrateClock().catch(function () { return null; }).then(function () {
          return refreshSnapshotQuiet();
        }).then(function () {
          alignPlayback('visible');
          if (state.streamState !== 'open' && state.streamState !== 'connecting') connectStream();
          return getState();
        });
      }

      // restartPlayback re-enters the room's frozen source after the local
      // engine was stopped (member closed the player or a reload lost it).
      function restartPlayback() {
        if (!isActive()) return Promise.resolve(false);
        return startRoomPlayback(sessionGeneration);
      }

      function handlePlaybackSessionEnd(event) {
        if (!isActive()) return;
        if (event && event.generation != null && state.local.generation &&
            number(event.generation) < number(state.local.generation)) {
          return; // a superseded generation's teardown is not the room's attempt
        }
        // 'stop' is the session's internal "replace this generation" teardown:
        // the route entry emits it just before the new generation starts, so
        // the pending start attempt must survive it. A real player-page exit
        // cancels the pending start so no late Ready can be submitted.
        var reason = event && typeof event.reason === 'string' ? event.reason : '';
        if (reason !== 'stop') playbackStartSerial += 1;
        state.ready = false;
        state.local.attemptId = '';
        state.local.playing = false;
        setNotice('本地播放已停止，点按“准备”重新开始');
        if (transitionTimer != null) {
          timers.clearTimeout(transitionTimer);
          transitionTimer = null;
        }
        emit();
        void submitReady(state.sourceEpoch, '', false);
      }

      function setPlayback(adapter) {
        playback = adapter || null;
        state.local = blankState().local;
        emit();
      }

      function destroy() {
        if (destroyed) return;
        destroyed = true;
        teardownSession('destroy');
        if (typeof unsubscribeSessionEnd === 'function') unsubscribeSessionEnd();
        unsubscribeSessionEnd = null;
        listeners.clear();
      }

      if (playback && typeof playback.onSessionEnd === 'function') {
        unsubscribeSessionEnd = playback.onSessionEnd(handlePlaybackSessionEnd);
      }

      // Invite links keep the token out of the URL and the room id/invite in the
      // fragment: the browser never sends a fragment to the server.
      function buildInviteLink(roomId, invite) {
        if (!roomId || !invite) return '';
        var origin = locationRef && locationRef.origin ? locationRef.origin : '';
        return origin + '/web/#eio-watch=' + encodeURIComponent(roomId) + ':' + encodeURIComponent(invite);
      }

      emit();

      var controller = {
        subscribe: subscribe,
        getState: getState,
        createRoom: createRoom,
        joinRoom: joinRoom,
        leaveRoom: leaveRoom,
        closeRoom: closeRoom,
        sendReady: sendReady,
        userReady: userReady,
        restartPlayback: restartPlayback,
        command: command,
        retryCommand: retryCommand,
        play: function () { return command('play', state.timeline ? number(state.timeline.positionTicks) : 0); },
        pause: function () { return command('pause', 0); },
        seek: function (positionTicks) { return command('seek', Math.max(0, Math.round(number(positionTicks, 0)))); },
        refresh: refreshSnapshotQuiet,
        calibrateClock: calibrateClock,
        handleVisibility: handleVisibility,
        setPlayback: setPlayback,
        currentPositionTicks: currentPositionTicks,
        destroy: destroy
      };
      return Object.freeze(controller);
    }

    return Object.freeze({
      create: create,
      API_PREFIX: API_PREFIX,
      STATUS: STATUS,
      COMMANDS: COMMANDS,
      TICKS_PER_SECOND: TICKS_PER_SECOND,
      DRIFT_THRESHOLD_TICKS: DRIFT_THRESHOLD_TICKS,
      CORRECTION_COOLDOWN_MS: CORRECTION_COOLDOWN_MS,
      SAMPLE_INTERVAL_MS: SAMPLE_INTERVAL_MS,
      CLOCK_EMA: CLOCK_EMA,
      CLOCK_SAMPLE_COUNT: CLOCK_SAMPLE_COUNT,
      MAX_RUNTIME_TICKS: MAX_RUNTIME_TICKS,
      buildInviteLink: function (roomId, invite) {
        if (!roomId || !invite) return '';
        var origin = typeof location !== 'undefined' && location.origin ? location.origin : '';
        return origin + '/web/#eio-watch=' + encodeURIComponent(roomId) + ':' + encodeURIComponent(invite);
      }
    });
  }
));
