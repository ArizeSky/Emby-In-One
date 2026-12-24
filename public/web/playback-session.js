/* Emby-In-One Web player — playback session (pure extraction from app.js).
 *
 * Owns the /play lifecycle that used to be inlined in app.js: the router entry
 * point, engine instance + ownership generation, the playerUI / rateUI /
 * telemetry adapters, version and track switching, subtitle selection, and the
 * scrub / volume / fullscreen controls.
 *
 * `create(deps)` is pure with respect to the page module: it receives the Vue
 * reactive factories, the api helpers, the page refs, the data/orchestrator
 * helpers and the toast sink, and returns the exact identifiers app.js
 * destructures. It reads no module-level page state; the guards, catches and
 * generation checks keep the previous inlined ownership semantics.
 *
 * Playback identity is strict (parent-frozen protocol; the wire contract lives
 * in public/web/playback-identity.js). Negotiation, media / subtitle /
 * fallback / transcode URLs and Playing / Progress / Stopped are bound to the
 * selected MediaSource's own attempt. There is no legacy URL rebuild and no
 * local-token fallback, and an identity protocol failure is observable instead
 * of being swallowed by an empty catch.
 */
(function () {
  'use strict';

  function create(deps = {}) {
    const {
      ref, computed, reactive, nextTick,
      api, safeError,
      allItems, episodeOrder, defaultAudio, audioTrackLabel, fmtTicks,
      isPartialResults, createPendingSelection, createEpisodeQueue,
      compatibleStream, createCleanupGate,
      page, navPage, toasts,
      playbackFeatures, refreshPlaybackFeatures, dualCacheBudget,
      openItem, refreshIcons, subtitleSettings,
      DETAIL_FIELDS, STARTUP_SEEK_TIMEOUT_MS,
    } = deps;

    // Browsers may refuse site storage (privacy mode, blocked cookies). A raw
    // localStorage access throws, which used to turn the whole player entry into
    // a SecurityError before the existing error card could run. This session only
    // reads the login token and user id (app.js remains the only writer), so an
    // unavailable storage degrades to "no credential" exactly like app.js's
    // guarded fallback instead of crashing the page. Callers may inject their own
    // accessor (e.g. the page's memory-backed one).
    const storageGet = typeof deps.storageGet === 'function'
      ? deps.storageGet
      : function (key) {
        try {
          const storage = typeof window !== 'undefined' && window.localStorage
            ? window.localStorage
            : (typeof localStorage !== 'undefined' ? localStorage : null);
          return storage ? storage.getItem(key) : null;
        } catch (error) {
          return null;
        }
      };

    // Watch party seam module (I1 waitable route startup + I2 local-control
    // lock). It lives in public/web/playback-room-seam.js (loaded before this
    // script) so this file stays inside the repository size limit; it owns only
    // that state and never touches the engine. Ordinary playback never calls it.
    const roomSeamFactory = (typeof window !== 'undefined' && window.EIOPlaybackRoomSeam)
      || (typeof globalThis !== 'undefined' && globalThis.EIOPlaybackRoomSeam)
      || null;
    if (!roomSeamFactory || typeof roomSeamFactory.create !== 'function') {
      throw new Error('播放房间接缝模块不可用，已拒绝启动播放器');
    }

    // Seek queue module (serialized engine seeks + seek watchdog + scrub
    // debounce). It lives in public/web/playback-seek-queue.js (loaded before
    // this script) so this file stays inside the repository size limit; it owns
    // only seek serialization/settlement and never touches page state.
    const seekQueueFactory = (typeof window !== 'undefined' && window.EIOPlaybackSeek)
      || (typeof globalThis !== 'undefined' && globalThis.EIOPlaybackSeek)
      || null;
    if (!seekQueueFactory || typeof seekQueueFactory.create !== 'function') {
      throw new Error('播放跳转队列模块不可用，已拒绝启动播放器');
    }

    /* ---- player ---- */
    const playerContainer = ref(null);
    // Template-visible liveness flag: the raw `player` variable is a plain
    // local and must never be referenced from the template (it would read as
    // undefined there and permanently disable the seek bar).
    const playerAlive = ref(false);
    const playerMode = ref('native');
    const playItemId = ref('');
    const playingItem = ref(null);
    const playSrc = ref(null);
    const playMediaSourceId = ref(null);
    const wasmPlaying = ref(false);
    const wasmTime = ref(0);
    const wasmDuration = ref(0);
    const wasmTimeHuman = computed(() => fmtTicks(wasmTime.value * 10000000));
    const wasmDurationHuman = computed(() => fmtTicks(wasmDuration.value * 10000000));
    const wasmSubTrack = ref(-1);
    const playerMessage = ref('');
    const playVersions = ref([]);
    const playAudioIndex = ref(-1);
    const episodes = window.EIOPlaybackPrefetch.create({
      ref, computed, api, allItems, episodeOrder, createEpisodeQueue, playingItem,
      storageGet, roomLocked: () => roomSeam.roomTransportBlocked(), DETAIL_FIELDS,
    });
    const roomSeam = roomSeamFactory.create({ ref, computed, toasts, onLock: () => episodes.cancelPrefetch() });
    const { episodeQueue, episodeQueueLoading, episodeQueuePartial, queueError,
      previousEpisode, nextEpisode, loadEpisodeQueue } = episodes;
    const trackBusy = ref(false);
    const subtitleBusy = ref(false);
    const playerVolume = ref(1);
    const lastNonZeroVolume = ref(1);
    const seekPreview = ref(null);
    let lastSubtitleIndex = -1;

    const audioTracks = computed(() => playSrc.value?.MediaStreams?.filter(s => s.Type === 'Audio') || []);
    const subtitleTracks = computed(() => playSrc.value?.MediaStreams?.filter(s => s.Type === 'Subtitle') || []);

    const versionOptions = computed(() => (playVersions.value || []).map(s => ({ value: s.Id, label: s.Name || '默认版本' })));
    const audioOptions = computed(() => audioTracks.value.map(s => ({ value: s.Index, label: audioTrackLabel(s) })));
    const subtitleOptions = computed(() => [{ value: -1, label: '关闭字幕' },
      ...subtitleTracks.value.map(s => ({ value: s.Index, label: audioTrackLabel(s) }))]);

    const playerLoadingText = computed(() => {
      if (playerUI.operation === 'version') return '正在切换版本，进度已保留…';
      if (playerUI.operation === 'audio') return '正在切换音轨，进度已保留…';
      return playerMessage.value || '正在加载播放信息…';
    });
    const seekTitle = computed(() => '跳转至 ' + fmtTicks((seekPreview.value ?? wasmTime.value) * 10000000));
    const seekPercent = computed(() => {
      const dur = wasmDuration.value;
      const value = seekPreview.value ?? wasmTime.value;
      if (!dur || !Number.isFinite(dur) || dur <= 0) return 0;
      return Math.max(0, Math.min(100, (value / dur) * 100));
    });

    let player = null;
    let playSessionId = null;
    // The serialized engine seek queue. It reads the live generation through
    // these closures, so a superseded or torn-down generation can never be
    // reached by a late seek callback (see playback-seek-queue.js).
    const seekQueue = seekQueueFactory.create({
      getPlayer: () => player,
      isBlocked: () => roomSeam.roomTransportBlocked(),
      onApplied: (instance) => {
        if (!playbackStarted) return;
        reportPlaybackEvent(instance, 'Progress', { EventName: 'TimeUpdate' })
          .catch(error => reportEventFailure(instance, error));
      },
      onError: (error) => { toasts.push({ message: '跳转失败：' + safeError(error), kind: 'error' }); },
    });
    // Consumed synchronously by startPlayerFromRoute so a failed or
    // superseded request never leaks its source/options into a later play.
    const pendingSelection = createPendingSelection();
    const engineCleanup = createCleanupGate();
    let playbackStarted = false;
    let playerItemId = null;
    let playbackGeneration = 0;
    // Watch party seams (I1 route startup / I2 local-transport lock): every real
    // route generation has one waitable startup result, and an active room locks
    // the ordinary local controls. Both live in `roomSeam` above; the template
    // reads `roomTransportLocked` and the guards below are the behavioural
    // counterpart for keyboard/programmatic paths.
    // Watch party seam: every generation teardown notifies the room layer, so it
    // can revoke its Ready confirmation and clear its timers instead of keeping
    // a stale attempt alive. Normal playback registers no listener.
    const sessionEndListeners = new Set();
    function onSessionEnd(listener) {
      if (typeof listener !== 'function') return function () {};
      sessionEndListeners.add(listener);
      return function () { sessionEndListeners.delete(listener); };
    }
    function notifySessionEnd(reason, instance, generation) {
      for (const listener of Array.from(sessionEndListeners)) {
        try {
          listener({
            reason, generation,
            itemId: playerItemId,
            mediaSourceId: playMediaSourceId.value || null,
            attemptId: instance && instance.eioAttempt ? instance.eioAttempt.attemptId : null,
          });
        } catch (e) { /* a listener must never break teardown */ }
      }
    }
    let playbackRequest = null;
    let playerReturnRoute = '#/home';
    let subtitleAttempt = null;
    let subtitleSwitchSerial = 0;
    let startupSubtitleError = null;
    // A player implementation may resolve the default subtitle in the
    // background (package B) and report it through onState. Keep that report
    // separate from the startup snapshot so it is not overwritten below.
    let reportedSubtitleIndex = null;
    let lastAudioError = '';

    const playerUI = reactive(EIOPlayerUI.create({
      getContainer: () => playerContainer.value,
      getPlayer: () => player,
      isActive: () => navPage.value === 'player' && page.value === 'app',
      actions: {
        togglePause: () => wasmTogglePause(),
        seekBy: delta => seekBy(delta),
        adjustVolume: delta => changeVolume(playerVolume.value + delta),
        toggleMute: () => toggleMute(),
        toggleFullscreen: () => toggleFullscreen(),
        toggleSubtitle: () => toggleSubtitleKey(),
        exit: () => exitPlayer(),
      },
    }));
    const playerExperience = window.EIOPlayerExperience.create({
      reactive, getArtwork: deps.getArtwork, roomLocked: roomSeam.roomTransportBlocked, subtitleSettings,
      seekBy, seekTo: commitScrubValue, playAdjacent, exit: exitPlayer,
      onCountdown: episodes.prefetch, onCancelCountdown: episodes.cancelPrefetch,
      getAdjacent: direction => trackBusy.value || episodeQueueLoading.value ? null : (direction < 0 ? previousEpisode : nextEpisode).value,
      onPiPError: () => toasts.push({ message: '无法切换画中画', kind: 'error' }),
    });

    // Playback-rate helper (public/web/player-rate-ui.js). Same lifecycle as
    // playerUI: one instance per setup, fed the shared engine snapshot, no
    // timers of its own.
    const rateUI = EIOPlaybackRateUI.create({
      getPlayer: () => player,
      isActive: () => navPage.value === 'player' && page.value === 'app',
      onActivity: () => playerUI.activity(),
      onSuccess: () => playerUI.closeMenu(),
    });

    /* ---- player telemetry HUD ---- */
    // Pure view model for the top-right HUD. It is created once per setup,
    // consumes the same engine snapshot as playerUI.acceptState, owns no
    // timer and no visibility state, and never touches the seek preview.
    // The module is optional for setup: a stale cache or a blocked script
    // must not become a ReferenceError that aborts the whole page. A missing
    // factory degrades to a static "unknown" HUD (no state, no algorithm
    // copied here), so update/reset stay harmless no-ops.
    const playerTelemetry = (typeof EIOPlayerTelemetry === 'object' && EIOPlayerTelemetry !== null &&
      typeof EIOPlayerTelemetry.create === 'function')
      ? EIOPlayerTelemetry.create({ reactive, computed })
      : { update() {}, reset() {}, layers: null, receiveText: '\u2014', sourceText: '\u2014', bufferText: '\u2014' };

    /* ---- playback information panel ---- */
    // C1: pure view model for the "播放信息" panel. player-libmedia attaches its
    // generation-stamped engine facts to the same state snapshot the HUD gets;
    // this module normalizes them together with the selected version and the
    // confirmed track indices. Created once per setup next to the HUD, owns no
    // timer/fetch/worker and is optional: a blocked script degrades to an empty
    // panel instead of aborting the page.
    const playerPlaybackInfo = (typeof EIOPlayerPlaybackInfo === 'object' && EIOPlayerPlaybackInfo !== null &&
      typeof EIOPlayerPlaybackInfo.create === 'function')
      ? EIOPlayerPlaybackInfo.create({ reactive, computed })
      : { update() {}, reset() {}, view: Object.freeze({}), rows: Object.freeze([]) };

    /* ---- strict playback identity ---- */
    // playback-identity.js owns the wire contract (paths, attempt fields, the
    // capability and the error shape). A missing module is a hard, observable
    // failure: this session never rebuilds a legacy URL or a local-token
    // request to keep playing.
    function protocol() {
      const mod = typeof EIOPlaybackIdentity === 'object' && EIOPlaybackIdentity !== null
        ? EIOPlaybackIdentity : null;
      if (!mod
        || typeof mod.negotiationPath !== 'function'
        || typeof mod.attemptFromMediaSource !== 'function'
        || typeof mod.strictResourceUrl !== 'function'
        || typeof mod.strictMediaSource !== 'function'
        || typeof mod.postSessionEvent !== 'function'
        || typeof mod.deleteActiveEncodings !== 'function'
        || typeof mod.isPlaybackProtocolError !== 'function'
        || typeof mod.createError !== 'function') {
        throw new Error('播放身份协议模块不可用，已拒绝旧版播放路径');
      }
      return mod;
    }

    function isIdentityFailure(error) {
      const mod = typeof EIOPlaybackIdentity === 'object' && EIOPlaybackIdentity !== null
        ? EIOPlaybackIdentity : null;
      if (mod && typeof mod.isPlaybackProtocolError === 'function') return mod.isPlaybackProtocolError(error);
      return !!(error && (error.name === 'PlaybackProtocolError'
        || (typeof error.kind === 'string' && error.kind.startsWith('playback-'))));
    }

    // One strict session event for the instance's own attempt. The module
    // stamps PlaySessionId (the candidate's own session, not the shared
    // top-level one) and EioAttemptId, so a late or conflicting attempt cannot
    // be sent by mistake.
    function reportPlaybackEvent(instance, event, extra, options = {}) {
      const attempt = instance.eioAttempt;
      if (!attempt) return Promise.reject(new Error('播放尝试缺失，无法上报播放事件'));
      let identity;
      try { identity = protocol(); } catch (error) { return Promise.reject(error); }
      if (event === 'Stopped') instance.eioReporting?.stop();
      const payload = {
        ItemId: instance.eioItemId ?? playerItemId,
        MediaSourceId: instance.mediaSource?.Id ?? attempt.mediaSourceId,
        ...EIOPlaybackReporting.payload(instance, event, extra),
      };
      return identity.postSessionEvent({
        attempt, event, payload,
        signal: options.signal,
        keepalive: options.keepalive === true,
      });
    }

    // An identity protocol failure while reporting is never an empty catch: it
    // becomes exactly one observable failure per attempt (the existing error
    // card, with the existing retry context) and never a false ACK. Ordinary
    // transient reporting failures keep the previous best-effort semantics.
    function reportEventFailure(instance, error) {
      if (!isIdentityFailure(error)) return;
      if (instance.eioIdentityFailureReported) return;
      instance.eioIdentityFailureReported = true;
      handlePlaybackFailure(error, instance.eioGeneration,
        buildRetryContext(playingItem.value, playMediaSourceId.value, {},
          instance.positionTicks / 10000000, !instance.playing));
    }

    // A rejected stop has no retry path (the player is already being torn
    // down): record it without credentials and leave reclamation to the
    // server's bounded schedule instead of resurrecting the attempt.
    function reportStopFailure(error) {
      if (!isIdentityFailure(error)) return;
      console.warn('[EIO] playback stop rejected by identity protocol',
        { kind: String(error.kind || ''), retryable: error.retryable === true });
    }

    // Unload stop: the browser guarantees no delivery, so this is a single
    // keepalive POST carrying the instance's own capability + attempt. Failure
    // is reported once and never retried; the server still reclaims.
    function cleanupEncodings(instance, keepalive = false) {
      if (!instance?.eioAttempt?.playSessionId || instance.eioEncodingStopSent) return;
      instance.eioEncodingStopSent = true;
      protocol().deleteActiveEncodings({attempt:instance.eioAttempt,keepalive})
        .catch(reportStopFailure);
    }
    function sendUnloadStop() {
      const instance = player;
      if (!instance || instance.eioUnloadStopSent) return;
      instance.eioUnloadStopSent = true;
      cleanupEncodings(instance, true);
      reportPlaybackEvent(instance, 'Stopped',
        { PositionTicks: instance.positionTicks }, { keepalive: true })
        .catch(error => {
          if (!isIdentityFailure(error)) return;
          console.warn('[EIO] unload playback stop rejected by identity protocol',
            { kind: String(error.kind || '') });
        });
    }

    if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
      window.addEventListener('pagehide', sendUnloadStop);
    }

    /* ---- playback entry ---- */
    let playItemSerial = 0; // bumped per playItem call to detect a superseded Series resolution

    async function playItem(item, mediaSourceId, options = {}) {
      // Bumping a serial lets a Series resolution that is still awaiting notice
      // that a newer play request superseded it. Without it, a slow NextUp for
      // episode A can resolve after the user already picked episode B and
      // overwrite the newer selection.
      const serial = ++playItemSerial;
      // A new play request is a new route generation; a remembered failure of
      // the previous attempt must not reject it.
      roomSeam.clearRememberedFailure();
      if (navPage.value !== 'player') playerReturnRoute = window.location.hash || '#/home';
      // A series has no media sources of its own: PlaybackInfo against a
      // series fails upstream. Resolve to NextUp or the first episode.
      if (item?.Type === 'Series') {
        const resolution = await resolveSeriesEpisode(item.Id);
        if (serial !== playItemSerial) return; // superseded by a newer playItem call
        if (!resolution.episode) {
          // A partial episode list must not be turned into a silent "first
          // episode" guess: the ordering of an incomplete list is not the
          // real episode order.
          if (resolution.partial) {
            toasts.push({ message: '剧集列表未完整，请在详情页明确选择要播放的集', kind: 'error' });
            openItem(item.Id);
          } else {
            toasts.push({ message: '该剧集没有可播放的集', kind: 'error' });
          }
          return;
        }
        item = resolution.episode; options = {}; mediaSourceId = null;
      }
      playItemId.value = item.Id;
      playingItem.value = item;
      pendingSelection.set(mediaSourceId, options);
      const target = '#/play/' + item.Id;
      if (window.location.hash === target) {
        await startPlayerFromRoute(item.Id, true);
      } else {
        window.location.hash = target;
      }
    }

    async function resolveSeriesEpisode(seriesId) {
      const uid = storageGet('eio_user_id');
      try {
        const next = await api(`/Shows/NextUp?SeriesId=${seriesId}&UserId=${uid}&Limit=1`);
        if (next.Items?.length) return { episode: next.Items[0], partial: false };
      } catch (e) { console.error('NextUp', e); }
      try {
        const eps = await allItems(api, `/Shows/${seriesId}/Episodes`, { UserId: uid, Fields: 'PrimaryImageAspectRatio,RunTimeTicks,SeriesId' });
        return { episode: eps.sort(episodeOrder)[0] || null, partial: false };
      } catch (e) {
        if (isPartialResults(e)) return { episode: null, partial: true };
        console.error('resolveSeriesEpisode', e); return { episode: null, partial: false };
      }
    }

    function buildRetryContext(item, mediaSourceId, options, seconds, paused) {
      return {
        item, mediaSourceId: mediaSourceId || null,
        audioIndex: options?.audioIndex ?? playAudioIndex.value,
        subtitleIndex: options?.subtitleIndex ?? wasmSubTrack.value,
        startSeconds: seconds ?? options?.startSeconds,
        paused: paused ?? options?.paused,
        forceTranscode: options?.forceTranscode,
        playbackRate: options?.playbackRate ?? rateUI.playbackRate.value,
      };
    }

    // The fault number of a failed request is carried on the thrown error by
    // app.js: api() / playback-identity.js read the response header through
    // request-trace.js and only a frozen-shape value survives. Native media
    // errors have no response, so this is empty and the card keeps its generic
    // message. The number is display/copy text only.
    function failureTraceId(error) {
      if (!error || typeof error.traceId !== 'string' || !error.traceId) return '';
      const trace = typeof window !== 'undefined' ? window.EIORequestTrace : null;
      return trace && typeof trace.normalize === 'function'
        ? trace.normalize(error.traceId) : '';
    }

    function handlePlaybackFailure(error, generation, retryContext) {
      if (generation !== playbackGeneration) return;
      if (error?.name === 'AbortError') return;
      const busy = error?.status === 429;
      const summary = safeError(error);
      const traceId = failureTraceId(error);
      episodes.cancelPrefetch();
      stopPlayer();
      playerUI.fail(busy ? 'busy' : 'failed',
        busy ? '服务器并发已满' : (summary ? '无法加载播放内容：' + summary : '无法加载播放内容'),
        retryContext, traceId);
      refreshIcons();
    }

    // startPlayerFromRoute is the single entry point that begins playback.
    async function startPlayerFromRoute(id, force) {
      if (!id || !storageGet('eio_token')) {
        // The player page is already the current page (the router set
        // navPage='player'), so an early return would leave an empty stage
        // with no loading and no error overlay: #/play (empty id) and a
        // session whose token vanished mid-navigation are both blackboards
        // (W-4). Show the existing error card instead.
        //
        // No route generation begins in this branch, so a room waiting for the
        // startup result must be rejected here instead of waiting forever.
        stopPlayer('route-leave');
        playerUI.fail('failed',
          !id
            ? '播放地址缺少条目 ID，请从详情页重新选择要播放的内容'
            : '登录状态已失效，请重新登录后播放',
          null);
        const entryError = new Error(!id
          ? '播放地址缺少条目 ID，请从详情页重新选择要播放的内容'
          : '登录状态已失效，请重新登录后播放');
        roomSeam.rememberFailure(entryError);
        roomSeam.failWaiters(entryError);
        refreshIcons();
        return;
      }
      if (!force && playItemId.value === id && playerItemId === id) return;
      const operation = playerUI.operation; // preserve an in-flight switch across stopPlayer
      stopPlayer();
      const generation = playbackGeneration;
      // The route generation owns exactly one waitable startup result, created
      // before any await so a room that asked just after playItem() navigated
      // can attach to this generation (and a previous in-flight one is
      // rejected as superseded).
      const startup = roomSeam.beginStartup(generation);
      playerExperience.trace.begin(generation);
      playbackRequest = new AbortController();
      const signal = playbackRequest.signal;
      // Consume the router handoff immediately: a failure, a route switch or
      // a superseded request can never reuse this source/options (W08).
      const selection = pendingSelection.consume();
      const sourceId = selection.mediaSourceId;
      const options = selection.options;
      playerMessage.value = '';
      playerUI.begin(operation || 'loading');
      playerUI.attach();
      seekPreview.value = null;
      let item = playingItem.value && playingItem.value.Id === id ? playingItem.value : null;
      const exact = !!(options.requireExactSource || sourceId);
      episodes.prepare(id, item, exact, signal);
      try {
        if (!item?.MediaSources?.length || (exact && item.EioIncompleteSources)) {
          item = await playerExperience.trace.stage('detail', () => episodes.detail(id, signal, exact));
          if (generation !== playbackGeneration) return;
          if (!episodes.active()) throw new Error('登录状态已变化，请重新播放');
          playingItem.value = item;
        }
        episodes.bind(item);
        playItemId.value = id;
        playVersions.value = item.MediaSources || [];
        await nextTick(); // the player container only exists once navPage renders
        if (generation !== playbackGeneration) return;
        // Re-attach now that the container actually exists: the attach() near
        // the top of this function ran before Vue rendered the player page,
        // so the container listeners were skipped. attach() detaches first,
        // so this is idempotent and re-binds the window/document listeners.
        playerUI.attach();
        await startPlayback(item, sourceId, generation, signal, options);
        // startPlayback returns only after the engine confirmed the payload,
        // the exact media source and the initial pause/rate; resolve the
        // startup result here so the room can report Ready on a real fact.
        if (generation === playbackGeneration && playbackStarted) {
          startup.succeed(buildStartupResult(player, generation));
        }
      } catch (e) {
        // Settle the route generation before handlePlaybackFailure tears it
        // down, otherwise the teardown would replace the real error with a
        // generic superseded one.
        if (generation === playbackGeneration) {
          startup.fail(e);
          roomSeam.rememberFailure(e);
        }
        handlePlaybackFailure(e, generation, buildRetryContext(item || playingItem.value, sourceId, options));
      } finally {
        if (generation === playbackGeneration) pendingSelection.clear();
      }
    }

    function retryEpisodeQueue() { return loadEpisodeQueue(true); }

    function toggleEpisodeMenu() {
      playerUI.toggleMenu('episodes');
      if (playerUI.isMenuOpen('episodes')) loadEpisodeQueue();
    }

    // A browser DeviceProfile lets the upstream choose direct vs transcode.
    // The strict entry path is the protocol marker; local api() auth stays the
    // existing one.
    function requestPlaybackInfo(item, mediaSourceId, signal, options) {
      return api(protocol().negotiationPath(item.Id), {
        method: 'POST', signal,
        body: JSON.stringify({
          UserId: storageGet('eio_user_id'),
          MediaSourceId: mediaSourceId || item.MediaSources?.[0]?.Id,
          DeviceProfile: EIOData.deviceProfile(), AutoOpenLiveStream: true,
          MaxStreamingBitrate: 120000000,
          AudioStreamIndex: options.audioIndex >= 0 ? options.audioIndex : undefined,
          SubtitleStreamIndex: options.subtitleIndex,
          EnableDirectPlay: options.forceTranscode ? false : undefined,
          EnableDirectStream: options.forceTranscode ? false : undefined,
          EnableTranscoding: options.forceTranscode ? true : undefined,
        }),
      });
    }

    let latestEngine;
    function updatePlaybackInfo(details) {
      playerPlaybackInfo.update({ ...details, telemetry: { bufferText: playerTelemetry.bufferText }, startup: playerExperience.trace.snapshot() });
    }

    function refreshPlaybackInfo() {
      if (!player) return;
      updatePlaybackInfo({ engine: latestEngine, mediaSource: playSrc.value, playbackState: player.playbackState });
    }

    // End-of-media auto-advance reads the background episode queue. If the
    // media ends while that queue is still loading, wait in this session
    // (bounded) for it to settle instead of leaving with no next episode;
    // teardown/source switches bump the generation and cancel the wait.
    const ENDED_QUEUE_WAIT_MS = 2000;
    let endedWait = null;
    function cancelEndedWait() {
      if (!endedWait) return;
      clearTimeout(endedWait.timer); endedWait = null;
    }
    function stillEnded(instance, generation, endPosition) {
      if (player !== instance || generation !== playbackGeneration) return false;
      const video = instance.video || instance.host?.querySelector?.('video') || null;
      if (video && typeof video.ended === 'boolean') return video.ended;
      // Decoder-only paths expose no ended flag: a backward move is the proof.
      return !(endPosition > 0 && (Number(instance.positionTicks) || 0) < endPosition - 10000000);
    }
    function handlePlaybackEnded(instance, generation) {
      if (player !== instance || generation !== playbackGeneration) return;
      if (!episodeQueueLoading.value) {
        cancelEndedWait();
        if (!playerExperience.ended()) exitPlayer();
        return;
      }
      if (endedWait && endedWait.instance === instance && endedWait.generation === generation) return;
      cancelEndedWait();
      const endPosition = Number(instance.positionTicks) || 0;
      const wait = endedWait = { instance, generation, timer: null };
      const finish = () => {
        if (endedWait !== wait) return;
        endedWait = null; clearTimeout(wait.timer);
        if (stillEnded(instance, generation, endPosition) && !playerExperience.ended()) exitPlayer();
      };
      wait.timer = setTimeout(finish, ENDED_QUEUE_WAIT_MS); wait.timer?.unref?.();
      let request;
      try { request = loadEpisodeQueue(); } catch (error) { request = null; }
      if (request?.then) request.then(finish, finish); else finish();
    }

    function createPlaybackInstance(item, generation, attempt) {
      const instance = new EIOPlayer(playerContainer.value, subtitleSettings, playerExperience.trace);
      player = instance;
      playerAlive.value = true;
      // The selected candidate's own attempt and session. Never the top-level
      // info.PlaySessionId (which belongs to whichever candidate the server
      // picked first) and never a shared/global session.
      instance.eioAttempt = attempt;
      instance.eioItemId = item.Id;
      instance.eioGeneration = generation;
      instance.sessionId = attempt.playSessionId;
      instance.eioReporting = EIOPlaybackReporting.watch(instance, extra => {
        if (player !== instance || generation !== playbackGeneration) return;
        reportPlaybackEvent(instance, 'Progress', extra)
          .catch(error => reportEventFailure(instance, error));
      });
      playSessionId = attempt.playSessionId;
      playerItemId = item.Id;
      startupSubtitleError = null;
      reportedSubtitleIndex = null;
      lastAudioError = '';
      instance.onEngineReset = () => playerExperience.resetEngine(instance);
      instance.onState = (state) => {
        if (player !== instance || generation !== playbackGeneration) return;
        playerTelemetry.update(state);
        if (Object.hasOwn(state, 'playbackInfo')) latestEngine = state.playbackInfo;
        const telemetryOnly = state.timeTick || state.bufferOnly;
        if (telemetryOnly) {
          if (playerUI.isMenuOpen('playback-info')) updatePlaybackInfo();
        } else {
          const measured = instance.playbackState;
          updatePlaybackInfo({ engine: latestEngine, mediaSource: playSrc.value, playbackState: measured });
          if (instance.eioReporting.changed(measured)) instance.eioReporting.observe(measured);
        }
        playerMode.value = state.mode;
        wasmPlaying.value = state.playing;
        // While an engine seek is pending, stale time events would snap the
        // progress thumb back to the pre-seek position; hold the target instead.
        const pendingSeek = seekQueue.pendingTarget();
        if (pendingSeek == null || Math.abs(state.time - pendingSeek) < 1) wasmTime.value = state.time;
        wasmDuration.value = state.duration;
        if (state.message) playerMessage.value = state.message;
        // Package B resolves the default subtitle without blocking load and
        // reports the applied track asynchronously. Consume it here instead
        // of relying only on the value captured right after load().
        if (Number.isInteger(state.subtitleIndex) && state.subtitleIndex >= -1) {
          reportedSubtitleIndex = state.subtitleIndex;
          wasmSubTrack.value = state.subtitleIndex;
          if (state.subtitleIndex >= 0) lastSubtitleIndex = state.subtitleIndex;
        }
        if (state.audioError) handleAudioError(instance, generation, state.audioError);
        if (state.subtitleError) handleSubtitleError(instance, generation, state.subtitleError);
        playerUI.acceptState(state);
        playerExperience.update(instance, state);
        if (playbackStarted && state.playing) episodes.started();
      };
      instance.onProgress = (ticks) => {
        if (player !== instance || generation !== playbackGeneration || !playbackStarted) return;
        reportPlaybackEvent(instance, 'Progress',
          { PositionTicks: ticks, IsPaused: !instance.playing })
          .catch(error => reportEventFailure(instance, error));
      };
      instance.onEnded = () => handlePlaybackEnded(instance, generation);
      instance.onError = (msg) => {
        if (player !== instance || generation !== playbackGeneration) return;
        handlePlaybackFailure(new Error(msg), generation,
          buildRetryContext(playingItem.value, playMediaSourceId.value, {},
            instance.positionTicks / 10000000, !instance.playing));
      };
      return instance;
    }

    // A startup subtitle failure must not be mistaken for a live track. The
    // generation check keeps a stale instance from touching the new player.
    async function syncStartupSubtitle(instance, generation) {
      if (startupSubtitleError && startupSubtitleError.instance === instance
          && startupSubtitleError.generation === generation) {
        await attemptSubtitleSelection(instance, -1, generation);
        wasmSubTrack.value = -1;
        if (player === instance && generation === playbackGeneration) {
          toasts.push({ message: '默认字幕加载失败，可重新选择', kind: 'error' });
        }
      } else if (reportedSubtitleIndex != null) {
        wasmSubTrack.value = reportedSubtitleIndex;
        if (reportedSubtitleIndex >= 0) lastSubtitleIndex = reportedSubtitleIndex;
      } else {
        wasmSubTrack.value = instance.subtitleIndex ?? -1;
        if (wasmSubTrack.value >= 0) lastSubtitleIndex = wasmSubTrack.value;
      }
      startupSubtitleError = null;
    }

    async function startPlayback(item, mediaSourceId, generation, signal, options = {}) {
      const identity = protocol();
      const negotiation = requestPlaybackInfo(item, mediaSourceId, signal, options);
      // The same-session feature probe can run during negotiation and cleanup.
      let featureTimer;
      const features = Promise.race([
        refreshPlaybackFeatures(),
        new Promise(resolve => { featureTimer = setTimeout(resolve, 800); }),
      ]).catch(() => {}).finally(() => clearTimeout(featureTimer));
      const info = await playerExperience.trace.stage('negotiate', negotiation);
      if (generation !== playbackGeneration) return;
      if (!info || !Array.isArray(info.MediaSources) || !info.MediaSources.length) {
        throw identity.createError('playback-info-invalid', '播放信息服务未返回可用媒体源', true);
      }
      // Exact-source entry (watch party): the room froze one virtual media
      // source, so switching to another version would break the shared
      // timeline. Ordinary playback keeps the historical first-source fallback.
      let selected = mediaSourceId ? info.MediaSources.find(s => s.Id === mediaSourceId) : null;
      if (!selected) {
        if (options.requireExactSource) {
          throw identity.createError('playback-source-missing',
            '房间选定的版本未出现在播放信息中，已拒绝切换其它版本', true);
        }
        selected = info.MediaSources[0];
      }
      const resolved = identity.attemptFromMediaSource(selected,
        { itemId: item.Id, mediaSourceId: selected.Id });
      if (!resolved.ok) throw resolved.error;
      const attempt = resolved.attempt;
      playMediaSourceId.value = selected.Id;
      playSrc.value = identity.strictMediaSource(attempt, selected);
      playAudioIndex.value = options.audioIndex >= 0 ? options.audioIndex : defaultAudio(playSrc.value);

      // A forced compatibility retry must come from the transcode URL of this
      // PlaybackInfo response; the original stream is never used instead.
      // Every URL below is server-issued for this attempt: a missing URL is a
      // visible protocol failure, never a rebuilt legacy path.
      let streamUrl;
      let fallbackUrl = null;
      if (options.forceTranscode) {
        const compatible = compatibleStream(playSrc.value);
        if (!compatible.ok) throw identity.createError('playback-url-missing', compatible.message, false);
        streamUrl = identity.strictResourceUrl(attempt, compatible.url);
      } else {
        // The strict negotiation also returns EioFallbackUrl when the upstream
        // has no DirectStreamUrl: it is already prefixed with the attempt and
        // carries the capability, so the client never constructs a legacy
        // /Videos/{id}/stream.ext path itself.
        const directStreamUrl = playSrc.value.DirectStreamUrl || playSrc.value.EioFallbackUrl;
        if (!directStreamUrl) {
          throw identity.createError('playback-url-missing',
            playSrc.value.EioDirectStreamUnavailable === true
              ? '此版本的播放地址无法确认属于当前视频，已停止播放，请换一个版本'
              : '播放服务未返回严格的直连流地址，已拒绝回退旧版路径',
            false);
        }
        streamUrl = identity.strictResourceUrl(attempt, directStreamUrl);
        fallbackUrl = playSrc.value.TranscodingUrl
          ? identity.strictResourceUrl(attempt, playSrc.value.TranscodingUrl)
          : null;
      }
      // The previous generation's cleanup gets a bounded budget; a cleanup
      // that overruns is surfaced instead of stacking another decoder.
      const cleanup = await playerExperience.trace.stage('cleanup',
        engineCleanup.waitForIdle(Number(window.EIO_ENGINE_CLEANUP_BUDGET_MS) || undefined));
      if (generation !== playbackGeneration) return;
      if (!cleanup.ok) {
        throw new Error(cleanup.reason === 'timeout'
          ? '上一个播放器尚未释放资源，请稍后重试'
          : '上一个播放器释放资源失败，请刷新页面释放资源后重试');
      }

      await features;
      if (generation !== playbackGeneration) return;
      const instance = createPlaybackInstance(item, generation, attempt);
      playbackStarted = false;
      await instance.load(streamUrl, playSrc.value, item, {
        fallbackUrl,
        playMethod: options.forceTranscode ? 'Transcode' : 'DirectStream',
        audioIndex: playAudioIndex.value, subtitleIndex: options.subtitleIndex,
        // The forced compatibility retry is the only EIO path that already knows
        // the user asked for it; the engine records it with the finite reason.
        ...(options.forceTranscode
          ? { playbackChoice: { transport: 'compatibility', reason: 'user-request' } }
          : {}),
        ...(playbackFeatures.dualCache ? { eioDualCache: {
          enabled: true,
          ...dualCacheBudget(),
        } } : {}),
      });
      if (player !== instance || generation !== playbackGeneration) return;
      const video = instance.video;
      if (instance.mode === 'native' && video?.readyState < 2) {
        video.addEventListener('loadeddata', () => {
          if (player === instance && instance.video === video) loadEpisodeQueue();
        }, { once: true, signal });
      } else loadEpisodeQueue();
      await syncStartupSubtitle(instance, generation);
      const seconds = options.startSeconds ?? (item.UserData?.PlaybackPositionTicks || 0) / 10000000;
      if (seconds > 0 && seconds < instance.duration) {
        try {
          await instance.seek(seconds, { timeout: STARTUP_SEEK_TIMEOUT_MS, label: 'resume' });
        } catch (error) {
          // Only the current generation may report this startup budget. The
          // marker and numbers are static/safe: the original error, URL,
          // item id and credentials never reach the log. The rejection is
          // rethrown so the existing failure cleanup/destroy path still runs.
          if (generation === playbackGeneration && error?.name === 'TimeoutError') {
            console.warn('[EIO] startup resume seek timeout', {
              timeoutMs: STARTUP_SEEK_TIMEOUT_MS,
              targetSeconds: Math.round(seconds),
            });
          }
          throw error;
        }
      }
      // Speed is user state like volume: apply it before the paused branch
      // so a version switch or compatibility retry keeps the chosen rate.
      if (options.playbackRate != null && options.playbackRate !== 1) {
        await rateUI.selectPlaybackRate(options.playbackRate);
      }
      if (player !== instance || generation !== playbackGeneration) return;
      if (options.paused) await instance.pause();
      // Volume is user state: a compatibility retry or version switch must
      // not reset it to the engine default.
      instance.setVolume(playerVolume.value);
      if (player !== instance || generation !== playbackGeneration) return;
      playerExperience.start(instance, item, latestEngine, playMediaSourceId.value);
      // A protocol rejection of Playing is observable: it propagates to the
      // entry point, which reports it through handlePlaybackFailure, so the
      // session never claims a playback the attempt was not allowed to start.
      // An ordinary transport failure keeps the previous best-effort
      // reporting semantics (it does not fail an already loaded stream).
      await reportPlaybackEvent(instance, 'Playing',
        { PositionTicks: instance.positionTicks, IsPaused: !instance.playing }, { signal });
      if (player === instance && generation === playbackGeneration) {
        playbackStarted = true;
        if (instance.playing) episodes.started();
        instance.eioReporting.start();
        playerUI.end();
        playerUI.acceptState({ playing: instance.playing, loading: false });
      }
      refreshIcons();
    }

    function stopPlayer(endReason = 'stop') {
      const endedInstance = player;
      const endedGeneration = playbackGeneration;
      playbackGeneration++;
      cancelEndedWait();
      playerExperience.stop();
      // Fail the in-flight route generation before the room layer is notified:
      // a room waiting on this startup must observe the cancellation, and a
      // page leave must also settle callers still waiting for a next start.
      roomSeam.cancelStartup(endReason, roomSeam.leavesPlayerPage(endReason));
      if (endedInstance) notifySessionEnd(endReason, endedInstance, endedGeneration);
      rateUI.reset();
      // Leaves and reloads must not keep a previous generation's buffer or
      // rate on screen: the HUD returns to its unknown dashes.
      playerTelemetry.reset();
      // A stopped/replaced source must not keep its version, transport, engine
      // or fallback reason on the playback-information panel.
      playerPlaybackInfo.reset();
      latestEngine = undefined;
      playbackStarted = false;
      startupSubtitleError = null;
      reportedSubtitleIndex = null;
      lastAudioError = '';
      // A switch that was still in flight can never clear its own busy flag
      // after this generation change (its finally is generation-guarded), so
      // the flags are released here. Otherwise the subtitle/version/audio
      // menus stay disabled until the page is reloaded (W-2).
      subtitleAttempt = null;
      subtitleBusy.value = false;
      trackBusy.value = false;
      episodes.stop(endReason !== 'stop');
      playbackRequest?.abort(); playbackRequest = null;
      // A seek belongs to this generation: drop its debounce timer, watchdog
      // and queue, and settle every external waiter (watch party scheduled
      // transition/drift correction) instead of leaving its Promise pending.
      seekQueue.cancel('stale-generation');
      seekPreview.value = null;
      playerMessage.value = '';
      playerAlive.value = false;
      playerUI.closeMenu();
      if (!player) return;
      const instance = player;
      // A late stop captures this instance's own attempt: a newer negotiation
      // may already have bound a different attempt, which must never receive
      // the old stop. Only a protocol rejection is recorded; an ordinary
      // transport failure during teardown keeps the previous semantics.
      cleanupEncodings(instance);
      reportPlaybackEvent(instance, 'Stopped', { PositionTicks: instance.positionTicks })
        .catch(error => reportStopFailure(error));
      // Destroy is async: track it so the next engine waits within budget for
      // the previous generation instead of overlapping decoders (W13).
      engineCleanup.track(instance.destroy());
      player = null; playerItemId = null; playSessionId = null;
    }

    function exitPlayer() {
      stopPlayer('exit');
      pendingSelection.clear();
      // A failed destroy is a real resource leak: leaving the player must not
      // lift the cleanup barrier, otherwise re-entering would create another
      // decoder while the old one is still alive. Only a page reload can
      // recover that state; a still-pending cleanup recovers when it settles.
      playerUI.reset();
      playerUI.detach();
      window.location.hash = playerReturnRoute.startsWith('#/play/')
        ? '#/item/' + (playingItem.value?.SeriesId || playingItem.value?.Id) : playerReturnRoute;
    }

    // `playerUI` is wrapped in reactive(): the browser unwraps its refs while
    // the VM harness keeps the ref object. Accept either shape so the error
    // context is never lost between them.
    function playerError() {
      const current = playerUI.error;
      return current && typeof current === 'object' && 'value' in current ? current.value : current;
    }

    function retryPlayback(compatible = false) {
      // A room member must restart through the room command channel: a local
      // retry would pick a non-frozen source and desync the room's attempt/Ready
      // state (review 06b/W-04).
      if (roomSeam.roomTransportBlocked()) { roomSeam.notifyRoomLocked(); return; }
      const context = playerError()?.retryContext;
      const item = context?.item || playingItem.value;
      if (!item) return;
      playerUI.reset();
      // Compatibility playback keeps the selected source, resume position,
      // pause intent, volume and track preferences, but re-negotiates with
      // direct play/stream disabled and only the refreshed TranscodingUrl.
      playItem(item, compatible
        ? (playSrc.value?.Id || context?.mediaSourceId || null)
        : (context?.mediaSourceId || null), {
        startSeconds: context?.startSeconds, paused: context?.paused,
        audioIndex: context?.audioIndex, subtitleIndex: context?.subtitleIndex,
        // The failed selection is consumed: a plain retry negotiates the
        // normal profile again, while "兼容播放" is the explicit forced
        // transcode (A2/W08). Otherwise 重试 would silently repeat a failing
        // forced transcode.
        forceTranscode: compatible ? true : undefined,
      });
    }

    function selectErrorSource(id) {
      const context = playerError()?.retryContext;
      if (context) context.mediaSourceId = id;
    }

    /* ---- track / version switching ---- */
    async function switchVersion(id) {
      if (!player || id === playMediaSourceId.value) return;
      if (playerUI.busy || trackBusy.value) return;
      const instance = player;
      trackBusy.value = true;
      playerUI.begin('version');
      try {
        await playItem(playingItem.value, id, { startSeconds: instance.positionTicks / 10000000,
          paused: !instance.playing, playbackRate: rateUI.playbackRate.value });
      } catch (e) {
        toasts.push({ message: '版本切换失败：' + safeError(e), kind: 'error' });
      } finally {
        trackBusy.value = false;
      }
    }

    async function selectAudio(index) {
      if (!player || index === playAudioIndex.value) return;
      if (playerUI.busy || trackBusy.value) return;
      const instance = player;
      trackBusy.value = true;
      try {
        let switched = false;
        try { switched = await instance.selectAudio(index); } catch (e) { switched = false; }
        if (switched) { playAudioIndex.value = index; playerUI.end(); return; }
        playerUI.begin('audio');
        await playItem(playingItem.value, playMediaSourceId.value, { audioIndex: index,
          subtitleIndex: wasmSubTrack.value, startSeconds: instance.positionTicks / 10000000,
          paused: !instance.playing, forceTranscode: !!instance.core?.isHls?.(),
          playbackRate: rateUI.playbackRate.value });
      } catch (e) {
        toasts.push({ message: '音轨切换失败：' + safeError(e), kind: 'error' });
      } finally {
        trackBusy.value = false;
      }
    }

    /* ---- subtitles ---- */
    function handleAudioError(instance, generation, message) {
      if (player !== instance || generation !== playbackGeneration) return;
      const text = safeError(message) || '音轨加载失败';
      // onState repeats for progress/play events; report one failure once.
      if (text === lastAudioError) return;
      lastAudioError = text;
      toasts.push({ message: text, kind: 'error' });
    }

    function handleSubtitleError(instance, generation, message) {
      if (player !== instance || generation !== playbackGeneration) return;
      const text = safeError(message) || '字幕加载失败';
      if (subtitleAttempt && subtitleAttempt.instance === instance && subtitleAttempt.generation === generation) {
        subtitleAttempt.failed = true; subtitleAttempt.message = text;
        return;
      }
      // Playback is already running: the error must be visible now, not
      // stored in a startup variable nobody reads anymore (W11).
      if (playbackStarted) {
        wasmSubTrack.value = -1;
        toasts.push({ message: text, kind: 'error' });
        return;
      }
      startupSubtitleError = { instance, generation, message: text };
    }

    // selectSubtitle() resolves to a boolean: true only when the client
    // actually applied (or closed) the track. `undefined` means the engine
    // did not confirm the result and is not treated as success.
    async function attemptSubtitleSelection(instance, index, generation) {
      const attempt = { instance, generation, serial: ++subtitleSwitchSerial, failed: false, message: '' };
      subtitleAttempt = attempt;
      let applied;
      try {
        applied = await instance.selectSubtitle(index);
      } catch (e) {
        if (attempt.instance === instance && attempt.generation === generation) { attempt.failed = true; attempt.message = safeError(e); }
      }
      if (subtitleAttempt === attempt) subtitleAttempt = null;
      if (!attempt.failed && applied !== true) {
        attempt.failed = true;
        if (!attempt.message) attempt.message = '字幕引擎未确认选择结果';
      }
      const ok = !attempt.failed && instance === player && generation === playbackGeneration;
      return { ok, message: attempt.message };
    }

    async function selectSubtitle(idx) {
      const instance = player;
      if (!instance || !playSrc.value || subtitleBusy.value) return;
      const oldIndex = wasmSubTrack.value;
      if (idx === oldIndex) return;
      subtitleBusy.value = true;
      const generation = playbackGeneration;
      try {
        const result = await attemptSubtitleSelection(instance, idx, generation);
        if (instance !== player || generation !== playbackGeneration) return;
        if (result.ok) {
          wasmSubTrack.value = idx;
          if (idx >= 0) lastSubtitleIndex = idx;
          return;
        }
        // Failed: restore the previously confirmed track, else turn subtitles off.
        const restore = await attemptSubtitleSelection(instance, oldIndex, generation);
        if (instance !== player || generation !== playbackGeneration) return;
        if (restore.ok) { wasmSubTrack.value = oldIndex; return; }
        const closed = await attemptSubtitleSelection(instance, -1, generation);
        if (instance !== player || generation !== playbackGeneration) return;
        wasmSubTrack.value = -1;
        toasts.push({ message: closed.ok ? '字幕切换失败，已关闭字幕' : '字幕切换失败', kind: 'error' });
      } finally {
        if (generation === playbackGeneration) subtitleBusy.value = false;
        refreshIcons();
      }
    }

    function toggleSubtitleKey() {
      if (!subtitleTracks.value.length) return;
      if (wasmSubTrack.value >= 0) { lastSubtitleIndex = wasmSubTrack.value; selectSubtitle(-1); }
      else if (lastSubtitleIndex >= 0) selectSubtitle(lastSubtitleIndex);
    }

    /* ---- progress / volume / shortcuts ---- */
    // A cancelled drag (pointercancel) must not be committed by the change
    // event some browsers still fire afterwards; the next input event
    // starts a new interaction and clears the flag.
    let scrubCancelled = false;
    function previewSeek(value) {
      // Room mode: the progress bar is disabled in the template, and a
      // keyboard/programmatic preview must not start a local scrub either.
      if (roomSeam.roomTransportBlocked()) { roomSeam.notifyRoomLocked(); return; }
      scrubCancelled = false;
      seekPreview.value = Number(value);
    }

    // The browser fires pointerup before change on a range slider. Clearing the
    // preview on pointerup would let Vue rewrite the input value to the stale
    // engine time before change reads it, snapping the thumb back to the
    // pre-drag position. Commit from the authoritative preview instead; the
    // change event that follows re-commits the same value harmlessly.
    function endScrub() {
      if (roomSeam.roomTransportBlocked()) { cancelScrub(); return; }
      if (seekPreview.value == null) return;
      commitScrubValue(seekPreview.value);
    }

    function cancelScrub() { scrubCancelled = true; seekPreview.value = null; }

    function onWasmSeek(value) {
      if (roomSeam.roomTransportBlocked()) { roomSeam.notifyRoomLocked(); cancelScrub(); return; }
      if (scrubCancelled) { scrubCancelled = false; return; }
      const seconds = seekPreview.value != null ? seekPreview.value : parseFloat(value);
      commitScrubValue(seconds);
    }

    function commitScrubValue(seconds) {
      if (roomSeam.roomTransportBlocked()) { roomSeam.notifyRoomLocked(); return; }
      if (!Number.isFinite(seconds)) return;
      seekPreview.value = null;
      wasmTime.value = seconds;
      commitSeek(seconds);
    }

    // commitSeek is the debounced scrub commit; the queue owns the timer so a
    // teardown clears it together with the rest of this generation's seeks
    // (playback-seek-queue.js).
    function commitSeek(seconds) {
      seekQueue.commit(seconds);
    }

    // runEngineSeek is the one real serialized engine seek. The optional settle
    // callback is the watch party seam: only the actual engine completion (or
    // failure) may confirm an external Seek command. Queuing a newer target is
    // never reported as completion of the old one.
    function runEngineSeek(target, settle) {
      seekQueue.request(target, settle);
    }

    /* ---- watch party startup result (I1) ---- */
    // buildStartupResult is a copy of the confirmed engine facts: the caller
    // cannot reach the engine instance through it. The normalization lives in
    // playback-room-seam.js next to the per-generation startup registry.
    function buildStartupResult(instance, generation) {
      const attempt = instance && instance.eioAttempt ? instance.eioAttempt : null;
      return roomSeam.buildResult(generation, {
        itemId: (instance && instance.eioItemId) || playerItemId || null,
        mediaSourceId: playMediaSourceId.value || null,
        attemptId: attempt && attempt.attemptId ? attempt.attemptId : null,
        playing: !!(instance && instance.playing),
        positionTicks: Number(instance && instance.positionTicks) || 0,
        durationTicks: Math.round((Number(instance && instance.duration) || 0) * 10000000),
        rate: Number(instance && instance.playbackRate) || 1,
      });
    }

    // The seam module is generation-agnostic: the session binds the live
    // playbackGeneration when a caller (the room layer) waits for a start.
    function awaitPlaybackStart() {
      return roomSeam.awaitPlaybackStart(playbackGeneration);
    }

    /* ---- watch party seams (read-only snapshot + confirmed transport) ---- */
    // The room layer reads this snapshot to compare its own engine against the
    // server anchor. It is a copy: no caller can reach the engine through it.
    function playbackSnapshot() {
      const instance = player;
      if (!instance) return null;
      const attempt = instance.eioAttempt || null;
      const durationTicks = Math.round((Number(instance.duration) || 0) * 10000000);
      return {
        generation: playbackGeneration,
        itemId: playerItemId || null,
        mediaSourceId: playMediaSourceId.value || null,
        attemptId: attempt && attempt.attemptId ? attempt.attemptId : null,
        started: playbackStarted,
        // This engine generation exposes no stalled flag; "buffering" here means
        // the startup buffer, i.e. the engine has not confirmed playback yet.
        buffering: !playbackStarted,
        playing: !!instance.playing,
        positionTicks: Number(instance.positionTicks) || 0,
        durationTicks,
        rate: Number(instance.playbackRate) || 1,
      };
    }

    function externalTransport(action) {
      const instance = player;
      const generation = playbackGeneration;
      if (!instance) return Promise.reject(new Error('no-active-playback'));
      let operation;
      if (action === 'play') operation = Promise.resolve(instance.play());
      else if (action === 'pause') operation = Promise.resolve(instance.pause());
      else return Promise.reject(new Error('unsupported-transport'));
      return operation.then(() => {
        if (player !== instance || generation !== playbackGeneration) throw new Error('stale-generation');
        const playing = !!instance.playing;
        if ((action === 'play') !== playing) throw new Error('transport-not-confirmed');
        return { playing, positionTicks: Number(instance.positionTicks) || 0, generation };
      });
    }

    function externalPlay() { return externalTransport('play'); }
    function externalPause() { return externalTransport('pause'); }

    // externalSeek resolves only after the serialized engine seek actually ran;
    // an enqueue is never reported as success.
    function externalSeek(seconds) {
      const instance = player;
      const generation = playbackGeneration;
      if (!instance) return Promise.reject(new Error('no-active-playback'));
      const target = Math.max(0, Number(seconds) || 0);
      return new Promise((resolve, reject) => {
        runEngineSeek(target, result => {
          if (player !== instance || generation !== playbackGeneration) {
            reject(new Error('stale-generation'));
            return;
          }
          if (!result || !result.ok) {
            reject(result && result.error ? result.error : new Error('seek-not-confirmed'));
            return;
          }
          resolve({ positionTicks: Number(instance.positionTicks) || 0, generation });
        });
      });
    }

    function seekBy(delta) {
      if (roomSeam.roomTransportBlocked()) { roomSeam.notifyRoomLocked(); return; }
      if (!player) return;
      const duration = wasmDuration.value;
      if (!duration || !Number.isFinite(duration) || duration <= 0) return;
      const base = seekPreview.value ?? wasmTime.value;
      const target = Math.max(0, Math.min(duration, base + Number(delta)));
      seekPreview.value = null;
      wasmTime.value = target;
      commitSeek(target);
    }

    // Adjacent-episode stepping is an ordinary player control; in a room the
    // frozen source must not be replaced by the local next/previous queue.
    function playAdjacent(episode) {
      if (roomSeam.roomTransportBlocked()) { roomSeam.notifyRoomLocked(); return Promise.resolve(false); }
      if (!episode) return Promise.resolve(false);
      return Promise.resolve(playItem(episode)).then(() => true, () => false);
    }

    // Playback rate participates in the room timeline (rate 1), so in a room it
    // is only changed through the host command channel. Ordinary playback keeps
    // the existing rateUI contract and return value.
    function selectPlaybackRate(rate) {
      if (roomSeam.roomTransportBlocked()) {
        roomSeam.notifyRoomLocked();
        return Promise.resolve(false);
      }
      return Promise.resolve(rateUI.selectPlaybackRate(rate));
    }

    function changeVolume(value) {
      const volume = Math.max(0, Math.min(1, Number(value) || 0));
      playerVolume.value = volume;
      if (volume > 0) lastNonZeroVolume.value = volume;
      player?.setVolume(volume);
    }
    function toggleMute() {
      if (playerVolume.value > 0) { lastNonZeroVolume.value = playerVolume.value; changeVolume(0); }
      else changeVolume(lastNonZeroVolume.value || 1);
    }
    function toggleFullscreen() {
      const result = document.fullscreenElement ? document.exitFullscreen() : playerContainer.value?.requestFullscreen();
      result?.catch(e => toasts.push({ message: '无法进入全屏：' + safeError(e), kind: 'error' }));
    }
    function wasmTogglePause() {
      if (roomSeam.roomTransportBlocked()) { roomSeam.notifyRoomLocked(); return; }
      if (!player) return;
      Promise.resolve(player.playing ? player.pause() : player.play())
        .catch(e => toasts.push({ message: '播放失败：' + safeError(e), kind: 'error' }));
    }

    return {
      // Template state and derived view models.
      playerContainer, playerAlive, playerMode, playItemId, playingItem, playSrc, playMediaSourceId,
      wasmPlaying, wasmTime, wasmDuration, wasmTimeHuman, wasmDurationHuman, wasmSubTrack, playerMessage,
      playVersions, playAudioIndex, episodeQueue, episodeQueueLoading, episodeQueuePartial, queueError,
      trackBusy, subtitleBusy, playerVolume, lastNonZeroVolume, seekPreview,
      previousEpisode, nextEpisode, audioTracks, subtitleTracks, versionOptions, audioOptions,
      subtitleOptions, playerLoadingText, seekTitle, seekPercent,
      // Adapters (UI state, rate selection, telemetry HUD, playback information).
      playerUI, rateUI, playerTelemetry, playerPlaybackInfo,
      playerExperience: playerExperience.controls, playerChapters: playerExperience.chapters,
      // Entry / teardown / retry.
      playItem, startPlayerFromRoute, stopPlayer, exitPlayer, retryPlayback, selectErrorSource,
      retryEpisodeQueue, toggleEpisodeMenu, refreshPlaybackInfo, switchVersion, selectAudio, selectSubtitle,
      // Transport controls driven by the template and playerUI actions.
      previewSeek, endScrub, cancelScrub, onWasmSeek, changeVolume, toggleMute, toggleFullscreen,
      wasmTogglePause, seekBy, toggleSubtitleKey, playAdjacent, selectPlaybackRate,
      // Watch party seams: waitable route startup (I1), local-control lock (I2),
      // read-only engine snapshot, confirmed transport and the teardown
      // notification. Ordinary players never call onSessionEnd.
      awaitPlaybackStart,
      setWatchRoomControl: roomSeam.setRoomActive,
      roomTransportLocked: roomSeam.roomTransportLocked,
      playbackSnapshot, externalPlay, externalPause, externalSeek, onSessionEnd,
      // Shared router handoff: the page lifecycle clears it on leaves/logout.
      pendingSelection,
    };
  }

  window.EIOPlaybackSession = { create };
})();
