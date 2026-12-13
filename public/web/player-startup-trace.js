/*!
 * EIO player startup trace (UMD).
 *
 * One record per playback route generation. `playback-session.js` calls
 * `begin(generation)` before detail and wraps detail, negotiation and the
 * previous-engine cleanup in `stage(name, work)`; `player-libmedia.js` reports
 * its own load / play / first-frame / fallback facts. Every record entry is a
 * name from the closed vocabulary below, an integer millisecond count and a
 * failed flag: no URL, header, token, item id or error text is stored, so the
 * playback information panel can render a record as-is.
 *
 * A first frame is only recorded when the browser proves one: the engine's own
 * <video> element through `requestVideoFrameCallback`. Without that API
 * `observeFrame()` returns null ("not observable") and the decoder path keeps
 * libmedia's `firstVideoRendered` fact instead of inventing a frame.
 */
(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = api;
  }
  if (root && typeof root === 'object') {
    root.EIOPlayerStartupTrace = api;
  }
}(
  typeof window !== 'undefined'
    ? window
    : (typeof globalThis !== 'undefined' ? globalThis : (typeof self !== 'undefined' ? self : this)),
  function () {
    'use strict';

    var STAGES = Object.freeze(['detail', 'negotiate', 'cleanup', 'load', 'play', 'firstFrame', 'confirmed', 'fallback']);
    var MAX_ENTRIES = 8;
    var MAX_MS = 600000;

    function now() {
      return typeof performance === 'object' && performance && typeof performance.now === 'function'
        ? performance.now() : Date.now();
    }

    function readMs(value) {
      return typeof value === 'number' && Number.isFinite(value) && value > 0
        ? Math.min(Math.round(value), MAX_MS) : 0;
    }

    function isStage(name) {
      return STAGES.indexOf(name) >= 0;
    }

    /**
     * @param {{now?: Function}} [options] `now` is a monotonic clock; tests use
     *   it to make durations deterministic.
     */
    function create(options) {
      var clock = options && typeof options.now === 'function' ? options.now : now;
      var record = null;
      var frame = null;

      // Unbinding is synchronous and idempotent: a removed <video> may reject
      // the cancel call, which cannot change the fact that the frame is gone.
      function cancelFrame() {
        if (!frame) return;
        var entry = frame;
        frame = null;
        if (typeof entry.video.cancelVideoFrameCallback === 'function') {
          try { entry.video.cancelVideoFrameCallback(entry.handle); } catch (error) { /* detached element */ }
        }
        if (entry.signal) entry.signal.removeEventListener('abort', entry.onAbort);
      }

      function mark(name, amount, failed) {
        if (!record || !isStage(name)) return;
        record.stages.push({ name: name, ms: readMs(amount), failed: failed === true });
        if (record.stages.length > MAX_ENTRIES) record.stages.shift();
        record.cursorAt = clock();
        record.at = record.cursorAt - record.startedAt;
      }

      function begin(generation) {
        cancelFrame();
        record = {
          generation: Number.isSafeInteger(generation) && generation >= 0 ? generation : null,
          startedAt: clock(),
          cursorAt: 0,
          at: 0,
          stages: [],
        };
        record.cursorAt = record.startedAt;
      }

      /**
       * Measures one existing await (promise) or thunk. The measured record
       * must still be the current generation when it settles: a stale attempt
       * never writes into a newer trace.
       */
      function stage(name, work) {
        if (!record || !isStage(name)) return typeof work === 'function' ? work() : work;
        var current = record;
        var startedAt = clock();
        var settled = false;
        function settle(failed) {
          if (settled) return;
          settled = true;
          if (record === current) mark(name, clock() - startedAt, failed);
        }
        var result;
        try {
          result = typeof work === 'function' ? work() : work;
        } catch (error) {
          settle(true);
          throw error;
        }
        if (result && typeof result.then === 'function') {
          return result.then(function (value) {
            settle(false);
            return value;
          }, function (error) {
            settle(true);
            throw error;
          });
        }
        settle(false);
        return result;
      }

      // Point facts (engine-confirmed first frame, session start, fallback
      // switch): the amount is the wait since the previous mark.
      function markPoint(name) {
        if (!record || !isStage(name)) return;
        mark(name, clock() - record.cursorAt, false);
      }

      function observeFrame(config) {
        var video = config && config.video;
        var signal = config && config.signal;
        var onFrame = config && typeof config.onFrame === 'function' ? config.onFrame : null;
        if (!record || !video || typeof video.requestVideoFrameCallback !== 'function') return null;
        if (signal && signal.aborted) return null;
        cancelFrame();
        var current = record;
        var entry = { video: video, signal: signal || null, handle: null, onAbort: null, onFrame: onFrame };
        entry.onAbort = function () { if (frame === entry) cancelFrame(); };
        entry.handle = video.requestVideoFrameCallback(function () {
          if (frame !== entry) return;
          frame = null;
          if (entry.signal) entry.signal.removeEventListener('abort', entry.onAbort);
          if (record !== current) return;
          mark('firstFrame', clock() - record.cursorAt, false);
          if (entry.onFrame) entry.onFrame();
        });
        frame = entry;
        if (signal) signal.addEventListener('abort', entry.onAbort, { once: true });
        return entry;
      }

      function snapshot() {
        if (!record) return null;
        var stages = [];
        for (var index = 0; index < record.stages.length; index += 1) {
          var entry = record.stages[index];
          stages.push(Object.freeze({ name: entry.name, ms: entry.ms, failed: entry.failed }));
        }
        return Object.freeze({
          generation: record.generation,
          totalMs: readMs(record.at || (clock() - record.startedAt)),
          stages: Object.freeze(stages),
        });
      }

      function cancel() {
        cancelFrame();
        record = null;
      }

      return Object.freeze({ begin: begin, stage: stage, mark: markPoint, observeFrame: observeFrame,
        snapshot: snapshot, cancel: cancel });
    }

    return Object.freeze({ create: create, STAGES: STAGES });
  }
));
