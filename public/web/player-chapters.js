/*!
 * EIO player chapters - chapter ticks, intro/credits markers and the
 * next-episode countdown (UMD, window.EIOPlayerChapters).
 *
 * The module owns only the chapter/marker/countdown view state. Seeking and
 * episode switching are injected, so it never touches the engine, the router
 * or the watch-party controller. Emby chapter markers are optional: without
 * Chapters the view stays empty and the template hides every entry point.
 */
(function (root, factory) {
  'use strict';
  const api = factory();
  if (typeof module === 'object' && module.exports) module.exports = api;
  else root.EIOPlayerChapters = api;
})(typeof window === 'undefined' ? globalThis : window, function () {
  'use strict';

  const COUNTDOWN_SECONDS = 8;
  const TICKS_PER_SECOND = 1e7;

  function secondsOf(chapter) {
    const ticks = chapter && chapter.StartPositionTicks;
    return typeof ticks === 'number' && Number.isFinite(ticks) && ticks >= 0
      ? ticks / TICKS_PER_SECOND : null;
  }

  function formatTime(seconds) {
    const total = Math.max(0, Math.round(seconds));
    const pad = value => (value < 10 ? '0' : '') + value;
    const hours = Math.floor(total / 3600);
    const minutes = Math.floor((total % 3600) / 60);
    return hours
      ? hours + ':' + pad(minutes) + ':' + pad(total % 60)
      : minutes + ':' + pad(total % 60);
  }

  function create({ reactive, seekTo, playAdjacent, getAdjacent, roomLocked, exit, onCountdown, onCancelCountdown }) {
    const view = reactive({
      chapters: [],
      menuOpen: false,
      introVisible: false,
      creditsVisible: false,
      countdownVisible: false,
      countdownSeconds: 0,
      countdownTitle: '',
      countdownPercent: 0,
    });

    let chapterList = [];
    let intro = null;
    let creditsStart = -1;
    let duration = 0;
    let time = 0;
    let introDismissed = false;
    let creditsDismissed = false;
    let autoNextBlocked = false;
    let countdownToken = 0;
    let countdownTimer = null;
    let countdownFrom = 0;
    let pendingNext = null;

    function locked() {
      return !!roomLocked();
    }

    function nextEpisode() {
      if (locked()) return null;
      const next = getAdjacent(1);
      return next && next.Id ? next : null;
    }

    function leave() {
      if (typeof exit === 'function') exit();
    }

    /* ---- chapter + marker parsing ---- */
    function readChapters(item, sourceId) {
      const sources = Array.isArray(item && item.MediaSources) ? item.MediaSources : [];
      const source = sources.find(entry => entry && entry.Id === sourceId);
      const list = source && Array.isArray(source.Chapters) && source.Chapters.length
        ? source.Chapters
        : item && item.Chapters;
      return Array.isArray(list) ? list : [];
    }

    function readMarkers(list) {
      const starts = [];
      const ends = [];
      let credits = -1;
      for (const chapter of list) {
        const marker = chapter && chapter.MarkerType;
        const seconds = secondsOf(chapter);
        if (seconds == null) continue;
        if (marker === 'IntroStart') starts.push(seconds);
        else if (marker === 'IntroEnd') ends.push(seconds);
        else if (marker === 'CreditsStart' && (credits < 0 || seconds < credits)) credits = seconds;
      }
      starts.sort((left, right) => left - right);
      ends.sort((left, right) => left - right);
      for (const start of starts) {
        const end = ends.find(value => value > start);
        if (end != null) return { intro: { start, end }, credits };
      }
      return { intro: null, credits };
    }

    function renderChapters() {
      view.chapters = chapterList
        .filter(chapter => duration <= 0 || chapter.seconds <= duration)
        .map(chapter => ({
          name: chapter.name,
          seconds: chapter.seconds,
          time: formatTime(chapter.seconds),
          percent: duration > 0 ? Math.max(0, Math.min(100, chapter.seconds / duration * 100)) : 0,
        }));
    }

    function syncFlags() {
      const isLocked = locked();
      view.introVisible = !isLocked && !introDismissed && intro !== null
        && time >= intro.start && time < intro.end;
      const next = !view.countdownVisible && !isLocked ? nextEpisode() : null;
      view.creditsVisible = !!next && !creditsDismissed && creditsStart >= 0
        && time >= creditsStart && (duration <= 0 || time < duration - 0.5);
      if (view.countdownVisible && (isLocked || (countdownFrom > 0 && time < countdownFrom - 5))) {
        cancelCountdown();
      }
    }

    /* ---- next-episode countdown ---- */
    function clearCountdown() {
      countdownToken += 1;
      if (countdownTimer !== null) clearInterval(countdownTimer);
      countdownTimer = null;
      countdownFrom = 0;
      pendingNext = null;
      view.countdownVisible = false;
      view.countdownSeconds = 0;
      view.countdownTitle = '';
      view.countdownPercent = 0;
    }

    function startCountdown(next) {
      clearCountdown();
      autoNextBlocked = false;
      creditsDismissed = true;
      pendingNext = next;
      onCountdown?.();
      countdownFrom = time;
      view.countdownTitle = next.Name || next.SeriesName || '下一集';
      view.countdownSeconds = COUNTDOWN_SECONDS;
      view.countdownPercent = 0;
      view.countdownVisible = true;
      view.creditsVisible = false;
      const token = countdownToken;
      countdownTimer = setInterval(() => {
        if (token !== countdownToken || !view.countdownVisible) return;
        if (locked()) { cancelCountdown(); return; }
        view.countdownSeconds -= 1;
        view.countdownPercent = (COUNTDOWN_SECONDS - view.countdownSeconds) * 100 / COUNTDOWN_SECONDS;
        if (view.countdownSeconds <= 0) playNextNow();
      }, 1000);
    }

    function playNextNow() {
      if (!view.countdownVisible) return;
      const next = pendingNext;
      clearCountdown();
      const current = nextEpisode();
      if (!next || !current || current.Id !== next.Id) { leave(); return; }
      Promise.resolve(playAdjacent(next)).then(ok => { if (ok === false) leave(); });
    }

    function cancelCountdown() {
      if (!view.countdownVisible) return;
      onCancelCountdown?.();
      autoNextBlocked = true;
      creditsDismissed = true;
      view.creditsVisible = false;
      clearCountdown();
    }

    /* ---- lifecycle ---- */
    function start(item, sourceId) {
      clearCountdown();
      autoNextBlocked = false;
      introDismissed = false;
      creditsDismissed = false;
      time = 0;
      const runtime = Number(item && item.RunTimeTicks);
      duration = Number.isFinite(runtime) && runtime > 0 ? runtime / TICKS_PER_SECOND : 0;
      const raw = readChapters(item, sourceId);
      const markers = readMarkers(raw);
      intro = markers.intro;
      creditsStart = markers.credits;
      const chapters = [];
      for (const chapter of raw) {
        const seconds = secondsOf(chapter);
        if (seconds == null || chapter.MarkerType) continue;
        const name = typeof chapter.Name === 'string' ? chapter.Name.trim() : '';
        chapters.push({ seconds, name });
      }
      chapters.sort((left, right) => left.seconds - right.seconds);
      chapterList = chapters.map((chapter, index) => ({
        seconds: chapter.seconds,
        name: chapter.name || '章节 ' + (index + 1),
      }));
      renderChapters();
      syncFlags();
    }

    function update(state = {}) {
      const nextDuration = Number(state.duration);
      if (Number.isFinite(nextDuration) && nextDuration > 0 && nextDuration !== duration) {
        duration = nextDuration;
        renderChapters();
      }
      const nextTime = Number(state.time);
      if (Number.isFinite(nextTime) && nextTime >= 0) time = nextTime;
      syncFlags();
    }

    function ended() {
      if (view.countdownVisible) return true;
      if (autoNextBlocked) return false;
      const next = nextEpisode();
      if (!next) return false;
      startCountdown(next);
      return true;
    }

    function cancel() {
      clearCountdown();
      view.introVisible = false;
      view.creditsVisible = false;
      view.menuOpen = false;
    }

    /* ---- user actions (also reachable from the template) ---- */
    function toggleMenu() {
      view.menuOpen = !view.menuOpen;
    }

    function jumpTo(seconds) {
      const target = Number(seconds);
      if (!Number.isFinite(target) || target < 0) return;
      view.menuOpen = false;
      seekTo(duration > 0 ? Math.min(duration, target) : target);
    }

    function skipIntro() {
      if (!view.introVisible || !intro) return;
      const target = duration > 0 ? Math.min(duration, intro.end) : intro.end;
      introDismissed = true;
      view.introVisible = false;
      time = target;
      seekTo(target);
    }

    function skipCredits() {
      if (!view.creditsVisible) return;
      creditsDismissed = true;
      view.creditsVisible = false;
      const next = nextEpisode();
      if (next) startCountdown(next);
    }

    Object.assign(view, { toggleMenu, jumpTo, skipIntro, skipCredits, playNextNow, cancelCountdown });

    return { view, start, update, ended, cancel, jumpTo, skipIntro, skipCredits, playNextNow, cancelCountdown };
  }

  return { create };
});
