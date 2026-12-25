/* Emby-In-One Web client — playback orchestration helpers (V1.4.4-rc3).
 *
 * Owns the parts of the /play entry flow that must stay out of the already
 * oversized app.js: the pending source/options handoff, the non-blocking
 * episode queue, partial-result detection and the bounded engine-cleanup
 * budget. These helpers hold pure state only; app.js supplies fetching and
 * reactive setters.
 *
 * Work package A acceptance:
 *  - the queue never blocks PlaybackInfo / engine start and can never reject;
 *  - pending selection is consumed synchronously by the entry that uses it;
 *  - a compatibility retry uses only the refreshed TranscodingUrl;
 *  - an engine destroy that overruns its budget is a visible failure instead
 *    of silently stacking decoders.
 */
(function () {
  'use strict';

  const DEFAULT_CLEANUP_BUDGET_MS = 5000;

  // Work package E reports a partial merged candidate set as a recognisable
  // error that still carries the usable items. Single point of truth so every
  // call site agrees on the contract.
  function isPartialResults(error) {
    return !!error && error.name === 'PartialResultsError' && Array.isArray(error.items);
  }

  function partialItems(error) {
    return isPartialResults(error) ? error.items.slice() : [];
  }

  // The router entry stores the chosen source/options for the next play
  // request. startPlayerFromRoute consumes them synchronously so a failed or
  // superseded attempt can never leak its selection into a later request.
  function createPendingSelection() {
    let mediaSourceId = null;
    let options = {};
    return {
      set(id, next) { mediaSourceId = id || null; options = next || {}; },
      peek() { return { mediaSourceId, options }; },
      consume() {
        const current = { mediaSourceId, options };
        mediaSourceId = null;
        options = {};
        return current;
      },
      clear() { mediaSourceId = null; options = {}; },
    };
  }

  // Episode queue: navigation only. start() never rejects — playback does not
  // depend on the full-series list — and a late result is dropped unless its
  // serial, the abort signal and the caller's validity check still match.
  // A partial list keeps the loaded episodes but is never reported as the
  // complete ordered queue.
  function createEpisodeQueue(handlers = {}) {
    let serial = 0;
    return {
      invalidate() { serial++; },
      serial() { return serial; },
      async start(item, signal, isValid) {
        const token = ++serial;
        const alive = () => token === serial && !signal?.aborted && (!isValid || isValid());
        try {
          const episodes = await handlers.load(item, signal);
          if (!alive()) return { token, stale: true };
          handlers.succeed(episodes, { complete: true });
          return { token, episodes, complete: true };
        } catch (error) {
          if (!alive()) return { token, stale: true };
          if (error?.name === 'AbortError') { handlers.abort?.(); return { token, aborted: true }; }
          if (isPartialResults(error)) {
            const items = partialItems(error);
            handlers.succeed(items, { complete: false, error });
            return { token, episodes: items, complete: false, error };
          }
          handlers.fail(error);
          return { token, error };
        }
      },
    };
  }

  // A forced compatibility retry must use the TranscodingUrl returned by this
  // PlaybackInfo call. The original stream path is never a substitute, so a
  // response without a transcode URL fails visibly instead of replaying the
  // same direct file.
  function compatibleStream(mediaSource) {
    const url = mediaSource?.TranscodingUrl;
    if (!url) {
      return { ok: false, message: '上游未提供可用的兼容播放（转码）流，无法强制转码。' };
    }
    return { ok: true, url, fallbackUrl: null };
  }

  // Bounded engine cleanup coordination. app.js tracks every destroy() promise
  // before a new engine may be created; waitForIdle() gives the previous
  // generation a budget and reports a timeout/failure instead of quietly
  // creating another decoder.
  //
  // A deadline or pipeline stop failure clears only on its own confirmed
  // release. Neither navigation nor unrelated cleanup can unblock a decoder.
  function createCleanupGate(options = {}) {
    const budgetMs = Number(options.budgetMs) || DEFAULT_CLEANUP_BUDGET_MS;
    const setTimer = options.setTimeout || setTimeout;
    const clearTimer = options.clearTimeout || clearTimeout;
    const warn = options.warn || (error => console.warn('Player cleanup failed', error));
    let chain = Promise.resolve();
    let outstanding = 0;
    const failures = new Set();

    function track(cleanup) {
      outstanding++;
      const settled = Promise.resolve(cleanup).then(
        () => ({ ok: true }),
        error => {
          const failure = { error };
          failures.add(failure);
          const deadline = error?.name === 'EngineTeardownError' && error.wedged;
          if ((deadline || error?.name === 'PipelineStopError') && error.cleanupComplete) {
            error.cleanupComplete.then(() => failures.delete(failure), () => {});
          }
          warn(error);
          return { ok: false, error };
        },
      ).then(result => { outstanding--; return result; });
      chain = chain.then(() => settled);
      return settled;
    }

    function failed(reason = 'failed') {
      return { ok: false, reason, error: failures.values().next().value?.error, outstanding };
    }

    function waitOutstanding(budget) {
      if (!outstanding) return Promise.resolve({ ok: true, outstanding: 0 });
      return new Promise(resolve => {
        let done = false;
        const timer = setTimer(() => finish({ ok: false, reason: 'timeout', outstanding }), budget);
        function finish(result) {
          if (done) return;
          done = true;
          clearTimer(timer);
          resolve(result);
        }
        function check() {
          if (done) return;
          if (outstanding > 0) { chain.then(check); return; }
          finish({ ok: true, outstanding: 0 });
        }
        chain.then(check);
      });
    }

    async function waitForIdle(budget = budgetMs) {
      if (failures.size) return failed();
      const result = await waitOutstanding(Number(budget) || budgetMs);
      // A timeout keeps its outstanding entry: the barrier stays up and the
      // next attempt waits again instead of starting a second decoder.
      if (!result.ok) return result;
      if (failures.size) return failed();
      return result;
    }

    return {
      track,
      waitForIdle,
      get outstanding() { return outstanding; },
      get unsafe() { return failures.size > 0; },
    };
  }

  // Track indexes are local to one media source. The error card can change
  // its target without changing which source supplied the stored indexes.
  function createRetry({ playerUI, roomSeam, playingItem, playSrc, playItem }) {
    function context() {
      const error = playerUI.error;
      return (error && 'value' in error ? error.value : error)?.retryContext;
    }

    function selectErrorSource(id) {
      const retry = context();
      if (!retry) return;
      if (!('trackSourceId' in retry)) retry.trackSourceId = retry.mediaSourceId || playSrc.value?.Id;
      retry.mediaSourceId = id;
    }

    function retryPlayback(compatible = false) {
      if (roomSeam.roomTransportBlocked()) { roomSeam.notifyRoomLocked(); return; }
      const retry = context();
      const item = retry?.item || playingItem.value;
      if (!item) return;
      const previous = item.Id === playingItem.value?.Id ? playSrc.value?.Id : null;
      const target = retry?.mediaSourceId || (compatible && previous) || null;
      const tracks = retry?.trackSourceId || retry?.mediaSourceId || previous;
      const same = tracks === (target || item.MediaSources?.[0]?.Id || previous);
      playerUI.reset();
      playItem(item, target, {
        startSeconds: retry?.startSeconds, paused: retry?.paused,
        playbackRate: retry?.playbackRate,
        audioIndex: same ? retry?.audioIndex : undefined,
        subtitleIndex: same ? retry?.subtitleIndex : undefined,
        forceTranscode: compatible ? true : undefined,
      });
    }

    return { retryPlayback, selectErrorSource };
  }

  function createTrackSwitches({
    captureSelection, playItem, playerUI, rateUI, trackBusy, playAudioIndex, wasmSubTrack, toasts, safeError,
  }) {
    async function switchVersion(id) {
      const selection = captureSelection();
      if (!selection || id === selection.sourceId) return;
      if (playerUI.busy || trackBusy.value) return;
      const { instance, item, current, ownsPlayer } = selection;
      trackBusy.value = true;
      playerUI.begin('version');
      try {
        await playItem(item, id, { startSeconds: instance.positionTicks / 10000000,
          paused: !instance.playing, playbackRate: rateUI.playbackRate.value });
      } catch (e) {
        if (!current()) return;
        toasts.push({ message: '版本切换失败：' + safeError(e), kind: 'error' });
      } finally {
        if (ownsPlayer()) trackBusy.value = false;
      }
    }

    async function selectAudio(index) {
      const selection = captureSelection();
      if (!selection || index === playAudioIndex.value) return;
      if (playerUI.busy || trackBusy.value) return;
      const { instance, item, current, ownsPlayer } = selection;
      trackBusy.value = true;
      try {
        let switched = false;
        try { switched = await instance.selectAudio(index); } catch (e) { switched = false; }
        if (!current()) return;
        if (switched) { playAudioIndex.value = index; playerUI.end(); return; }
        playerUI.begin('audio');
        await playItem(item, selection.sourceId, { audioIndex: index,
          subtitleIndex: wasmSubTrack.value, startSeconds: instance.positionTicks / 10000000,
          paused: !instance.playing, forceTranscode: !!instance.core?.isHls?.(),
          playbackRate: rateUI.playbackRate.value });
      } catch (e) {
        if (!current()) return;
        toasts.push({ message: '音轨切换失败：' + safeError(e), kind: 'error' });
      } finally {
        if (ownsPlayer()) trackBusy.value = false;
      }
    }

    return { switchVersion, selectAudio };
  }

  window.EIOPlayback = {
    createTrackSwitches,
    createRetry,
    DEFAULT_CLEANUP_BUDGET_MS,
    isPartialResults,
    partialItems,
    createPendingSelection,
    createEpisodeQueue,
    compatibleStream,
    createCleanupGate,
  };
})();
