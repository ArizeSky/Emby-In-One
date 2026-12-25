/* Emby-In-One player: native MP4, streaming libmedia, upstream HLS fallback. */
(function () {
  'use strict';

  function abortError(message) {
    return new DOMException(message || 'Playback cancelled', 'AbortError');
  }

  // Telemetry data modules (EIOPlayerBuffer/EIOPlayerProgress) are optional page
  // scripts. A deployment without them, a blocked script or a global mismatch
  // keeps explicit unknown values instead of a guess.
  function telemetryRoot() {
    if (typeof window !== 'undefined' && window) return window;
    if (typeof globalThis !== 'undefined' && globalThis) return globalThis;
    return null;
  }

  function telemetryApi(name) {
    try {
      const root = telemetryRoot();
      if (!root) return null;
      const api = root[name];
      return api && typeof api === 'object' ? api : null;
    } catch (error) { return null; }
  }

  // Buffered telemetry is bounded exactly like the data modules: more than 128
  // entries is unknown, not a truncated list.
  const MAX_BUFFER_RANGES = 128;

  function finiteEpoch(value) {
    return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0 ? value : null;
  }

  function unknownBuffered(epoch) {
    return { status: 'unknown', ranges: [], epoch: epoch };
  }

  // Copies a snapshot's ranges into plain numbers. Anything malformed means the
  // answer is unknown, never a truncated or partially trusted range list.
  function copyRanges(ranges) {
    if (!Array.isArray(ranges)) return null;
    if (ranges.length > MAX_BUFFER_RANGES) return null;
    const out = [];
    for (let index = 0; index < ranges.length; index++) {
      const item = ranges[index];
      if (!item || typeof item !== 'object') return null;
      const start = item.start;
      const end = item.end;
      if (typeof start !== 'number' || typeof end !== 'number') return null;
      if (!Number.isFinite(start) || !Number.isFinite(end)) return null;
      if (start < 0 || end < start) return null;
      out.push({ start: start, end: end });
    }
    return out;
  }

  // Every engine seek is bounded. A caller may pick a smaller or larger
  // per-call budget, but a missing/non-positive/non-finite value falls back to
  // the interactive default and nothing may exceed the hard upper bound.
  const DEFAULT_SEEK_TIMEOUT_MS = 30000;
  const MAX_SEEK_TIMEOUT_MS = 60000;

  function normalizeSeekTimeout(value, fallback) {
    const fallbackValue = Number(fallback);
    const safeFallback = Number.isFinite(fallbackValue) && fallbackValue > 0
      ? fallbackValue : DEFAULT_SEEK_TIMEOUT_MS;
    const candidate = Number(value);
    const base = Number.isFinite(candidate) && candidate > 0 ? candidate : safeFallback;
    return Math.min(base, MAX_SEEK_TIMEOUT_MS);
  }

  // Labels are diagnostics only, so an unexpected value is replaced instead of
  // being copied into an error or a log.
  function normalizeSeekLabel(value) {
    return typeof value === 'string' && /^[A-Za-z][A-Za-z0-9_-]{0,31}$/.test(value)
      ? value : 'seek';
  }

  // Bounded retries for the final domain release: only let a settling free land.
  const DOMAIN_RELEASE_RETRY_LIMIT = 3;
  const DOMAIN_RELEASE_RETRY_MS = 25;

  // C1 engine trace, consumed by player-playback-info.js through the session.
  // Only enums, booleans and numbers leave the engine here: no URL, header,
  // capability token, source object or diagnostic ever enters this record. The
  // session owns the view model; this is the raw, generation-stamped fact
  // record of the current load attempt.
  function emptyPlaybackTrace(generation) {
    return Object.freeze({
      generation: generation,
      phase: 'idle',          // idle | attempting | confirmed
      branch: 'unknown',      // original | compatibility | unknown
      engineKind: 'unknown',  // native | libmedia | unknown
      mse: null,              // confirmed libmedia MSE flag
      hls: null,              // confirmed libmedia HLS flag
      width: null,            // engine-confirmed decoded width
      height: null,           // engine-confirmed decoded height
      dualCache: null,        // { requested, api, candidate, active }
      reason: 'unknown',      // finite EIO fallback reason
    });
  }

  // The only transport/reason pair an engine attempt may be started with. An
  // unsupported caller value degrades to the original-source branch instead of
  // inventing a compatibility stream.
  function playbackChoice(choice) {
    var branch = choice && choice.transport === 'compatibility' ? 'compatibility' : 'original';
    var reason = choice && (choice.reason === 'user-request'
      || choice.reason === 'engine-start-failed'
      || choice.reason === 'engine-runtime-failed') ? choice.reason : 'unknown';
    return { branch: branch, reason: reason };
  }

  function readCoreFlag(core, name) {
    try {
      return typeof core?.[name] === 'function' ? core[name]() === true : null;
    } catch (error) { return null; }
  }

  class EIOPlayer {
    constructor(container, subtitleSettings, startupTrace) {
      this.container = container;
      this.subtitleSettings = subtitleSettings || null;
      // Optional session-owned startup trace; null when the script is unavailable.
      this._startupTrace = startupTrace || null;
      // Vue owns the controls; each engine owns only its separate host.
      this.host = document.createElement('div');
      this.host.className = 'absolute inset-0 eio-player-surface';
      container.prepend(this.host);
      this.mode = 'native';
      this.core = null;
      this.video = null;
      this.playing = false;
      this.duration = 0;
      this.positionTicks = 0;
      this.subtitleIndex = -1;
      this._subtitleStateKnown = true;
      this._abort = new AbortController();
      this._destroyed = false;
      this._fallbackUsed = false;
      this._recovering = false;
      // User intent is player state, not engine state: replacing the engine
      // during a runtime fallback must not reset volume or resume playback
      // that the user had explicitly paused.
      this._volume = 1;
      this._pauseRequested = false;
      this._playbackTrace = emptyPlaybackTrace(0);
      this._engineGeneration = 0;
      this._seekQueue = null;
      this._bumpEngineGeneration();
      this._subtitleAbort = null;
      this._subtitleTimer = null;
      this._subtitleSerial = 0;
      this._defaultSubtitle = null;
      // Sticky teardown latch. Once an old decoder fails to release within the
      // deadline, creating another engine would leak a live decoder (and its
      // canvas/audio device) behind the new one, so it stays blocked until the
      // orphaned destroy actually settles.
      this._engineWedged = null;
      this._teardownToken = null;
      this._cleanup = null;
      // Engine exits are per generation; a later teardown joins them instead of
      // releasing the ownership domain ahead of them.
      this._teardownTail = null;
      this._teardownsInFlight = 0;
      this._pendingEngineExits = new Map();
      this._domainRelease = { status: 'idle', attempts: 0, lastCode: null };
      this._domainReleaseDeferred = false;
      this._domainReleaseRetryTimer = null;
      this.audioError = null;
      this.onProgress = this.onEnded = this.onError = this.onState = null;
      this._bindTelemetryEvents();
    }

    async load(url, mediaSource, item, options = {}) {
      this.mediaSource = mediaSource;
      this.item = item;
      this.options = options;
      this.duration = (item.RunTimeTicks || mediaSource.RunTimeTicks || 0) / 10000000;
      this.url = new URL(url, location.origin).href;
      this.fallbackUrl = options.fallbackUrl && new URL(options.fallbackUrl, location.origin).href;
      this._assertEngineUsable();
      // A new load owns a new fact record: the previous source's confirmed
      // transport/engine/reason must not survive into this attempt.
      this._playbackTrace = emptyPlaybackTrace(this._engineGeneration);
      this.subtitles = new EIOSubtitles(this);
      // Bind before the default track is resolved: the saved text style and the
      // (zero) session offset must already apply to the first selection, and
      // every rebuilt engine re-applies them through the same binding.
      this.subtitleSettings?.bind(this.subtitles, this);
      try { await this._attempt(this.url, options.playbackChoice); }
      catch (error) {
        this._checkAlive();
        let failure = error;
        // A strict-plan refusal means this media is outside strict dual-cache
        // coverage, not that the stream is unplayable: retry the same stream
        // once on baseline MSE before spending a server transcode.
        if (this._declinesStrictDualCache(failure)) {
          try { await this._restartEngine(this.url, options.playbackChoice); failure = null; }
          catch (retryError) { this._checkAlive(); failure = retryError; }
        }
        if (failure) {
          if (!this.fallbackUrl || this.fallbackUrl === this.url) throw failure;
          await this._fallback('engine-start-failed');
        }
      }
      this._checkAlive();
      // A player can be loaded again after a wedged engine finally releases.
      // Replace the previous monitoring pair instead of orphaning it, otherwise
      // destroy() only clears the newest timers and the old interval keeps the
      // host process alive forever.
      clearInterval(this._progressTimer);
      clearInterval(this._decodeTimer);
      this._progressTimer = setInterval(() => this.onProgress?.(this.positionTicks), 10000);
      this._decodeTimer = setInterval(() => {
        const core = this.core;
        if (core && !this._recovering) this._requireHardware(core).catch(error => this._runtimeError(error));
      }, 5000);
      const subtitles = mediaSource.MediaStreams?.filter(s => s.Type === 'Subtitle') || [];
      const declared = mediaSource.DefaultSubtitleStreamIndex;
      const listed = declared === -1 || subtitles.some(s => s.Index === declared);
      const selected = options.subtitleIndex ?? (listed ? declared : subtitles.find(s => s.IsDefault)?.Index);
      // Default subtitles use their own deadline and signal: a slow font/track
      // fetch must never hold up or fail a playable picture.
      if (selected != null) this._startDefaultSubtitle(selected);
      this._emitState({ loading: false });
    }

    _checkAlive() {
      if (this._destroyed) throw abortError();
    }

    // Startup-trace adapter: the trace measures an existing promise/thunk and
    // never changes what this player does. Without a trace the work just runs.
    _traceStage(name, work) {
      return this._startupTrace ? this._startupTrace.stage(name, work) : work();
    }

    // Strict dual-cache is requested for this player and not yet declined.
    _strictDualCacheRequested() {
      return this.options?.eioDualCache?.enabled === true && !this._dualCacheDecline;
    }

    // Typed capability refusal, never ordinary budget pressure. Recorded once,
    // so every later engine of this player runs baseline MSE.
    _declinesStrictDualCache(error) {
      if (!this._strictDualCacheRequested() || error?.code !== 'EIO_MSE_PLAN_UNSUPPORTED') return false;
      const planReason = typeof error.planReason === 'string' ? error.planReason : null;
      this._dualCacheDecline = Object.freeze({ code: error.code, planReason });
      console.warn('[eio] EIO_MSE_PLAN_UNSUPPORTED' + (planReason ? ' (' + planReason + ')' : '')
        + ': strict dual-cache does not cover this media; retrying the same stream on baseline MSE');
      return true;
    }

    // Cleanup gate for the host app: a wedged engine is still alive, so no new one may start.
    isEngineWedged() {
      return this._engineWedged != null;
    }

    get engineTeardown() {
      const pendingGenerations = Array.from(this._pendingEngineExits.keys());
      const wedged = this._engineWedged;
      return {
        released: !wedged && pendingGenerations.length === 0, wedged: !!wedged,
        error: wedged ? wedged.error : null, since: wedged ? wedged.since : null,
        generation: wedged ? wedged.generation : null, pendingGenerations,
      };
    }

    _assertEngineUsable() {
      if (!this._engineWedged) return;
      const error = new Error('旧播放引擎仍未释放：' + (this._engineWedged.error?.message || '未知原因'));
      error.name = 'EngineTeardownError';
      error.wedged = true;
      throw error;
    }

    _wedgeEngine(error) {
      // Never overwrite the first latch: the earliest failure carries the
      // original diagnostics and the generation that still holds resources.
      if (this._engineWedged) return;
      this._engineWedged = { error, since: Date.now(), generation: this._engineGeneration, token: this._teardownToken };
    }

    _captureSharedMediaDomain(core) {
      if (typeof core?.getEioSharedMediaDomain !== 'function') {
        // Interface-missing is an environment/version mismatch, not a runtime
        // failure of an existing domain: degrade to baseline playback instead
        // of wedging the player. Only this branch degrades; a present
        // interface that fails later is a real error and still throws.
        if (this.options?.eioDualCache?.enabled === true) {
          console.warn('[eio] EIO_SHARED_DOMAIN_INTERFACE_MISSING: shared media ownership interface is unavailable; dual-cache requested but unsupported, falling back to baseline playback');
          this.options.eioDualCache = undefined;
        }
        return;
      }
      const domain = core.getEioSharedMediaDomain();
      if (!domain) return;
      if (this._eioOwnershipDomain && this._eioOwnershipDomain.domainId !== domain.domainId) {
        const error = new Error('Playback rebuild attempted to replace the ownership domain');
        error.code = 'EIO_SHARED_DOMAIN_CONFIG_CHANGED';
        throw error;
      }
      // Keep the descriptor even after teardown: completion is not byte credit.
      // The next core verifies the physical domain before reusing this table.
      if (!this._eioOwnershipDomain) this._eioOwnershipDomain = domain;
    }

    async _releaseCore(core, generation, startup) {
      const timeout = Number(this.options?.destroyTimeout ?? this.options?.engineTeardownTimeout) || 4000;
      const token = { generation: generation };
      this._teardownToken = token;
      // Cancel only pending network work. Startup can still attach the domain.
      if (startup) core.eioAbortStartupHttp?.();
      const exit = Promise.resolve(startup).catch(() => {}).then(() => {
        this._captureSharedMediaDomain(core);
        return core.destroy();
      });
      this._pendingEngineExits.set(generation, exit);
      exit.then(() => {
        this._pendingEngineExits.delete(generation);
        if (this._teardownToken === token) this._teardownToken = null;
        if (this._engineWedged?.token === token) this._engineWedged = null;
      }, () => {
        this._pendingEngineExits.delete(generation);
        if (this._teardownToken === token) this._teardownToken = null;
      });
      let timer;
      const guard = new Promise((_, reject) => {
        timer = setTimeout(() => {
          const error = new Error('旧解码器销毁超时（' + timeout + 'ms）');
          error.name = 'EngineTeardownError';
          error.wedged = true;
          error.generation = generation;
          error.engineExit = exit;
          if (this._teardownToken === token) this._wedgeEngine(error);
          reject(error);
        }, timeout);
        timer.unref?.();
      });
      try { return await Promise.race([exit, guard]); }
      finally { clearTimeout(timer); }
    }

    _bumpEngineGeneration() {
      telemetryApi('EIOPlayerBuffer')?.forget?.(this);
      this._engineGeneration++;
      if (this._playbackTrace) {
        this._playbackTrace = Object.freeze({
          ...this._playbackTrace, generation: this._engineGeneration,
        });
      }
      this._seekQueue?.controller.abort();
      // A queue belongs to one engine generation. Replacing it guarantees a
      // hung seek from the old core cannot block seeks on the new core.
      this._seekQueue = {
        generation: this._engineGeneration,
        tail: Promise.resolve(),
        controller: new AbortController(),
      };
      return this._engineGeneration;
    }

    _isCurrentEngine(core, video, generation) {
      return !this._destroyed && generation === this._engineGeneration
        && this.core === core && this.video === video;
    }

    _isCurrentQueue(queue, generation) {
      return !this._destroyed && queue === this._seekQueue
        && generation === this._engineGeneration;
    }

    async _awaitBounded(value, timeout, signal, metadata = {}) {
      const promise = Promise.resolve(value);
      const timeoutMs = normalizeSeekTimeout(timeout, DEFAULT_SEEK_TIMEOUT_MS);
      const label = normalizeSeekLabel(metadata.label);
      const attempt = metadata.attempt || null;
      promise.catch(() => {}); // Observe a rejection after timeout or teardown.
      let timer, onAbort;
      const guard = new Promise((_, reject) => {
        timer = setTimeout(() => {
          if (attempt) attempt.timedOut = true;
          const error = new Error(label === 'play' || label === 'pause' ? '播放控制超时' : '跳转超时');
          error.name = 'TimeoutError';
          error.label = label;
          error.timeoutMs = timeoutMs;
          reject(error);
        }, timeoutMs);
        timer.unref?.();
        onAbort = () => reject(abortError());
        if (signal.aborted) onAbort();
        else signal.addEventListener('abort', onAbort, { once: true });
      });
      try { return await Promise.race([promise, guard]); }
      finally {
        clearTimeout(timer);
        signal.removeEventListener('abort', onAbort);
      }
    }

    // Seeks and transport controls share this per-generation queue. A control
    // requested during load waits for that bounded startup before touching the
    // engine; jobs read current state when they execute.
    _coordinateSeek(job, options = {}) {
      const queue = this._seekQueue;
      if (!queue || this._destroyed) return Promise.reject(abortError());
      const generation = queue.generation;
      const timeout = normalizeSeekTimeout(options.timeout,
        normalizeSeekTimeout(this.options?.seekTimeout, 10000));
      const label = normalizeSeekLabel(options.label);
      const run = async () => {
        if (queue.startup) await queue.startup;
        if (!this._isCurrentQueue(queue, generation)) throw abortError();
        if (this._startupError) throw this._startupError;
        const attempt = {
          core: this.core,
          video: this.video,
          generation,
          signal: queue.controller.signal,
          timedOut: false,
        };
        // An adapter timeout does not settle the underlying native operation.
        // Keep joining that operation before another control touches the core.
        const previous = queue.active;
        const result = (async () => {
          if (previous) await previous;
          if (attempt.timedOut || !this._isCurrentQueue(queue, generation)) throw abortError();
          return job(attempt);
        })();
        queue.active = result.then(() => {}, () => {});
        return this._awaitBounded(result, timeout, queue.controller.signal, { label, attempt });
      };
      const result = queue.tail.then(run, run);
      queue.tail = result.then(() => {}, () => {});
      return result;
    }

    _emitState(extra = {}) {
      if (this._destroyed || !this.onState) return;
      // Frozen telemetry fields are written last so a caller-supplied `extra`
      // can never replace a measured value with an assumed one.
      this.onState?.({ mode: this.mode, playing: this.playing, time: this.positionTicks / 10000000,
        duration: this.duration, ...extra,
        playbackRate: this.playbackRate,
        buffered: this._bufferedSnapshot(),
        sourceBitrateMbps: this._sourceBitrateMbps(),
        receiveRate: this._receiveRate(),
        playbackInfo: this._playbackTrace });
    }

    // Commits the successful attempt's delivery/engine facts. Only the current
    // generation may commit, and only the attempt itself (never a pause/seek/
    // rate state) can turn an "attempting" record into a confirmed one.
    _confirmPlaybackTrace(generation) {
      const trace = this._playbackTrace;
      if (this._destroyed || generation !== this._engineGeneration
          || !trace || trace.phase !== 'attempting') return;
      if (this.mode === 'native' && this.video) {
        const width = Math.round(Number(this.video.videoWidth));
        const height = Math.round(Number(this.video.videoHeight));
        this._playbackTrace = Object.freeze({
          ...trace, phase: 'confirmed', engineKind: 'native',
          width: Number.isFinite(width) && width > 0 ? width : null,
          height: Number.isFinite(height) && height > 0 ? height : null,
        });
        return;
      }
      const core = this.core;
      if (!core) return;
      const size = this._readVideoSize(core);
      this._playbackTrace = Object.freeze({
        ...trace, phase: 'confirmed', engineKind: 'libmedia',
        mse: readCoreFlag(core, 'isMSE'),
        hls: readCoreFlag(core, 'isHls'),
        width: size.width, height: size.height,
        dualCache: this._probeDualCache(core),
      });
    }

    // Decoded size the libmedia engine already read. A missing/throwing
    // `getStreams()` stays unknown rather than guessing from the source list.
    _readVideoSize(core) {
      try {
        const streams = core.getStreams?.();
        const video = Array.isArray(streams)
          ? streams.find(stream => String(stream?.mediaType).toLowerCase() === 'video')
          : null;
        const width = Math.round(Number(video?.codecparProxy?.width));
        const height = Math.round(Number(video?.codecparProxy?.height));
        return {
          width: Number.isFinite(width) && width > 0 ? width : null,
          height: Number.isFinite(height) && height > 0 ? height : null,
        };
      } catch (error) {
        return { width: null, height: null };
      }
    }

    // Lightweight dual-cache facts of the engine that actually loaded. Only the
    // existing active-config interface is queried here; the full dual-cache
    // snapshot is deliberately never polled from a state commit point.
    _probeDualCache(core) {
      const facts = {
        requested: this.options?.eioDualCache?.enabled === true,
        api: 'missing',
        candidate: null,
        active: null,
        declined: !!this._dualCacheDecline,
        planReason: this._dualCacheDecline?.planReason || null,
      };
      if (!core) return facts;
      try {
        if (typeof core.isEioDualCacheCandidate === 'function') {
          facts.candidate = core.isEioDualCacheCandidate() === true;
        }
      } catch (error) { facts.candidate = null; }
      try {
        if (typeof core.getEioDualCacheActive === 'function') {
          facts.api = 'available';
          const active = core.getEioDualCacheActive();
          facts.active = !!active && typeof active === 'object';
        }
      } catch (error) { facts.active = null; }
      return facts;
    }

    // Buffered ranges keep growing while playback is paused and neither progress
    // nor durationchange bubbles, so one capture listener per event on the owned
    // host refreshes the state. It is installed once in the constructor, adds no
    // timer and is removed with the player's abort signal.
    _bindTelemetryEvents() {
      const host = this.host;
      if (!host || typeof host.addEventListener !== 'function') return;
      const refresh = event => this._onTelemetryEvent(event);
      for (const type of ['progress', 'loadedmetadata', 'durationchange']) {
        host.addEventListener(type, refresh, { capture: true, signal: this._abort.signal });
      }
    }

    _onTelemetryEvent(event) {
      if (this._destroyed) return;
      const host = this.host;
      if (!host || typeof host.contains !== 'function') return;
      const target = event && event.target;
      if (!target || target === host) return;
      // Only media elements owned by this host may refresh this player's state.
      if (host.contains(target) !== true) return;
      this._emitState({ bufferOnly: event.type === 'progress' });
    }

    // Thin wiring to the optional EIOPlayerBuffer module. A missing module or a
    // throwing snapshot must never disturb playback: it degrades to an explicit
    // unknown, never to a fake known-empty range list.
    _bufferedSnapshot() {
      let epoch = null;
      try {
        epoch = finiteEpoch(this._engineGeneration);
        const api = telemetryApi('EIOPlayerBuffer');
        if (!api || typeof api.snapshot !== 'function') return unknownBuffered(epoch);
        const snapshot = api.snapshot(this);
        if (!snapshot || typeof snapshot !== 'object') return unknownBuffered(epoch);
        if (snapshot.status !== 'ok') return unknownBuffered(epoch);
        // The real helper always stamps its captured generation. An explicit
        // epoch must match this engine; a stale one is unknown and may never be
        // rewritten with the current generation. Only an old/fake adapter that
        // omits the property keeps the compatibility fallback.
        if ('epoch' in snapshot) {
          const snapshotEpoch = finiteEpoch(snapshot.epoch);
          if (snapshotEpoch === null || snapshotEpoch !== epoch) return unknownBuffered(epoch);
        }
        const ranges = copyRanges(snapshot.ranges);
        if (!ranges) return unknownBuffered(epoch);
        // Range getters can run arbitrary code. If they swap the engine while
        // the list is copied, the copied ranges belong to the old decoder and
        // must not be reported as a current ok snapshot.
        const currentEpoch = finiteEpoch(this._engineGeneration);
        if (currentEpoch !== epoch) return unknownBuffered(currentEpoch);
        return { status: 'ok', ranges: ranges, epoch: epoch };
      } catch (error) {
        return unknownBuffered(epoch);
      }
    }

    // Source bitrate: only the selected MediaSource `Bitrate` (bits/s) through the
    // progress module, which divides by 1e6. No bandwidth or download estimate.
    _sourceBitrateMbps() {
      try {
        const api = telemetryApi('EIOPlayerProgress');
        if (!api || typeof api.getSourceBitrateMbps !== 'function') return null;
        const mbps = api.getSourceBitrateMbps(this.mediaSource);
        return typeof mbps === 'number' && Number.isFinite(mbps) && mbps > 0 ? mbps : null;
      } catch (error) { return null; }
    }

    // Frozen receiving placeholder. The real receiving sample has not passed its
    // PoC gate, so this stays unknown: IO byte counters, tick bandwidth or bitrate
    // never stand in for delivered response bytes, and unknown is never 0.
    _receiveRate() {
      let epoch = null;
      try { epoch = finiteEpoch(this._engineGeneration); } catch (error) { epoch = null; }
      return { status: 'unknown', bytesPerSec: null, epoch: epoch, sampledAt: null };
    }

    _canNativePlay(url) {
      if (/\.m3u8(?:\?|$)/i.test(url)) return false;
      const streams = this.mediaSource.MediaStreams || [];
      const video = streams.find(s => s.Type === 'Video');
      const audio = streams.find(s => s.Type === 'Audio');
      const container = (this.mediaSource.Container || '').toLowerCase();
      if (this.options.audioIndex >= 0 && streams.filter(s => s.Type === 'Audio').length > 1) return false;
      if (this.options.audioIndex >= 0 && this.options.audioIndex !== audio?.Index) return false;
      return ['mp4', 'm4v'].includes(container) && ['h264', 'avc'].includes(video?.Codec?.toLowerCase())
        && (!audio || ['aac', 'mp3'].includes(audio.Codec?.toLowerCase()));
    }

    async _attempt(url, choice) {
      this._checkAlive();
      this._assertEngineUsable();
      this._startupError = null;
      const chosen = playbackChoice(choice);
      const engineKind = this._canNativePlay(url) ? 'native' : 'libmedia';
      // Engine construction bumps the generation synchronously, so the trace is
      // stamped with the generation of the engine this attempt really builds.
      const pending = this._traceStage('load',
        () => (engineKind === 'native' ? this._native(url) : this._libmedia(url)));
      const attemptGeneration = this._engineGeneration;
      this._playbackTrace = Object.freeze({
        ...this._playbackTrace, generation: attemptGeneration, phase: 'attempting',
        branch: chosen.branch, engineKind: engineKind, reason: chosen.reason,
        mse: null, hls: null, width: null, height: null, dualCache: null,
      });
      // Early states may only say "attempting"; delivery/engine are committed
      // after this attempt succeeds on the current generation.
      this._emitState({ loading: true, message: this._fallbackUsed ? '正在加载转码流…' : '正在加载媒体…' });
      // A timed-out or failed attempt must invalidate its own generation: the
      // old core.load()/play() continuation may settle later and must not
      // resurrect an engine that the user or watchdog already abandoned.
      const invalidate = (error) => {
        if (!this._destroyed && attemptGeneration === this._engineGeneration) {
          this._startupError = error;
          this._bumpEngineGeneration();
        }
      };
      let timer, onAbort;
      const cancelled = new Promise((_, reject) => {
        timer = setTimeout(() => {
          const error = new Error('媒体加载超时');
          invalidate(error);
          reject(error);
        }, this.options.loadTimeout || 20000);
        onAbort = () => reject(abortError());
        this._abort.signal.addEventListener('abort', onAbort, { once: true });
      });
      const startup = Promise.race([pending, cancelled]);
      this._seekQueue.startup = startup;
      try { await startup; }
      catch (error) { invalidate(error); throw error; }
      finally {
        clearTimeout(timer);
        this._abort.signal.removeEventListener('abort', onAbort);
      }
      this._confirmPlaybackTrace(attemptGeneration);
    }

    _native(url) {
      const generation = this._bumpEngineGeneration();
      this.mode = 'native';
      const video = this.video = document.createElement('video');
      video.controls = false;
      video.playsInline = true;
      video.volume = this._volume;
      video.className = 'absolute inset-0 w-full h-full';
      this.host.append(video);
      const signal = this._abort.signal;
      const current = () => this._isCurrentEngine(null, video, generation);
      video.addEventListener('timeupdate', () => {
        if (current()) this._updateTime(video.currentTime);
      }, { signal });
      video.addEventListener('play', () => {
        if (current()) { this.playing = true; this._emitState(); }
      }, { signal });
      video.addEventListener('pause', () => {
        if (current()) { this.playing = false; this._emitState(); }
      }, { signal });
      video.addEventListener('volumechange', () => { if (current()) this._emitState(); }, { signal });
      video.addEventListener('ratechange', () => { if (current()) this._emitState(); }, { signal });
      video.addEventListener('ended', () => { if (current()) this.onEnded?.(); }, { signal });
      return new Promise((resolve, reject) => {
        let ready = false;
        video.addEventListener('error', () => {
          if (!current()) return;
          const error = new Error('视频解码失败 (' + (video.error?.code || 0) + ')');
          if (!ready) reject(error); else this._runtimeError(error);
        }, { signal });
        video.addEventListener('loadedmetadata', async () => {
          if (!current()) return;
          this.duration = Number.isFinite(video.duration) ? video.duration : this.duration;
          ready = true;
          try {
            if (this.playbackRate !== 1) await this.setPlaybackRate(this.playbackRate);
            if (!current()) return;
            await this._traceStage('play', () => video.play());
          } catch (error) {
            if (!current()) return;
            if (error.name !== 'NotAllowedError') { reject(error); return; }
          }
          if (current()) resolve();
        }, { once: true, signal });
        // Bind before src: requestVideoFrameCallback must be queued for the
        // first real frame; it is the only proof of a rendered frame on this path.
        this._startupTrace?.observeFrame({ video, signal });
        video.src = url;
      });
    }

    async _libmedia(url) {
      const generation = this._bumpEngineGeneration();
      this.mode = 'libmedia';
      if (typeof AVPlayer !== 'function') await window.EIOPlayerAssets.libmedia();
      this._checkAlive();
      if (generation !== this._engineGeneration) return;
      const lifecycle = this._realmLifecycle();
      if (lifecycle) await lifecycle.acquirePipelines(this, generation);
      this._checkAlive();
      if (generation !== this._engineGeneration) return;
      const core = this.core = new AVPlayer({
        ...(this._strictDualCacheRequested() ? {
          eioDualCache: { ...this.options.eioDualCache },
          ...(this._eioOwnershipDomain ? { eioSharedMediaDomain: this._eioOwnershipDomain } : {}),
        } : {}),
        container: this.host,
        wasmBaseUrl: new URL('/web/vendor/web/libmedia/wasm', location.origin).href,
        enableWebCodecs: true,
        enableHardware: true,
        enableWorker: true,
        // libmedia checks MIME support before this callback. Prefer browser
        // playback whenever possible, leaving decoded canvas for other codecs.
        checkUseMSE: () => true,
        preLoadTime: 2, // The selected strict MSE path raises its own fill target.
      });
      core.setVolume?.(this._volume);
      let resolveFrame, rejectFrame;
      const firstFrame = new Promise((resolve, reject) => { resolveFrame = resolve; rejectFrame = reject; });
      firstFrame.catch(() => {});
      // A core can emit an error while load()/play() is still pending. Waiting
      // for that operation first hid the real error behind our 20s watchdog.
      let rejectStartup;
      const startupFailure = new Promise((_, reject) => { rejectStartup = reject; });
      startupFailure.catch(() => {});
      const current = () => this._isCurrentEngine(core, null, generation);
      let started = false;
      core.on('firstVideoRendered', () => { if (current()) { started = true; this._startupTrace?.mark('firstFrame'); resolveFrame(); } });
      core.on('firstAudioRendered', () => {
        if (current() && !core.hasVideo()) { started = true; resolveFrame(); }
      });
      core.on('error', error => {
        if (!current()) return;
        if (!started) { rejectFrame(error); rejectStartup(error); } else this._runtimeError(error);
      });
      core.on('time', ms => { if (current()) this._updateTime(Number(ms) / 1000); });
      core.on('played', () => { if (current()) { this.playing = true; this._emitState(); } });
      core.on('paused', () => { if (current()) { this.playing = false; this._emitState(); } });
      core.on('ended', () => { if (current()) this.onEnded?.(); });
      this._resize = new ResizeObserver(() => {
        if (current()) core.resize(this.host.clientWidth, this.host.clientHeight);
      });
      this._resize.observe(this.host);
      const ext = /\.m3u8(?:\?|$)/i.test(url) ? 'm3u8' : (this.mediaSource.Container || 'mkv');
      this._coreStartup = core.load(url, { ext, maxProbeDuration: 2 });
      await Promise.race([this._coreStartup, startupFailure]);
      if (!current()) return;
      const duration = Number(core.getDuration()) / 1000;
      if (duration > 0) this.duration = duration;
      // MSE renders into a <video> in this host; observe it before play().
      this._startupTrace?.observeFrame({ video: this.host.querySelector?.('video'), signal: this._abort.signal });
      this._coreStartup = core.play({ audio: true, video: true, subtitle: true });
      await this._traceStage('play', () => Promise.race([this._coreStartup, startupFailure]));
      if (!current()) return;
      if (this.playbackRate !== 1) {
        await this.setPlaybackRate(this.playbackRate);
        if (!current()) return;
      }
      // MSE uses HTMLMediaElement.play(), which resolves once playback starts;
      // libmedia's decoder-only firstVideoRendered event is not emitted there.
      if (core.isMSE()) { started = true; resolveFrame(); }
      core.setSubtitleEnable(false);
      await firstFrame;
      if (!current()) return;
      await this._requireHardware(core);
      if (!current()) return;
      if (this.options.audioIndex >= 0) {
        // Confirm the applied track before reporting it.
        const audioApplied = await this.selectAudio(this.options.audioIndex);
        if (!current()) return;
        if (!audioApplied && !core.isHls() && !this.audioError) this._audioUnavailable('音轨无法在本地引擎中应用');
      }
      // A deep link may reach play() without a browser user gesture.
      if (!core.isMSE() && core.isSuspended()) { this.playing = false; this._emitState(); }
    }

    _updateTime(seconds) {
      this.positionTicks = Math.round(seconds * 10000000);
      this.subtitles?.render(seconds);
      this._emitState({ timeTick: true });
    }

    async _requireHardware(core) {
      if (this._destroyed || this.core !== core || core.isMSE()) return;
      const stream = core.getStreams().find(s => s.mediaType?.toLowerCase() === 'video');
      const size = stream?.codecparProxy;
      if (!size || size.width * size.height <= 1920 * 1080) return;
      // v1.3.1 exposes the decoder pipeline's actual choice. isConfigSupported
      // alone cannot tell whether a decoder subsequently fell back to software.
      const tasks = await core.VideoDecoderThread?.getTasksInfo?.();
      if (this.core !== core || this._destroyed) return;
      if (!tasks?.length || tasks.some(task => !task.hardware)) {
        throw new Error('高分辨率视频缺少硬件解码，请使用兼容播放');
      }
    }

    _cancelSubtitleWork() {
      this._subtitleSerial++;
      this._subtitleAbort?.abort();
      this._subtitleAbort = null;
      if (this._subtitleTimer != null) {
        clearTimeout(this._subtitleTimer);
        this._subtitleTimer = null;
      }
    }

    _audioUnavailable(message) {
      this.audioError = message;
      this._emitState({ audioError: message });
    }

    async _fallback(reason) {
      this._fallbackUsed = true;
      this._startupTrace?.mark('fallback');
      // The compatibility stream is displayed only once this attempt succeeds;
      // until then the trace stays on the "attempting" compatibility branch.
      await this._restartEngine(this.fallbackUrl, { transport: 'compatibility', reason: reason });
    }

    // Rebuilds the engine on `url` and restores position, volume and pause.
    async _restartEngine(url, choice) {
      const seconds = this.positionTicks / 10000000;
      // Capture user intent before replacing the engine. The new engine gets
      // its own default state, so restoring only the timestamp would resume
      // audio that the user had paused and reset the volume.
      const volume = this._volume;
      const paused = this._pauseRequested;
      this._cancelSubtitleWork();
      this.subtitles?.clear();
      this._subtitleStateKnown = this.subtitleIndex < 0;
      await this._resetEngine();
      this._checkAlive();
      await this._attempt(url, choice);
      this._checkAlive();
      this.setVolume(volume);
      if (seconds > 0) await this.seek(seconds);
      this._checkAlive();
      if (paused) await this.pause();
    }

    async _runtimeError(error) {
      if (this._destroyed || this._recovering) return;
      if (!this._fallbackUsed && this._declinesStrictDualCache(error)) {
        this._recovering = true;
        // The refusal can come from the seek itself: reopen at its target.
        if (this._seekingTo != null) this.positionTicks = Math.round(this._seekingTo.target * 10000000);
        try {
          await this._restartEngine(this.url, this.options.playbackChoice);
          if (this.subtitleIndex >= 0) this._startDefaultSubtitle(this.subtitleIndex);
          this._recovering = false;
          this._emitState({ loading: false });
          return;
        } catch (retryError) { error = retryError; }
        finally { this._recovering = false; }
      }
      if (!this._fallbackUsed && this.fallbackUrl && this.fallbackUrl !== this.url) {
        this._recovering = true;
        try {
          await this._fallback('engine-runtime-failed');
          // Re-select subtitles in the background. A slow or broken subtitle
          // must not keep a recovered picture in the loading/error path.
          if (this.subtitleIndex >= 0) this._startDefaultSubtitle(this.subtitleIndex);
          this._recovering = false;
          this._emitState({ loading: false });
          return;
        } catch (fallbackError) { error = fallbackError; }
        finally { this._recovering = false; }
      }
      if (!this._destroyed) this.onError?.(error?.message || String(error));
    }

    _startDefaultSubtitle(index) {
      const generation = this._engineGeneration;
      const pending = this.selectSubtitle(index, { timeout: this.options.subtitleTimeout ?? 8000 });
      // selectSubtitle reports ordinary failures through onState itself.
      // Keep this chain handled even when destroy/fallback aborts it.
      this._defaultSubtitle = pending.then(() => {}, error => {
        if (error?.name === 'AbortError' || this._destroyed || generation !== this._engineGeneration) return;
        this._emitState({ subtitleError: '字幕加载失败：' + (error?.message || String(error)) });
      });
    }

    async selectSubtitle(index, options = {}) {
      this._checkAlive();
      const normalized = Number(index);
      const generation = this._engineGeneration;
      const requestSerial = ++this._subtitleSerial;
      this._subtitleStateKnown = false;
      this._subtitleAbort?.abort();
      const controller = new AbortController();
      this._subtitleAbort = controller;
      const timeout = Number(options.timeout ?? this.options?.subtitleTimeout) || 8000;
      const current = () => !this._destroyed && generation === this._engineGeneration
        && requestSerial === this._subtitleSerial && this._subtitleAbort === controller;
      let timedOut = false;
      let localTimer;
      const timeoutGuard = new Promise((_, reject) => {
        localTimer = setTimeout(() => {
          timedOut = true;
          controller.abort();
          reject(new Error('字幕加载超时'));
        }, timeout);
        localTimer.unref?.();
        this._subtitleTimer = localTimer;
      });
      const request = Promise.resolve().then(() => this.subtitles.select(normalized, { signal: controller.signal, ...options }));
      request.catch(() => {});
      try {
        const result = await Promise.race([request, timeoutGuard]);
        // Generation alone is insufficient: a superseded request on the same
        // engine may finish late and must not rewrite subtitleIndex/onState.
        if (!current()) throw abortError();
        if (result === false) {
          // A missing/unsupported track is a real selection failure. Do not
          // leave the UI or subtitleIndex claiming it was applied.
          if (normalized >= 0) this._emitState({ subtitleError: '字幕轨道不可用' });
          return false;
        }
        // A local file has no server stream: report -1 so session telemetry
        // never attributes the imported track to a server index.
        this.subtitleIndex = normalized === EIOSubtitles.LOCAL_INDEX ? -1 : normalized;
        this._subtitleStateKnown = true;
        this._emitState({ subtitleIndex: this.subtitleIndex });
        return true;
      } catch (error) {
        if (!current()) throw abortError();
        if (timedOut) {
          this._emitState({ subtitleError: '字幕加载超时' });
          return false;
        }
        if (error?.name === 'AbortError') throw error;
        this._emitState({ subtitleError: '字幕加载失败：' + (error?.message || String(error)) });
        return false;
      } finally {
        clearTimeout(localTimer);
        if (this._subtitleTimer === localTimer) this._subtitleTimer = null;
        if (this._subtitleAbort === controller) this._subtitleAbort = null;
      }
    }

    async selectAudio(index) {
      this._checkAlive();
      const core = this.core;
      const generation = this._engineGeneration;
      // HLS audio is baked by the upstream request: false is no failure here.
      if (!core || core.isHls()) return false;
      const tracks = core.getStreams().filter(s => s.mediaType?.toLowerCase() === 'audio');
      const listed = this.mediaSource.MediaStreams?.filter(s => s.Type === 'Audio') || [];
      const stream = tracks.length === 1 && listed.length === 1
        ? (index === listed[0].Index ? tracks[0] : null) : tracks.find(s => s.index === index);
      if (!stream) {
        this._audioUnavailable('音轨轨道不存在或无法应用');
        return false;
      }
      if (core.getSelectedAudioStreamId() !== stream.id) await core.selectAudio(stream.id);
      if (!this._isCurrentEngine(core, null, generation)) throw abortError();
      const applied = core.getSelectedAudioStreamId?.();
      if (applied != null && applied !== stream.id) {
        this._audioUnavailable('音轨未能切换到所选轨道');
        return false;
      }
      this.audioIndex = index;
      this.options.audioIndex = index;
      this.audioError = null;
      this._emitState();
      return true;
    }

    // Emby progress describes the engine we are actually using, independently
    // of the client identity selected for the upstream. Unknown track mappings
    // are omitted rather than treating a requested index as an applied one.
    get playbackState() {
      const core = this.core;
      const video = this.video;
      const live = this.mediaSource?.IsInfiniteStream === true
        || video?.duration === Infinity || core?.isLive?.() === true;
      const state = {
        PositionTicks: this.positionTicks, IsPaused: !this.playing,
        CanSeek: Number.isFinite(this.duration) && this.duration > 0 && !live,
        PlayMethod: this._fallbackUsed || this.options?.playMethod === 'Transcode' ? 'Transcode' : 'DirectStream',
        PlaybackRate: core?.getPlaybackRate?.() ?? video?.playbackRate ?? this.playbackRate,
        SubtitleStreamIndex: this._subtitleStateKnown ? this.subtitleIndex : undefined,
      };
      if (Number.isFinite(this.duration) && this.duration > 0) state.RunTimeTicks = Math.round(this.duration * 10000000);
      const volume = core?.getVolume?.() ?? video?.volume ?? this._volume;
      if (typeof volume === 'number' && Number.isFinite(volume)) {
        state.VolumeLevel = Math.round(Math.max(0, Math.min(1, volume)) * 100);
        state.IsMuted = video?.muted === true || volume === 0;
      }
      if (core && !core.isHls?.()) {
        const selected = core.getSelectedAudioStreamId?.();
        // getStreams() is unsafe before libmedia selects a track.
        if (selected != null && selected !== -1) {
          const tracks = core.getStreams?.().filter(s => s.mediaType?.toLowerCase() === 'audio') || [];
          const audio = tracks.find(s => s.id === selected);
          const listed = this.mediaSource?.MediaStreams?.filter(s => s.Type === 'Audio') || [];
          if (audio) state.AudioStreamIndex = tracks.length === 1 && listed.length === 1 ? listed[0].Index : audio.index;
        }
      } else if (video && state.PlayMethod !== 'Transcode') {
        const tracks = this.mediaSource?.MediaStreams?.filter(s => s.Type === 'Audio') || [];
        if (tracks.length === 1) state.AudioStreamIndex = tracks[0].Index;
      }
      return state;
    }

    get playbackRate() {
      return this._playbackRate ?? 1;
    }

    // A vendor write may throw (or read back wrong) after it already changed
    // the engine. Restore the previous rate at most once on the same engine
    // that is still current: no await, no retry loop and never a rollback on a
    // replaced generation. A failed restore reports false instead of pretending
    // the old rate was re-applied.
    _restorePlaybackRate(core, video, generation, previous) {
      const current = () => this._isCurrentEngine(core, video, generation);
      if (!current()) return false;
      try {
        if (core) core.setPlaybackRate(previous);
        else video.playbackRate = previous;
        if (!current()) return false;
        const restored = core ? core.getPlaybackRate() : video.playbackRate;
        return current() && restored === previous;
      } catch (error) { return false; }
    }

    async setPlaybackRate(rate) {
      this._checkAlive();
      const allowed = [0.5, 1, 1.25, 1.5, 2];
      if (typeof rate !== 'number' || !allowed.includes(rate)) {
        throw new TypeError('不支持的播放速度');
      }
      const generation = this._engineGeneration;
      const core = this.core;
      const video = this.video;
      // Fixed API checks run before any engine write.
      if (!core && !video) throw new Error('播放器尚未就绪');
      // Only explicit live evidence rejects: an infinite stream/duration is live,
      // while a missing or zero duration is normal for an ordinary movie.
      if (this.mediaSource?.IsInfiniteStream === true || (video && video.duration === Infinity)) {
        throw new Error('直播不支持切换播放速度');
      }
      if (core) {
        if (core.isLive?.()) throw new Error('直播不支持切换播放速度');
        if (typeof core.setPlaybackRate !== 'function' || typeof core.getPlaybackRate !== 'function') {
          throw new Error('当前引擎不支持切换播放速度');
        }
      }
      // The vendor setter/getter are synchronous. `previous` is the last
      // confirmed rate and is only used to undo a partial write.
      const previous = this.playbackRate;
      const current = () => this._isCurrentEngine(core, video, generation);
      let actual;
      try {
        if (core) {
          core.setPlaybackRate(rate);
          actual = core.getPlaybackRate();
        } else {
          video.playbackRate = rate;
          actual = video.playbackRate;
        }
      } catch (error) {
        if (current()) this._restorePlaybackRate(core, video, generation, previous);
        throw error;
      }
      if (!current()) throw abortError();
      if (actual !== rate) {
        // A mismatched readback is not applied state: restore once, but always
        // keep the fixed diagnostic even when the restore cannot confirm.
        this._restorePlaybackRate(core, video, generation, previous);
        throw new Error('无法应用播放速度');
      }
      // Only a confirmed request updates the cache; failures keep the last
      // confirmed rate instead of claiming the requested one.
      this._playbackRate = actual;
      this._emitState();
      return actual;
    }

    async play() {
      this._checkAlive();
      return this._coordinateSeek(async ({ core, video, generation }) => {
        if (core) {
          await core.resume();
          if (!this._isCurrentEngine(core, null, generation)) throw abortError();
          await core.play();
        } else if (video) {
          await video.play();
        } else {
          throw new Error('播放器尚未就绪');
        }
        if (!this._isCurrentEngine(core, video, generation)) throw abortError();
        this._pauseRequested = false;
        this.playing = true;
        this._emitState();
      }, { label: 'play' });
    }

    async pause() {
      this._pauseRequested = true;
      return this._coordinateSeek(async ({ core, video, generation }) => {
        if (core) await core.pause();
        else if (video) video.pause();
        else return;
        if (!this._isCurrentEngine(core, video, generation)) throw abortError();
        this._pauseRequested = true;
        this.playing = false;
        this._emitState();
      }, { label: 'pause' });
    }

    refreshSeekPosition() {
      const core = this.core, media = this.video || core?.video || core?.audio;
      const seconds = media ? media.currentTime : core?.currentTime != null ? Number(core.currentTime) / 1000 : NaN;
      if (Number.isFinite(seconds)) this._updateTime(seconds);
    }
    async seek(seconds, options = {}) {
      this._checkAlive();
      const target = Number(seconds);
      const timeout = normalizeSeekTimeout(options.timeout,
        normalizeSeekTimeout(this.options?.seekTimeout, DEFAULT_SEEK_TIMEOUT_MS));
      const label = normalizeSeekLabel(options.label);
      const request = this._latestSeek = { target };
      return this._coordinateSeek(async (attempt) => {
        if (this._destroyed || attempt.generation !== this._engineGeneration) throw abortError();
        if (attempt.core) {
          const core = attempt.core;
          const seeking = this._seekingTo = request;
          const settled = () => { if (this._seekingTo === seeking) this._seekingTo = null; };
          // The refusal that failed this seek may arrive after it, over another port.
          await core.seek(BigInt(Math.round(target * 1000))).then(settled, error => { setTimeout(settled, 1000); throw error; });
          if (!this._isCurrentEngine(core, null, attempt.generation)) throw abortError();
          // A timeout settles the caller only. A late interactive seek can
          // refresh a paused timeline from the engine, never from its target.
          const actual = core.currentTime;
          if (attempt.timedOut && (this._latestSeek !== request || label === 'resume' || actual == null)) return;
          this._updateTime(actual == null ? target : Number(actual) / 1000);
        } else if (attempt.video) {
          const video = attempt.video;
          if (this.video !== video) throw abortError();
          video.currentTime = target;
          if (attempt.timedOut) return;
          if (this.video === video) this._updateTime(target);
        } else {
          throw abortError();
        }
      }, { timeout, label });
    }

    setVolume(volume) {
      const value = Math.max(0, Math.min(1, Number(volume)));
      this._volume = Number.isFinite(value) ? value : 1;
      if (this.core) this.core.setVolume?.(this._volume);
      else if (this.video) this.video.volume = this._volume;
      this._emitState();
    }

    // Engine teardowns are ordered: a compatibility-fallback rebuild and a user
    // close can overlap, and the later one must not finish (nor release the
    // domain) while an earlier generation's decoder is still exiting.
    _resetEngine() {
      const previous = this._teardownTail;
      const run = this._teardownEngine(previous);
      this._teardownsInFlight += 1;
      run.then(() => { this._teardownsInFlight -= 1; }, () => { this._teardownsInFlight -= 1; });
      // The tail only orders teardowns and never rejects; callers still see the
      // real failure through the returned promise.
      this._teardownTail = run.then(() => true, () => false);
      return run;
    }

    async _teardownEngine(previous) {
      const generation = this._engineGeneration; // engine this teardown replaces
      this._resize?.disconnect();
      this._resize = null;
      const core = this.core;
      const video = this.video;
      // An in-flight strict startup can still attach the shared domain. Let it
      // settle before disposing that generation, even if navigation times out.
      const startup = core?.options?.eioDualCache?.enabled ? this._coreStartup : null;
      this._coreStartup = null;
      this.core = this.video = null;
      this.onEngineReset?.();
      this._bumpEngineGeneration();
      this._playbackTrace = emptyPlaybackTrace(this._engineGeneration);
      if (video) {
        video.pause();
        video.removeAttribute('src');
        video.load();
        video.remove();
      }
      let teardownError = null;
      if (core) {
        try { await this._releaseCore(core, generation, startup); }
        catch (error) {
          teardownError = error;
          if (!error?.engineExit) this._wedgeEngine(error);
        }
      }
      // Join an earlier teardown that is still waiting for its own decoder.
      if (previous) await previous;
      this.host.replaceChildren();
      this.playing = false;
      // A deadline escape is not a successful cleanup.
      if (!teardownError && this._engineWedged) teardownError = this._engineWedged.error;
      if (teardownError) throw teardownError;
    }

    _realmLifecycle() {
      return (typeof window !== 'undefined' ? window.EIOPLayerRealmLifecycle : null);
    }

    _finishEngineCleanup(deferred = false) {
      if (this._finishing) return this._finishing;
      this._finishing = this._finishRelease(deferred).finally(() => { this._finishing = null; });
      return this._finishing;
    }

    async _finishRelease(deferred) {
      const lifecycle = this._realmLifecycle();
      try {
        await lifecycle?.stopIdlePipelines(this);
      } catch (cause) {
        // Each failed attempt rejects, but all wait for the same real release.
        this._pipelineRetry ||= new Promise(resolve => { this._pipelineReleased = resolve; });
        const error = new Error(cause?.message || '播放器管线停止失败', { cause });
        error.name = 'PipelineStopError';
        error.cleanupComplete = this._pipelineRetry;
        throw error;
      }
      if (!lifecycle?.releaseOwnershipDomain?.(this) && this._eioOwnershipDomain && (deferred || this._pipelineRetry)) {
        await new Promise(resolve => { this._domainReleased = resolve; });
      }
      if (deferred || this._pipelineRetry) this._cleanup = this._finishing;
      this._pipelineReleased?.();
      this._pipelineReleased = null;
      this._pipelineRetry = null;
    }

    destroy() {
      if (this._destroyed) {
        if (this._finishing) return this._finishing;
        if (this._pipelineRetry || (this._domainReleaseDeferred && !this._engineWedged)) {
          return this._finishEngineCleanup();
        }
        return this._cleanup || Promise.reject(this._engineWedged?.error || abortError());
      }
      this._destroyed = true;
      this._abort.abort();
      clearInterval(this._progressTimer);
      clearInterval(this._decodeTimer);
      this._cancelSubtitleWork();
      this.subtitles?.destroy();
      this.host.remove();
      // Joins every generation that was already tearing down, so a second
      // teardown cannot resolve (and release the domain) ahead of the first.
      this._cleanup = this._resetEngine().then(
        () => this._finishEngineCleanup(),
        error => {
          if (error?.engineExit) {
            error.cleanupComplete = error.engineExit.then(() => this._finishEngineCleanup(true)
              .catch(failure => failure.name === 'PipelineStopError' ? failure.cleanupComplete : Promise.reject(failure)));
            error.cleanupComplete.catch(failure => console.warn('Deferred cleanup failed', failure));
          }
          throw error;
        },
      );
      this._cleanup.catch(error => console.warn('Player cleanup failed', error));
      return this._cleanup;
    }
  }

  window.EIOPlayer = EIOPlayer;
})();
