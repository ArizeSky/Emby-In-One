(function (root, factory) {
  'use strict';
  const api = factory(root);
  if (typeof module === 'object' && module.exports) module.exports = api;
  else root.EIOPlayerExperience = api;
})(typeof window === 'undefined' ? globalThis : window, function (browser) {
  'use strict';

  const FIT_KEY = 'eio_player_fit_mode';
  const FITS = ['contain', 'cover', 'fill'];
  const FIT_LABELS = { contain: '适应', cover: '裁切', fill: '铺满' };
  // A blocked/stale startup-trace script must not break playback: the session
  // and the engine always receive a callable object that records nothing.
  const NOOP_TRACE = { begin() {}, stage: (_name, work) => (typeof work === 'function' ? work() : work),
    mark() {}, observeFrame: () => null, snapshot: () => null, cancel() {} };

  function create({ reactive, getArtwork, roomLocked, seekBy, seekTo, getAdjacent, playAdjacent, onCountdown, onCancelCountdown, onPiPError, subtitleSettings, exit }) {
    const { document, navigator } = browser;
    const mediaSession = navigator?.mediaSession;
    let fitMode = 'contain';
    try {
      const saved = browser.localStorage.getItem(FIT_KEY);
      if (FITS.includes(saved)) fitMode = saved;
    } catch { /* Site storage is optional. */ }
    const controls = reactive({
      fitMode, get fitLabel() { return FIT_LABELS[this.fitMode]; },
      pipAvailable: false, pipActive: false, cycleFitMode, togglePiP,
    });
    // Start-up phases (negotiation, engine load, first frame) live in
    // player-startup-trace.js; the session owns begin(), the engine reports its
    // own load/play/first-frame facts, and the playback-info panel reads snapshots.
    const newTrace = () => browser.EIOPlayerStartupTrace && typeof browser.EIOPlayerStartupTrace.create === 'function'
      ? browser.EIOPlayerStartupTrace.create() : NOOP_TRACE;
    let startupTrace = newTrace();
    // Chapter/marker state lives in player-chapters.js; this module only
    // forwards its own lifecycle and exposes the view to the template.
    const chapters = browser.EIOPlayerChapters.create({
      reactive, seekTo, playAdjacent, getAdjacent, roomLocked, exit, onCountdown, onCancelCountdown,
    });
    let session = null;
    let video = null;
    let pipPending = null;
    let wakeRequest = null;
    let position = null;

    function cycleFitMode() {
      const mode = FITS[(FITS.indexOf(controls.fitMode) + 1) % FITS.length];
      controls.fitMode = mode;
      try { browser.localStorage.setItem(FIT_KEY, mode); } catch { /* Keep the in-page preference. */ }
    }

    function onPiPChange() {
      controls.pipActive = video !== null && document.pictureInPictureElement === video;
    }

    function exitPiP(element) {
      if (element && document.pictureInPictureElement === element) return document.exitPictureInPicture();
    }

    function setVideo(next) {
      if (video === next) return;
      if (video) {
        video.removeEventListener('enterpictureinpicture', onPiPChange);
        video.removeEventListener('leavepictureinpicture', onPiPChange);
        exitPiP(video)?.catch(() => {});
      }
      video = next;
      pipPending = null;
      video?.addEventListener('enterpictureinpicture', onPiPChange);
      video?.addEventListener('leavepictureinpicture', onPiPChange);
      controls.pipAvailable = video !== null;
      onPiPChange();
    }

    async function togglePiP() {
      const element = video;
      if (!element || pipPending) return;
      const request = pipPending = {};
      try {
        if (document.pictureInPictureElement === element) await exitPiP(element);
        else {
          await element.requestPictureInPicture();
          if (video !== element) await exitPiP(element);
        }
      } catch {
        if (video === element) onPiPError();
      } finally {
        if (pipPending === request) pipPending = null;
        onPiPChange();
      }
    }

    function syncWakeLock() {
      if (!navigator?.wakeLock) return;
      if (!session?.playing || document.hidden) {
        const lock = wakeRequest?.lock;
        wakeRequest = null;
        if (lock && !lock.released) lock.release().catch(() => {});
      } else if (!wakeRequest) {
        const request = wakeRequest = {};
        navigator.wakeLock.request('screen').then(lock => {
          if (wakeRequest === request) request.lock = lock;
          else if (!lock.released) return lock.release();
        }).catch(() => {});
      }
    }

    const actions = {
      play: () => session.player.play(),
      pause: () => session.player.pause(),
      seekbackward: ({ seekOffset = 10 }) => { if (position) seekBy(-seekOffset); },
      seekforward: ({ seekOffset = 10 }) => { if (position) seekBy(seekOffset); },
      seekto: ({ seekTime }) => { if (position) seekTo(Math.max(0, Math.min(position.duration, seekTime))); },
      previoustrack: () => playAdjacent(getAdjacent(-1)),
      nexttrack: () => playAdjacent(getAdjacent(1)),
    };

    function setActions(current) {
      for (const [name, action] of Object.entries(actions)) {
        try {
          mediaSession.setActionHandler(name, current ? async details => {
            if (current !== session || !current.ready || roomLocked()) return;
            try { await action(details); } catch { /* Playback may end while handling a system command. */ }
          } : null);
        } catch { /* Browsers support different action sets. */ }
      }
    }

    function setMetadata(current, artwork = []) {
      const { item } = current;
      mediaSession.metadata = new browser.MediaMetadata({
        title: item.Name || '',
        artist: item.Artists?.join(', ') || item.AlbumArtist || item.SeriesName || '',
        album: item.Album || item.SeriesName || '',
        artwork,
      });
    }

    async function loadArtwork(current) {
      const src = getArtwork(current.item);
      if (!src) return;
      const response = await browser.fetch(src, { signal: current.abort.signal });
      if (!response.ok) return;
      const image = await response.blob();
      if (session !== current) return;
      // MediaSession receives the picture without the image URL's auth query.
      const reader = new browser.FileReader();
      reader.onload = () => {
        if (session === current) setMetadata(current, [{ src: reader.result }]);
      };
      reader.readAsDataURL(image);
    }

    function syncPosition(player, state, playingChanged) {
      const duration = state.duration ?? player.duration;
      const time = state.time ?? player.positionTicks / 10000000;
      const playbackRate = state.playbackRate ?? player.playbackRate ?? 1;
      if (!Number.isFinite(duration) || duration <= 0 || !Number.isFinite(time)
          || !Number.isFinite(playbackRate) || playbackRate <= 0 || player.mediaSource?.IsInfiniteStream
          || (player.video || player.core?.video)?.duration === Infinity || player.core?.isLive?.()) {
        clearPosition();
        return;
      }
      const seconds = Math.max(0, Math.min(duration, time));
      if (!playingChanged && position?.duration === duration && position.playbackRate === playbackRate
          && (position.position === seconds || (session.playing && state.timeTick && Math.floor(position.position) === Math.floor(seconds)))) return;
      position = { duration, position: seconds, playbackRate };
      mediaSession.setPositionState?.(position);
    }

    function clearPosition() {
      if (!position) return;
      position = null;
      mediaSession?.setPositionState?.();
    }

    function sizeCanvas(player, engine) {
      const core = player.core;
      if (!core?.canvas || engine?.mse !== false || !engine.width || !engine.height) return;
      const id = core.getSelectedVideoStreamId();
      const codec = core.getStreams().find(stream => stream.id === id)?.codecparProxy;
      const sar = codec?.sampleAspectRatio;
      const width = codec?.width || engine.width;
      const displayWidth = sar?.num > 0 && sar.den > 0 ? Math.max(1, Math.floor(width * sar.num / sar.den)) : width;
      player.host?.style?.setProperty('--eio-video-aspect', displayWidth / (codec?.height || engine.height));
      player.host?.classList?.add('eio-player-decoder');
    }

    function update(player, state = {}) {
      if (session?.player !== player) return;
      chapters.update({ time: state.time, duration: state.duration });
      // Local imports live on the subtitle controller, so the menu follows the
      // engine's own state instead of keeping a second copy that can go stale.
      const localName = player.subtitles?.local?.name || '';
      if (subtitleSettings && subtitleSettings.view.localName !== localName) subtitleSettings.view.localName = localName;
      const engine = state.playbackInfo;
      if (!session.ready && engine?.phase !== 'confirmed') return;
      session.ready = true;
      if (engine?.phase === 'confirmed' && session.engine !== engine) {
        session.engine = engine;
        sizeCanvas(player, engine);
      }
      if (document.pictureInPictureEnabled) {
        const element = player.video || player.core?.video;
        setVideo(element?.videoWidth && !element.disablePictureInPicture && element.requestPictureInPicture ? element : null);
      }
      const playing = state.playing ?? player.playing;
      const playingChanged = session.playing !== playing;
      session.playing = playing;
      syncWakeLock();
      if (!mediaSession) return;
      if (playingChanged) mediaSession.playbackState = playing ? 'playing' : 'paused';
      syncPosition(player, state, playingChanged);
    }

    function start(player, item, engine, sourceId) {
      const current = session = { player, item, ready: true, playing: null, abort: new AbortController() };
      // The engine loaded and the session is about to publish Playing: this is
      // the start-up total the trace reports.
      startupTrace.mark('confirmed');
      chapters.start(item, sourceId);
      // A new playback starts on the source clock and without a local file.
      subtitleSettings?.resetDelay();
      subtitleSettings?.clearLocal();
      if (navigator?.wakeLock) document.addEventListener('visibilitychange', syncWakeLock);
      if (mediaSession) {
        setActions(current);
        if (typeof browser.MediaMetadata === 'function') {
          setMetadata(current);
          loadArtwork(current).catch(() => {});
        }
      }
      update(player, { playbackInfo: engine });
    }

    function resetEngine(player) {
      if (session?.player !== player) return;
      // An engine rebuild drops every subtitle layer, including a local file.
      subtitleSettings?.clearLocal();
      session.engine = null;
      session.ready = false;
      session.playing = false;
      player.host?.classList?.remove('eio-player-decoder');
      player.host?.style?.removeProperty('--eio-video-aspect');
      setVideo(null);
      syncWakeLock();
      if (mediaSession) mediaSession.playbackState = 'paused';
      clearPosition();
    }

    function ended() {
      return chapters.ended();
    }

    function stop() {
      // Detail or negotiation may still be pending before session exists.
      startupTrace.cancel();
      // A detached engine may still report point events through its own reference.
      startupTrace = newTrace();
      if (!session) return;
      session.abort.abort();
      session = null;
      chapters.cancel();
      subtitleSettings?.clearLocal();
      if (navigator?.wakeLock) document.removeEventListener('visibilitychange', syncWakeLock);
      setVideo(null);
      syncWakeLock();
      if (mediaSession) {
        setActions(null);
        mediaSession.metadata = null;
        mediaSession.playbackState = 'none';
      }
      clearPosition();
    }

    return { controls, chapters: chapters.view, start, update, ended, resetEngine, stop, get trace() { return startupTrace; } };
  }

  return { create };
});
