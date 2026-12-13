/*!
 * EIO playback room seam (UMD) — the waitable route-startup result (I1) and the
 * local-transport lock (I2) used by the watch party.
 *
 * Extracted from playback-session.js so that file stays inside the repository
 * size limit. This module owns only two pieces of session-adjacent state and
 * never touches the engine, the network or the DOM:
 *
 *  - one startup result per real /play route generation. playItem only
 *    navigates; the router creates the player generation in a later task, so a
 *    room must be able to wait for the generation that confirmed load/source/
 *    pause instead of reading a snapshot too early. An in-flight generation is
 *    rejected as superseded when a newer one begins; a failure that already tore
 *    its generation down is remembered for the next await.
 *  - a boolean lock the room UI pushes when a room becomes active/inactive. The
 *    session turns it into disabled template controls plus behavioural guards;
 *    the room's own host command channel does not pass through it.
 *
 * Exposed as `window.EIOPlaybackRoomSeam` (or `globalThis` outside a browser) and
 * as `module.exports`. `create({ ref, computed, toasts })` requires the same Vue
 * factories the session receives; the returned controller is frozen.
 */
(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = api;
  }
  if (root && typeof root === 'object') {
    root.EIOPlaybackRoomSeam = api;
  }
}(
  typeof window !== 'undefined' ? window : (typeof globalThis !== 'undefined' ? globalThis : this),
  function () {
    'use strict';

    function create(deps) {
      deps = deps || {};
      var ref = deps.ref;
      var computed = deps.computed;
      if (typeof ref !== 'function' || typeof computed !== 'function') {
        throw new TypeError('playback-room-seam: ref/computed are required');
      }
      var toasts = deps.toasts || { push: function () {} };

      var startupRecord = null; // in-flight { generation, promise, succeed, fail }
      var lastStartup = null;   // { generation, ok, result | error } of the newest one
      var startupWaiters = new Set(); // callers waiting for the next generation
      // A route failure that already tore its generation down (the teardown
      // bumps the session generation) can no longer match lastStartup; the next
      // awaitPlaybackStart() must still receive that error instead of waiting
      // forever. A new playItem clears it.
      var pendingFailure = null;

      function startupError(reason) {
        var error = new Error(reason === 'cancelled'
          ? '播放启动已取消'
          : '播放启动已被更新的一代取代');
        error.name = 'PlaybackStartupError';
        error.reason = reason;
        return error;
      }

      function copyResult(result) {
        return result ? Object.assign({}, result) : null;
      }

      // buildResult normalizes the engine facts the room reported Ready on. It
      // returns a copy, so the caller cannot reach the engine through it.
      function buildResult(generation, facts) {
        var info = facts || {};
        return {
          generation: generation,
          itemId: info.itemId || null,
          mediaSourceId: info.mediaSourceId || null,
          attemptId: info.attemptId || null,
          started: true,
          buffering: false,
          paused: !info.playing,
          playing: !!info.playing,
          positionTicks: Number(info.positionTicks) || 0,
          durationTicks: Number(info.durationTicks) || 0,
          rate: Number(info.rate) || 1
        };
      }

      // A teardown that ends the player page cancels callers still waiting for
      // a generation to begin; an internal restart is followed by a new one.
      function leavesPlayerPage(endReason) {
        var reason = String(endReason || '');
        return reason === 'exit' || reason === 'route-leave' || reason === 'logout'
          || reason === 'unmount' || reason.indexOf('watch-room-') === 0;
      }

      // beginStartup opens the waitable result of one real route generation.
      // Callers that asked before the router began are attached to it; a still
      // in-flight previous generation is rejected as superseded.
      function beginStartup(generation) {
        pendingFailure = null;
        if (startupRecord && !startupRecord.settled) {
          startupRecord.fail(startupError('superseded'));
        }
        var resolve;
        var reject;
        var promise = new Promise(function (res, rej) { resolve = res; reject = rej; });
        // Ordinary playback never awaits this result: its public entry point
        // keeps the historical "failure is shown in the in-page error card and
        // the returned promise resolves" contract. A rejected generation (start
        // failure, supersede, cancel) must therefore not surface as an unhandled
        // rejection. Consumers (the room layer's awaitPlaybackStart) still
        // observe the rejection through the returned promise.
        promise.catch(function () {});
        var record = {
          generation: generation,
          settled: false,
          promise: promise,
          succeed: function (result) {
            if (record.settled) return;
            record.settled = true;
            lastStartup = { generation: generation, ok: true, result: copyResult(result) };
            resolve(copyResult(result));
          },
          fail: function (error) {
            if (record.settled) return;
            record.settled = true;
            lastStartup = { generation: generation, ok: false, error: error };
            reject(error);
          }
        };
        startupRecord = record;
        var waiters = Array.from(startupWaiters);
        startupWaiters.clear();
        waiters.forEach(function (waiter) {
          // Attach as a consumer so a rejection is never reported as unhandled.
          promise.then(waiter.resolve, waiter.reject);
        });
        return record;
      }

      // awaitPlaybackStart resolves with the live generation's startup result, or
      // with the next one when the router has not begun yet.
      function awaitPlaybackStart(currentGeneration) {
        if (startupRecord && startupRecord.generation === currentGeneration && !startupRecord.settled) {
          return startupRecord.promise;
        }
        if (lastStartup && lastStartup.generation === currentGeneration) {
          return lastStartup.ok
            ? Promise.resolve(copyResult(lastStartup.result))
            : Promise.reject(lastStartup.error);
        }
        if (pendingFailure) {
          var failure = pendingFailure.error;
          pendingFailure = null;
          return Promise.reject(failure);
        }
        return new Promise(function (resolve, reject) {
          startupWaiters.add({ resolve: resolve, reject: reject });
        });
      }

      function failWaiters(error) {
        if (!startupWaiters.size) return;
        var waiters = Array.from(startupWaiters);
        startupWaiters.clear();
        waiters.forEach(function (waiter) { waiter.reject(error); });
      }

      function cancelStartup(reason, cancelWaiters) {
        if (startupRecord && !startupRecord.settled) startupRecord.fail(startupError(reason));
        startupRecord = null;
        if (cancelWaiters) failWaiters(startupError('cancelled'));
      }

      function rememberFailure(error) { pendingFailure = { error: error }; }
      function clearRememberedFailure() { pendingFailure = null; }

      /* ---- local transport lock (I2) ---- */

      var roomActive = ref(false);
      var roomTransportLocked = computed(function () { return roomActive.value === true; });
      var lockNoticeAt = 0;

      // setRoomActive is pushed by watch-room-ui.js when the room state becomes
      // active/inactive. Idempotent: repeated emits do not churn the template.
      function setRoomActive(active) {
        var next = active === true;
        if (roomActive.value === next) return next;
        roomActive.value = next;
        if (next) {
          // A drag/preview started before the room became active must not be
          // committed to the engine afterwards; the session clears its own seek
          // state on top of this flag change.
          lockNoticeAt = 0;
          if (typeof deps.onLock === 'function') deps.onLock();
        }
        return next;
      }

      function roomTransportBlocked() {
        return roomActive.value === true;
      }

      function notifyRoomLocked() {
        if (!toasts || typeof toasts.push !== 'function') return;
        var now = Date.now();
        if (now - lockNoticeAt < 2000) return;
        lockNoticeAt = now;
        toasts.push({ message: '一起看房间中播放由房主控制，普通播放控件已锁定', kind: '' });
      }

      return Object.freeze({
        beginStartup: beginStartup,
        buildResult: buildResult,
        leavesPlayerPage: leavesPlayerPage,
        awaitPlaybackStart: awaitPlaybackStart,
        failWaiters: failWaiters,
        cancelStartup: cancelStartup,
        rememberFailure: rememberFailure,
        clearRememberedFailure: clearRememberedFailure,
        setRoomActive: setRoomActive,
        roomTransportBlocked: roomTransportBlocked,
        roomTransportLocked: roomTransportLocked,
        notifyRoomLocked: notifyRoomLocked
      });
    }

    return Object.freeze({ create: create });
  }
));
