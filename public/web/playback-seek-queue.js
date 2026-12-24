/*!
 * EIO playback seek queue (UMD) — the seek half of the playback session.
 *
 * Extracted from playback-session.js (which had grown past the repository's
 * 1300-line hard limit): that module keeps the player lifecycle, this one keeps
 * seek serialization, the scrub-commit debounce and the seek watchdog. The
 * behaviour is the previous inlined one, with its dropped-settlement gaps closed.
 *
 * The engine rejects overlapping seeks ("player is seeking now"), so exactly one
 * seek runs at a time and the newest target is queued. Every caller's settle
 * callback is invoked exactly once:
 *  - the in-flight seek settles with its real result (success or failure);
 *  - a queued seek for the same target coalesces onto that result and is never
 *    reported as success when the engine seek failed;
 *  - a queued different target is started once the in-flight seek settles;
 *  - a superseded target, a teardown/cancel and the watchdog settle the waiters
 *    they drop instead of leaving their promises pending forever.
 *
 * Exposed as `window.EIOPlaybackSeek` (or `globalThis` outside a browser) and as
 * `module.exports`. The session injects the engine accessor, the room-lock
 * predicate and the reporting callbacks; this module never touches storage and
 * never reads page state.
 */
(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = api;
  }
  if (root && typeof root === 'object') {
    root.EIOPlaybackSeek = api;
  }
}(
  typeof window !== 'undefined' ? window : (typeof globalThis !== 'undefined' ? globalThis : this),
  function () {
    'use strict';

    var DEFAULT_WATCHDOG_MS = 35000;
    var COMMIT_DELAY_MS = 0;

    // Wraps one caller's settle callback so it can never run twice, whatever
    // combination of completion, supersede and teardown races reaches it.
    function settleOnce(fn) {
      var done = false;
      return function (result) {
        if (done) return;
        done = true;
        try { fn(result); } catch (error) { /* caller errors must not break the queue */ }
      };
    }

    function create(deps) {
      deps = deps || {};
      var getPlayer = deps.getPlayer;
      if (typeof getPlayer !== 'function') {
        throw new TypeError('playback-seek-queue: getPlayer is required');
      }
      var isBlocked = typeof deps.isBlocked === 'function' ? deps.isBlocked : function () { return false; };
      var onApplied = typeof deps.onApplied === 'function' ? deps.onApplied : null;
      var onError = typeof deps.onError === 'function' ? deps.onError : null;
      var timers = deps.timers || {
        setTimeout: function (fn, ms) { return setTimeout(fn, ms); },
        clearTimeout: function (handle) { return clearTimeout(handle); }
      };
      var getWatchdogMs = typeof deps.getWatchdogMs === 'function'
        ? deps.getWatchdogMs
        : function () {
          var configured = typeof window !== 'undefined' ? Number(window.EIO_SEEK_WATCHDOG_MS) : NaN;
          var budget = Number(getPlayer()?.options?.seekTimeout);
          return configured > 0 ? configured : Math.max(DEFAULT_WATCHDOG_MS, Math.min(budget || 0, 60000) + 5000);
        };

      var commitTimer = null;
      var commitTarget = null;
      var inFlight = null; // { instance, target, settles }
      var queued = null;   // { target, settles }
      var watchdogTimer = null;
      var loadingTimer = null;
      var loading = false;
      var needsRefresh = false; // a failed seek left the shown position unconfirmed

      function showPending() {
        deps.onPosition?.(pendingTarget());
        // Re-armed while loading too: a recovery may have ended the overlay
        // before the next queued target turns out to be slow as well.
        if (loadingTimer != null || !deps.onLoading) return;
        loadingTimer = timers.setTimeout(function () {
          loadingTimer = null;
          if (!isCurrent(inFlight)) return;
          loading = true;
          deps.onLoading(true, inFlight.instance);
        }, 450);
      }

      function finishDisplay(instance) {
        if (pendingTarget() != null) return;
        if (loadingTimer != null) timers.clearTimeout(loadingTimer);
        loadingTimer = null;
        if (instance && getPlayer() === instance) {
          // TIME is suppressed by the core while seeking. On failure read
          // the playhead again, after notifying the user, even when paused.
          if (needsRefresh) {
            try { instance.refreshSeekPosition?.(); } catch (_) { /* retain last confirmed sample */ }
          }
          deps.onPosition?.((Number(instance.positionTicks) || 0) / 10000000);
          if (loading) deps.onLoading(false, instance);
        }
        loading = needsRefresh = false;
      }

      function pendingTarget() {
        if (commitTarget != null) return commitTarget;
        if (queued != null) return queued.target;
        return inFlight != null ? inFlight.target : null;
      }

      function isCurrent(record) {
        return record != null && inFlight === record && getPlayer() === record.instance;
      }

      function settleAll(settles, result) {
        var list = settles || [];
        for (var i = 0; i < list.length; i++) list[i](result);
      }

      function clearWatchdog() {
        if (watchdogTimer != null) {
          timers.clearTimeout(watchdogTimer);
          watchdogTimer = null;
        }
      }

      function notifyError(error) {
        if (!onError) return;
        try { onError(error); } catch (callerError) { /* reporting must not break the queue */ }
      }

      function start(target, settles) {
        var instance = getPlayer();
        if (!instance) {
          settleAll(settles, { ok: false, error: new Error('no-active-playback') });
          return;
        }
        var record = { instance: instance, target: target, settles: settles };
        inFlight = record;
        showPending();
        clearWatchdog();
        watchdogTimer = timers.setTimeout(function () {
          watchdogTimer = null;
          if (!isCurrent(record)) return;
          // The engine seek never settled. Release the queue so later seeks are
          // attempted instead of being queued forever, and settle every waiter
          // that is dropped with it instead of leaving a promise pending.
          var timedOut = { ok: false, error: new Error('seek-timeout') };
          notifyError(new Error('跳转超时'));
          inFlight = null;
          var dropped = queued;
          queued = null;
          needsRefresh = true;
          finishDisplay(instance);
          settleAll(record.settles, timedOut);
          if (dropped != null) settleAll(dropped.settles, timedOut);
        }, getWatchdogMs());

        var operation;
        try {
          operation = instance.seek(target);
        } catch (error) {
          if (isCurrent(record)) {
            if (error && error.name !== 'AbortError') notifyError(error);
            complete(record, { ok: false, error: error });
          }
          return;
        }
        Promise.resolve(operation).then(function () {
          if (!isCurrent(record)) return; // cancelled/superseded: waiters settled elsewhere
          var positionTicks = Number(instance.positionTicks) || 0;
          if (onApplied) {
            try { onApplied(instance, positionTicks); } catch (callerError) { /* reporting is best effort */ }
          }
          complete(record, { ok: true, positionTicks: positionTicks });
        }, function (error) {
          if (!isCurrent(record)) return;
          if (error && error.name !== 'AbortError') notifyError(error);
          complete(record, { ok: false, error: error });
        });
      }

      function complete(record, result) {
        if (inFlight !== record) return; // already settled by cancel/timeout
        clearWatchdog();
        inFlight = null;
        settleAll(record.settles, result);
        var next = queued;
        queued = null;
        if (result.ok) needsRefresh = false;
        else if (result.error?.name !== 'AbortError') needsRefresh = true;
        if (next == null) return finishDisplay(record.instance);
        if (next.target === record.target) {
          // The engine already sought to this exact target: coalesce onto the
          // real result instead of issuing a duplicate seek. A failed seek must
          // never be reported as success to the coalesced waiter.
          finishDisplay(record.instance);
          settleAll(next.settles, result);
          return;
        }
        start(next.target, next.settles);
      }

      // request runs (or queues) one engine seek. settle is optional: the scrub
      // path owns no external promise, while the room/watch-party transport
      // needs the confirmed engine completion.
      function request(target, settle) {
        var settleFn = typeof settle === 'function' ? settleOnce(settle) : null;
        var instance = getPlayer();
        if (!instance) {
          if (settleFn) settleFn({ ok: false, error: new Error('no-active-playback') });
          return;
        }
        if (inFlight != null) {
          if (queued == null || queued.target !== target) {
            // A different queued target is superseded: settle it instead of
            // silently dropping its waiter.
            if (queued != null) settleAll(queued.settles, { ok: false, error: new Error('superseded') });
            queued = { target: target, settles: [] };
          }
          if (settleFn) queued.settles.push(settleFn);
          deps.onPosition?.(target);
          return;
        }
        start(target, settleFn ? [settleFn] : []);
      }

      // commit debounces the scrub path: a drag produces many intermediate
      // values and only the last one is worth a real engine seek.
      function commit(seconds) {
        if (isBlocked()) return;
        commitTarget = seconds;
        if (commitTimer != null) return;
        commitTimer = timers.setTimeout(function () {
          commitTimer = null;
          var target = commitTarget;
          commitTarget = null;
          if (getPlayer() && !isBlocked()) request(target, null);
          else finishDisplay(getPlayer());
        }, COMMIT_DELAY_MS);
      }

      // cancel is the generation teardown: no pending timer, queued target or
      // in-flight seek may survive it, and every waiter it drops is settled.
      function cancel(reason) {
        var message = typeof reason === 'string' && reason ? reason : 'stale-generation';
        var failure = { ok: false, error: new Error(message) };
        if (commitTimer != null) {
          timers.clearTimeout(commitTimer);
          commitTimer = null;
        }
        commitTarget = null;
        clearWatchdog();
        if (inFlight != null) {
          var active = inFlight;
          inFlight = null;
          settleAll(active.settles, failure);
        }
        if (queued != null) {
          var pending = queued;
          queued = null;
          settleAll(pending.settles, failure);
        }
        finishDisplay(null);
      }

      return Object.freeze({
        request: request,
        commit: commit,
        cancel: cancel,
        pendingTarget: pendingTarget
      });
    }

    return Object.freeze({
      create: create,
      DEFAULT_WATCHDOG_MS: DEFAULT_WATCHDOG_MS
    });
  }
));
