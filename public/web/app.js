/* Emby-In-One Web Player — single-page application (V1.4.4-rc2)
 *
 * Vue 3 global build, no build step. Player engine: player-libmedia.js (window.EIOPlayer).
 * Playback session (player region): playback-session.js
 * (window.EIOPlaybackSession) — injected and destructured below.
 * Presentation state: ui.js / page-state.js / player-ui.js / ui-components.js.
 */
(function () {
  const { createApp, ref, reactive, computed, watch, onMounted, onBeforeUnmount, nextTick } = Vue;

  const API = ''; // same origin
  const { query, all: allItems, episodeOrder, defaultAudio, defaultSubtitle } = EIOData;
  const {
    isPartialResults, createPendingSelection, createEpisodeQueue,
    compatibleStream, createCleanupGate,
  } = EIOPlayback;
  const { resumeCardView } = window.EIOResumeCard;

  // Browsers may refuse site storage (privacy mode, blocked cookies). A raw
  // localStorage access throws, which used to turn every request into "login
  // failed" before it was even sent. Reads/writes degrade to a per-session memory
  // map so the app stays usable and the real problem is reported once.
  const memoryStorage = Object.create(null);
  function storageGet(key) {
    try { return window.localStorage['getItem'](key); } catch (error) { return key in memoryStorage ? memoryStorage[key] : null; }
  }
  const imageApiKey = ref(encodeURIComponent(storageGet('eio_token') || ''));
  function syncImageToken(event) {
    if (event.key === 'eio_token' || event.key === null) imageApiKey.value = encodeURIComponent(storageGet('eio_token') || '');
  }
  function storageSet(key, value) {
    if (key === 'eio_token') imageApiKey.value = encodeURIComponent(value);
    try { window.localStorage['setItem'](key, value); } catch (error) { memoryStorage[key] = String(value); }
  }
  function storageRemove(key) {
    if (key === 'eio_token') imageApiKey.value = '';
    try { window.localStorage['removeItem'](key); } catch (error) { /* storage unavailable */ }
    delete memoryStorage[key];
  }
  // Set by setup() so a partial-results response can surface a lightweight toast
  // without api() needing the reactive toast store directly (plan §8.9).
  let notifyPartialResults = null;
  // Set by setup() for the same reason: api() lives outside the component and
  // cannot touch page/login state itself. It is the only authority allowed to
  // end a browsing session on a 401 (W-3).
  let notifySessionExpired = null;
  let accountEpoch = 0;
  // A 401 from the login request itself means "wrong credentials", not "the
  // session expired", and must keep its own message.
  const AUTHENTICATE_PATH = '/Users/AuthenticateByName';


  // Server-side playback feature flags (/System/PlaybackFeatures). The
  // dual-cache flag is opt-in and absent means off; a fetch failure keeps
  // baseline playback and never blocks the player.
  const playbackFeatures = { dualCache: false, dualCacheBudget: null, watchParty: false };
  // Fallback budget only for older backends that do not send
  // dualCacheBudget; the server-controlled values are the primary source.
  // These mirror the Go-side constants in handlers_system.go and satisfy the
  // vendor rules (ioBytes+demuxBytes < maxBytes, maxPacketBytes < demuxBytes;
  // mseBytes is derived by the vendor as maxBytes-ioBytes-demuxBytes).
  const DEFAULT_DUAL_CACHE_BUDGET = {
    maxBytes: 300000000,
    ioBytes: 12000000,
    demuxBytes: 48000000,
    maxPacketBytes: 16000000,
    maxForwardSeconds: 120,
  };
  // Resolve the server-delivered budget with per-field fallback so a partial
  // or missing payload never disables the strict-admission limits.
  function dualCacheBudget() {
    const b = playbackFeatures.dualCacheBudget;
    const num = (v, d) => (Number.isFinite(Number(v)) && Number(v) > 0 ? Number(v) : d);
    return {
      maxBytes: num(b?.maxBytes, DEFAULT_DUAL_CACHE_BUDGET.maxBytes),
      ioBytes: num(b?.ioBytes, DEFAULT_DUAL_CACHE_BUDGET.ioBytes),
      demuxBytes: num(b?.demuxBytes, DEFAULT_DUAL_CACHE_BUDGET.demuxBytes),
      maxPacketBytes: num(b?.maxPacketBytes, DEFAULT_DUAL_CACHE_BUDGET.maxPacketBytes),
      maxForwardSeconds: num(b?.maxForwardSeconds, DEFAULT_DUAL_CACHE_BUDGET.maxForwardSeconds),
    };
  }
  let featureRequest;
  let featureToken;
  function refreshPlaybackFeatures() {
    const token = storageGet('eio_token');
    if (featureToken !== token) {
      featureToken = token;
      Object.assign(playbackFeatures, { dualCache: false, dualCacheBudget: null, watchParty: false });
    }
    if (featureRequest?.token === token) return featureRequest.pending;
    const pending = readPlaybackFeatures(token);
    featureRequest = { token, pending };
    return pending;
  }

  async function readPlaybackFeatures(token) {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 4000);
    try {
      // Same auth/trace/401 handling as every other request; the timeout keeps a
      // slow endpoint from leaving the player on stale capability state.
      const data = await api('/System/PlaybackFeatures', { signal: controller.signal });
      if (!data || typeof data !== 'object' || featureRequest?.token !== token || storageGet('eio_token') !== token) return;
      playbackFeatures.dualCache = data?.dualCache === true;
      playbackFeatures.dualCacheBudget = data?.dualCacheBudget ?? null;
      playbackFeatures.watchParty = data?.watchParty === true;
    } catch (e) {
      // Baseline playback is the documented fallback when capabilities cannot be read.
    } finally {
      clearTimeout(timer);
      if (featureRequest?.token === token) featureRequest = null;
    }
  }
  // A startup resume can race a cold/transcoding engine and is not an
  // interactive drag. It gets its own bounded budget; this stays an internal
  // constant instead of a window/external setting.
  const STARTUP_SEEK_TIMEOUT_MS = 30000;

  /* ================= helpers ================= */

  // The server stamps every response with a locally generated fault number
  // (X-Eio-Trace-Id, 24 lowercase hex). Only the shared request-trace module may
  // turn that header into a displayable value; a missing module (stale cached
  // page) or an unsafe value simply means the error card has no number.
  function responseTraceId(res) {
    const trace = typeof window !== 'undefined' ? window.EIORequestTrace : null;
    if (!trace || typeof trace.extract !== 'function') return '';
    return trace.extract(res);
  }

  async function api(path, opts = {}) {
    const epoch = accountEpoch;
    const token = storageGet('eio_token');
    // Anonymous theme-site reads deliberately carry no token; every other
    // request authenticates with X-Emby-Token only. The web client sends no
    // client identity: on passthrough upstreams those headers would win the
    // identity resolution over the captured real-client identity.
    const { anonymous, prefetch, ...requestOptions } = opts;
    const headers = { 'Content-Type': 'application/json', ...(requestOptions.headers || {}) };
    if (token && !anonymous) headers['X-Emby-Token'] = token;
    const res = await fetch(`${API}${path}`, { ...requestOptions, headers });
    if (!res.ok) {
      const body = await res.text().catch(() => '');
      let detail = body || res.statusText;
      let hasMessage = false;
      // A parsed JSON error body travels with the thrown error so callers read
      // protocol fields (e.g. the C-5 catalog-browse-* `kind`) instead of
      // matching message text. Unparsable bodies leave it absent.
      let payload = null;
      try {
        const parsed = JSON.parse(body);
        if (parsed && typeof parsed === 'object') {
          payload = parsed;
          if (parsed.message) { detail = parsed.message; hasMessage = true; }
        }
      } catch (e) {}
      // A bare 403/502 (no upstream message) gets a clear local explanation so a
      // parental restriction is not shown as a generic network failure (plan §8.9).
      if (!hasMessage) {
        if (res.status === 403) detail = '内容受限，无法访问该内容';
        else if (res.status === 502) detail = '暂时无法确认内容，请稍后重试';
      }
      const error = new Error(`${res.status}: ${detail}`);
      error.status = res.status;
      if (payload) error.payload = payload;
      // The fault number travels with the thrown error so the player error card
      // can show and copy the exact request that failed.
      const traceId = responseTraceId(res);
      if (traceId) error.traceId = traceId;
      // Speculative next-episode reads have no UI or session side effects.
      // A 401 while browsing means the token is no longer accepted: end the
      // session once with an explicit reason instead of failing every page
      // with "加载失败：401" and retrying forever (W-3). A response for a token
      // that is no longer current (switched account/logged out in the
      // meantime) cannot end the newer session. The error is still thrown so
      // the caller's own state stays truthful; non-401 errors are untouched.
      if (epoch === accountEpoch && res.status === 401 && token && !anonymous && !prefetch && !path.startsWith(AUTHENTICATE_PATH)
          && storageGet('eio_token') === token
          && typeof notifySessionExpired === 'function') {
        try { notifySessionExpired(); } catch (e) { /* the login view still wins */ }
      }
      throw error;
    }
    // Partial-result markers travel both ways: object responses carry the body
    // field, array responses (Items/Latest) can only carry the header. Read the
    // header before consuming the body so a truncated latest rail is not shown
    // as a complete list (review 06/F-01).
    const headerIncomplete = res.headers.get('X-EIO-Results-Incomplete') === 'true';
    if (res.status === 204) {
      if (epoch === accountEpoch && !prefetch && headerIncomplete && typeof notifyPartialResults === 'function') notifyPartialResults();
      return null;
    }
    const data = await res.json();
    const bodyIncomplete = !!(data && typeof data === 'object' && data.EioIncompleteResults);
    // A partial merged candidate set is still usable; surface it lightly rather
    // than rendering the failure as an empty library (plan §8.9).
    if (epoch === accountEpoch && !prefetch && (bodyIncomplete || headerIncomplete) && typeof notifyPartialResults === 'function') {
      notifyPartialResults();
    }
    return data;
  }

  function fmtTicks(ticks) {
    if (!ticks) return '0:00';
    const s = Math.floor(ticks / 10000000);
    const m = Math.floor(s / 60);
    const h = Math.floor(m / 60);
    return h > 0
      ? `${h}:${String(m % 60).padStart(2, '0')}:${String(s % 60).padStart(2, '0')}`
      : `${m}:${String(s % 60).padStart(2, '0')}`;
  }

  // Strips any URL/credential-looking fragment from an error before it can be
  // shown in a Toast or error card.
  function safeError(error) {
    return String(error?.message || error || '')
      .replace(/https?:\/\/\S+/gi, '')
      .replace(/api_key=[^\s&]*/gi, '')
      .trim().slice(0, 160);
  }

  const app = createApp({
    setup() {
      /* ---- appearance (T1 controller, T4 transport) ---- */
      // The transport owns only the /web theme endpoints and the immutable
      // stylesheet link. It receives the app's existing token/identity access
      // and 401 hook instead of reading localStorage itself, and the T1
      // controller stays the only preference/generation authority.
      const themeTransport = typeof window !== 'undefined' && window.EIOThemeTransport
        && typeof window.EIOThemeTransport.create === 'function'
        ? window.EIOThemeTransport.create({
          request: (path, options) => api(path, options),
          getToken: () => storageGet('eio_token'),
          getUserId: () => storageGet('eio_user_id'),
          document,
          window,
          onUnauthorized: handleThemeUnauthorized,
        })
        : null;
      const themeDeps = themeTransport
        || (typeof window !== 'undefined' && window.EIOThemeDeps)
        || {};
      // The theme module reads window.localStorage through its own guarded
      // getter: a browser that denies site storage must leave setup working
      // with an in-memory appearance instead of throwing before mount.
      const theme = typeof window !== 'undefined' && window.EIOTheme
        && typeof window.EIOTheme.createController === 'function'
        ? window.EIOTheme.createController({
          window, document, deps: themeDeps,
        })
        : null;
      const appearance = theme && window.EIOAppearance
        && typeof window.EIOAppearance.createController === 'function'
        ? window.EIOAppearance.createController({ theme })
        : null;
      if (theme && themeTransport && typeof themeTransport.attach === 'function') {
        themeTransport.attach(theme, {
          onCssError() {
            toasts.push({ message: '自定义主题样式加载失败，已保留主题配色', kind: 'info' });
          },
        });
      }

      function refreshAppearanceRemote() {
        if (!appearance) return;
        // A short timeout keeps an unavailable theme endpoint from delaying the
        // page; a late response is discarded by the controller generation.
        Promise.resolve(appearance.refreshRemote({ timeoutMs: 3000 })).catch(() => {});
      }

      // The transport already proved this 401 belongs to the current token and
      // account, so a stale response from an old login cannot log out a newer
      // session. The existing logout path stays the only one that clears it.
      function handleThemeUnauthorized() {
        doLogout();
      }

      /* ---- auth ---- */
      const page = ref('login');
      const navPage = ref('home');
      const loginForm = ref({ user: '', pass: '' });
      const loginError = ref('');
      const loginLoading = ref(false);
      const loginShake = ref(false);
      const passwordVisible = ref(false);
      const currentUser = ref(null);
      const passWrap = ref(null);

      /* ---- router ---- */
      const routeMap = { '': 'login', home: 'home', resume: 'resume', favorites: 'favorites', library: 'library', item: 'item', search: 'search', play: 'player' };
      const currentRoute = ref('');
      const routeParam = ref('');

      function readHash() {
        const h = window.location.hash.replace(/^#\/?/, '');
        const [r, ...rest] = h.split('/');
        return { r, param: rest.join('/') };
      }

      // Assigning the fragment the address bar already holds fires no
      // hashchange event, and a fragment this module changed itself has
      // already applied its route. Both cases must neither wait for the
      // router nor run it twice, otherwise a login that lands on #/home while
      // the URL already reads #/home stays on the login form forever (W-1).
      let selfAppliedHash = null;
      function setHash(target) {
        if (window.location.hash === target) return false;
        selfAppliedHash = target;
        window.location.hash = target;
        return true;
      }
      function onHashChange() {
        if (selfAppliedHash !== null && window.location.hash === selfAppliedHash) {
          selfAppliedHash = null;
          return;
        }
        selfAppliedHash = null;
        const update = () => syncFromHash();
        if (window.EIONav) window.EIONav.withTransition(update); else update();
      }

      /* ---- navigation ---- */
      const pages = [
        { id: 'home', label: '首页', icon: 'home' },
        { id: 'resume', label: '继续观看', icon: 'history' },
        { id: 'favorites', label: '收藏', icon: 'heart' },
        { id: 'search', label: '搜索', icon: 'search' },
      ];
      // Desktop sidebar shows home/favorites/search only; "继续观看 · 全部" is a
      // home affordance that still routes to the original #/resume page.
      const sidebarPages = computed(() => pages.filter(p => p.id !== 'resume'));
      const mobileMenu = ref(false);
      function navigateTo(id) { window.location.hash = '#/' + id; }
      function openItem(id) { window.location.hash = '#/item/' + id; }
      function openLibrary(id) { window.location.hash = '#/library/' + id; }

      function libraryIcon(lib) {
        const t = (lib?.CollectionType || '').toLowerCase();
        const map = {
          movies: 'film', tvshows: 'tv', music: 'music', musicvideos: 'clapperboard',
          books: 'book-open', audiobooks: 'headphones', comics: 'book', homevideos: 'video',
          photos: 'image', playlists: 'list-music', boxsets: 'folder', livetv: 'radio', channels: 'radio-tower',
        };
        return map[t] || 'library';
      }

      /* ---- toast ---- */
      const toasts = reactive(EIOUI.createToasts());
      // Surface a single lightweight notice when a list response is partial
      // (plan §8.9); debounce so rapid page loads do not stack toasts.
      let partialNoticeShownAt = 0;
      notifyPartialResults = () => {
        const now = Date.now();
        if (now - partialNoticeShownAt < 15000) return;
        partialNoticeShownAt = now;
        toasts.push({ message: '部分结果：部分服务器响应较慢，列表可能不完整', kind: 'info' });
      };

      /* ---- auth flows ---- */
      function togglePassword() { passwordVisible.value = !passwordVisible.value; }

      async function doLogin() {
        if (!loginForm.value.user || !loginForm.value.pass) return;
        if (loginLoading.value) return;
        const epoch = accountEpoch;
        loginLoading.value = true; loginError.value = '';
        try {
          // The marker tells the server this login comes from the web player, so
          // admin credentials are refused with 403 here instead of issuing an
          // admin token the client would then have to throw away.
          const res = await api('/Users/AuthenticateByName', {
            method: 'POST',
            headers: { 'X-EIO-Web-Client': '1' },
            body: JSON.stringify({ Username: loginForm.value.user, Pw: loginForm.value.pass }),
          });
          if (epoch !== accountEpoch) return;
          if (res.User?.Policy?.IsAdministrator) {
            loginError.value = '管理员账号请使用 /admin 管理面板登录。';
            loginLoading.value = false; return;
          }
          if (accountId && accountId !== res.User.Id) leavePagesToLogin();
          accountId = res.User.Id;
          storageSet('eio_token', res.AccessToken);
          storageSet('eio_user_id', res.User.Id);
          if (appearance) appearance.enterSession(res.User.Id);
          refreshAppearanceRemote();
          currentUser.value = res.User;
          recentSearches.read();
          // Enter the home page through explicit page state: the fragment may
          // already be #/home (a reloaded home page whose startup check hit a
          // 502/network failure) and assigning it again fires no hashchange
          // event, which used to leave the login form on screen forever (W-1).
          enterHomeAfterLogin();
          if (watchRoom) {
            watchRoom.refreshEnabled();
            // An invite opened before login joins right after a successful login.
            watchRoom.joinPending();
          }
        } catch (e) {
          if (epoch !== accountEpoch) return;
          loginError.value = '登录失败：' + safeError(e);
          loginShake.value = true;
          setTimeout(() => { loginShake.value = false; }, 400);
        }
        loginLoading.value = false;
      }

      // The login result is applied directly to the page refs; the fragment is
      // kept in sync for reload/share but is never the trigger for rendering.
      function enterHomeAfterLogin() {
        currentRoute.value = 'home'; routeParam.value = '';
        page.value = 'app'; navPage.value = 'home';
        setHash('#/home');
        loadHome();
        refreshIcons();
      }

      // A 401 during browsing: clear the local session, return to the login
      // form with an explicit reason, and leave the fragment on the login
      // route so the next login is a real transition. The failing request was
      // already rejected to its caller (W-3).
      function handleSessionExpired() {
        leavePagesToLogin();
        if (appearance) appearance.leaveSession();
        storageRemove('eio_token'); storageRemove('eio_user_id');
        loginError.value = '登录状态已失效，请重新登录。';
        setHash('#/');
      }
      notifySessionExpired = handleSessionExpired;

      async function doLogout() {
        // Clear the local session synchronously so the UI and the storage never
        // keep a live token while the server round-trip is pending; the explicit
        // revocation below carries the token it captured before clearing.
        const token = storageGet('eio_token');
        leavePagesToLogin('logout');
        // Drop back to the anonymous appearance before clearing the token so a
        // later logout cannot expose the previous account's cached choice.
        if (appearance) appearance.leaveSession();
        storageRemove('eio_token'); storageRemove('eio_user_id');
        window.location.hash = '#/';
        // Revoke the server-side session too. A logout that only cleared
        // localStorage left the bearer token valid until it was explicitly
        // revoked (review 安全-2). A failure/timeout is reported; the local
        // session is already gone either way.
        let logoutWarning = '';
        if (token) {
          const controller = new AbortController();
          const timer = setTimeout(() => controller.abort(), 5000);
          try {
            await api('/Sessions/Logout', {
              method: 'POST', signal: controller.signal,
              headers: { 'X-Emby-Token': token },
            });
          } catch (e) {
            logoutWarning = '本地已退出，但服务器会话注销未确认；如为共享设备，请稍后重启服务或从管理面板撤销。';
          } finally {
            clearTimeout(timer);
          }
        }
        if (logoutWarning) alert(logoutWarning);
        location.reload();
      }

      function focusPass() { passWrap.value?.querySelector('input')?.focus(); }

      /* ---- home ---- */
      const libraries = ref([]);
      const libServerFilter = ref('');
      const libExpanded = ref(false);
      function libraryServerName(lib) {
        if (lib && lib.ServerName) return String(lib.ServerName).trim();
        const m = String(lib?.Name || '').match(/[（(]([^()（）]+)[)）]\s*$/);
        return m ? m[1].trim() : '';
      }
      function libraryDisplayName(lib) {
        const name = String(lib?.Name || '');
        if (!libServerFilter.value) return name;
        return name.replace(/\s*[（(][^()（）]+[)）]\s*$/, '').trim() || name;
      }
      const libraryServers = computed(() => {
        const seen = new Set();
        const list = [];
        for (const lib of libraries.value) {
          const s = libraryServerName(lib);
          if (s && !seen.has(s)) { seen.add(s); list.push(s); }
        }
        return list;
      });
      const filteredLibraries = computed(() => {
        if (!libServerFilter.value) return libraries.value;
        return libraries.value.filter(l => libraryServerName(l) === libServerFilter.value);
      });
      const latestSections = ref([]);
      const home = reactive(EIOPages.createHome({
        api, query,
        getUserId: () => storageGet('eio_user_id'),
        isActive: () => navPage.value === 'home' && page.value === 'app',
        libraries, latestSections,
      }));

      const hero = reactive(EIOUI.createHero({
        getItems: () => latestSections.value.flatMap(sec => sec.items),
        isActive: () => navPage.value === 'home' && page.value === 'app',
        onChange: () => refreshIcons(),
      }));

      function loadHome() {
        const pending = home.load();
        Promise.resolve(pending).finally(() => { if (navPage.value === 'home') hero.reset(); });
        return pending;
      }

      /* ---- collection (resume / favorites) ---- */
      const collection = EIOPages.createCollection({ api, allItems, storageGet, isPartialResults, safeError, refreshIcons });
      const { collectionItems, collectionLoading, collectionError, collectionNotice, loadCollection } = collection;

      /* ---- library ---- */
      const libraryScrolled = ref(false);
      const libraryView = reactive(EIOUI.createLibraryView());
      const library = EIOLibrary.create({
        api, query, nextTick,
        formatError: safeError,
        getUserId: () => storageGet('eio_user_id'),
        isActive: () => navPage.value === 'library',
        libraries, view: libraryView, refreshIcons,
      });
      const latestErrors = computed(() => libraries.value
        .filter(lib => home.latestError[lib.Id])
        .map(lib => ({ lib, message: home.latestError[lib.Id] })));
      function loadLibraryPage(id) { navPage.value = 'library'; return library.load(id); }

      /* ---- item detail ---- */
      const itemDetail = ref(null);
      const itemDetailLoading = ref(false);
      const seriesSeasons = ref([]);
      const seasonEpisodes = ref({});
      const seriesLoading = ref(false);
      const seriesError = ref('');
      const seasonLoading = ref({});
      const currentMediaSourceId = ref(null);
      const detailAudioIndex = ref(-1);
      const detailSubtitleIndex = ref(-1);
      const itemError = ref('');
      const seasonErrors = ref({});
      const favoriteBusyId = ref('');
      let itemRequest = null;
      const detailView = reactive(EIOUI.createDetailView());

      const DETAIL_FIELDS = 'MediaSources,ProviderIds,Overview,Genres,GenreItems,ProductionYear,RunTimeTicks,OfficialRating,CommunityRating,BackdropImageTags,SeriesId,SeasonId,UserData,OriginalTitle,SeriesName,IndexNumber,ParentIndexNumber,Chapters';

      async function loadItem(id, waitAll = false) {
        itemRequest?.abort();
        const request = itemRequest = new AbortController();
        itemError.value = ''; seasonErrors.value = {}; seriesError.value = '';
        seriesSeasons.value = []; seasonEpisodes.value = {};
        seasonLoading.value = {}; seriesLoading.value = false;
        detailView.reset();
        navPage.value = 'item'; itemDetailLoading.value = true; itemDetail.value = null;
        try {
          const query = '?Fields=' + DETAIL_FIELDS + (waitAll ? '&EioWaitAllSources=1' : '');
          const detail = await api(`/Users/${storageGet('eio_user_id')}/Items/${id}${query}`, { signal: request.signal });
          if (itemRequest !== request || request.signal.aborted) return;
          itemDetail.value = detail;
          chooseDetailSource(detail.MediaSources?.[0]?.Id || null);
          itemDetailLoading.value = false; // hero shows before seasons finish
          refreshIcons();
          if (detail.Type === 'Series') await loadSeriesSeasons(detail, request);
        } catch (e) {
          if (e.name !== 'AbortError' && itemRequest === request) itemError.value = '加载失败：' + safeError(e);
        } finally {
          if (itemRequest === request) itemDetailLoading.value = false;
        }
      }

      async function loadSeriesSeasons(detail, request) {
        if (seriesLoading.value || !request || request.signal.aborted) return;
        seriesLoading.value = true; seriesError.value = '';
        const uid = storageGet('eio_user_id');
        try {
          let seasons;
          try {
            seasons = await allItems(api, `/Shows/${detail.Id}/Seasons`, { UserId: uid }, { signal: request.signal });
          } catch (e) {
            if (!isPartialResults(e)) throw e;
            seasons = e.items.slice();
            if (itemRequest === request) seriesError.value = '季列表可能不完整，可重试补全';
          }
          if (itemRequest !== request || request.signal.aborted) return;
          seriesSeasons.value = seasons;
          const selected = seasons.find(season => season.Id === detailView.selectedSeasonId) || seasons[0];
          if (selected) await selectSeason(selected.Id);
          else detailView.setSeason('');
        } catch (e) {
          if (e.name === 'AbortError') return;
          if (itemRequest === request) seriesError.value = '季列表加载失败，请重试';
        } finally {
          if (itemRequest === request) seriesLoading.value = false;
        }
        if (itemRequest === request) refreshIcons();
      }

      async function loadSeasonEpisodes(seasonId, retry = false) {
        const request = itemRequest;
        if (!itemDetail.value || !request || request.signal.aborted || seasonLoading.value[seasonId]) return;
        if (!retry && seasonEpisodes.value[seasonId]) return;
        const seriesId = itemDetail.value.Id;
        const uid = storageGet('eio_user_id');
        seasonLoading.value = { ...seasonLoading.value, [seasonId]: true };
        const cleared = { ...seasonErrors.value }; delete cleared[seasonId]; seasonErrors.value = cleared;
        try {
          let episodes;
          try {
            episodes = await allItems(api, `/Shows/${seriesId}/Episodes`, {
              UserId: uid, SeasonId: seasonId,
              Fields: 'PrimaryImageAspectRatio,RunTimeTicks,SeriesId,SeasonId,UserData',
            }, { signal: request.signal });
          } catch (e) {
            if (!isPartialResults(e)) throw e;
            episodes = e.items.slice();
            // Episodes stay clickable; the notice makes clear the season is
            // not the complete, exact episode list.
            if (itemRequest === request) {
              seasonErrors.value = { ...seasonErrors.value, [seasonId]: '本季剧集可能不完整，可重试补全' };
            }
          }
          if (itemRequest !== request || request.signal.aborted) return;
          seasonEpisodes.value = { ...seasonEpisodes.value, [seasonId]: episodes.sort(episodeOrder) };
        } catch (e) {
          if (e.name === 'AbortError') return;
          if (itemRequest === request) seasonErrors.value = { ...seasonErrors.value, [seasonId]: '本季加载失败，请重试' };
        } finally {
          if (itemRequest === request && !request.signal.aborted) {
            seasonLoading.value = { ...seasonLoading.value, [seasonId]: false };
          }
        }
      }

      function selectSeason(seasonId) {
        detailView.setSeason(seasonId);
        return loadSeasonEpisodes(seasonId);
      }

      function retrySeason(seasonId) { return loadSeasonEpisodes(seasonId, true); }

      function retrySeries() {
        if (!itemDetail.value) return Promise.resolve();
        return loadSeriesSeasons(itemDetail.value, itemRequest);
      }

      function chooseDetailSource(id) {
        currentMediaSourceId.value = id;
        const source = itemDetail.value?.MediaSources?.find(s => s.Id === id);
        detailAudioIndex.value = defaultAudio(source);
        detailSubtitleIndex.value = defaultSubtitle(source);
      }

      function retryItem() { return loadItem(routeParam.value, itemDetail.value?.EioIncompleteSources === true); }

      function playDetail(sourceId = currentMediaSourceId.value) {
        if (sourceId !== currentMediaSourceId.value) chooseDetailSource(sourceId);
        return playItem(itemDetail.value, sourceId, { audioIndex: detailAudioIndex.value, subtitleIndex: detailSubtitleIndex.value });
      }

      const isFavorite = computed(() => !!itemDetail.value?.UserData?.IsFavorite);
      const itemDetailIs4K = computed(() => { const s = currentVideoStream.value; return s && s.Width >= 3800; });
      const itemDetailIsHDR = computed(() => { const s = currentVideoStream.value; return s && (s.VideoRange === 'HDR10' || s.VideoRange === 'HLG'); });
      const itemDetailIsDV = computed(() => { const s = currentVideoStream.value; return s && s.VideoRange === 'DOVI'; });
      const itemDetailOfficialRating = computed(() => itemDetail.value?.OfficialRating);
      const runtimeMin = computed(() => itemDetail.value?.RunTimeTicks ? Math.round(itemDetail.value.RunTimeTicks / 600000000) : null);
      const runtimeMin_ = (it) => it?.RunTimeTicks ? Math.round(it.RunTimeTicks / 600000000) : null;
      function epProgress(ep) {
        const duration = ep?.RunTimeTicks || 0;
        if (!duration) return 0;
        const ratio = Math.max(0, Math.min(1, (ep.UserData?.PlaybackPositionTicks || 0) / duration));
        return ep.UserData?.Played || ratio <= 0 || ratio >= 0.95 ? 0 : ratio;
      }

      const currentSource = computed(() => {
        const d = itemDetail.value;
        if (!d?.MediaSources?.length) return null;
        return (currentMediaSourceId.value && d.MediaSources.find(m => m.Id === currentMediaSourceId.value)) || d.MediaSources[0];
      });
      const currentVideoStream = computed(() => currentSource.value?.MediaStreams?.find(s => s.Type === 'Video'));
      const currentMediaStreams = computed(() => currentSource.value?.MediaStreams || []);
      const videoStreams = computed(() => currentMediaStreams.value.filter(s => s.Type === 'Video'));
      const subtitleStreams = computed(() => currentMediaStreams.value.filter(s => s.Type === 'Subtitle'));
      const audioStreams = computed(() => currentMediaStreams.value.filter(s => s.Type === 'Audio'));

      const genreList = computed(() => {
        const d = itemDetail.value;
        if (!d) return [];
        if (Array.isArray(d.Genres) && d.Genres.length) return d.Genres;
        return (d.GenreItems || []).map(g => g.Name);
      });

      const detailResumeSeconds = computed(() => {
        const d = itemDetail.value;
        if (!d || d.Type === 'Series') return 0;
        return Math.floor((d.UserData?.PlaybackPositionTicks || 0) / 10000000);
      });
      const playButtonLabel = computed(() => {
        if (itemDetail.value?.Type === 'Series') return '播放下一集';
        return detailResumeSeconds.value > 0 ? '从 ' + fmtTicks(detailResumeSeconds.value * 10000000) + ' 继续' : '播放';
      });

      function mediaSourceTags(src) {
        const tags = [];
        if (src.Container) tags.push(src.Container.toUpperCase());
        const v = src.MediaStreams?.find(s => s.Type === 'Video');
        if (v) { if (v.Codec) tags.push(v.Codec); if (v.VideoRange === 'HDR10') tags.push('HDR10'); if (v.VideoRange === 'DOVI') tags.push('DV'); }
        const a = src.MediaStreams?.find(s => s.Type === 'Audio');
        if (a) { if (a.Codec) tags.push(a.Codec); if (isAtmos(a)) tags.push('Atmos'); }
        return tags;
      }
      function sourceRate(src) {
        const video = src?.MediaStreams?.find(s => s.Type === 'Video');
        const bitrate = src?.Bitrate || video?.BitRate;
        return bitrate ? (bitrate / 1e6).toFixed(1) + ' Mbps' : '';
      }
      // Only explicit object-audio metadata/name evidence counts as Atmos.
      function isAtmos(stream) {
        const haystack = `${stream?.Profile || ''} ${stream?.DisplayTitle || ''} ${stream?.Title || ''}`.toLowerCase();
        return haystack.includes('atmos');
      }
      function audioTrackLabel(stream) {
        const parts = [stream.DisplayTitle || stream.Language || stream.Codec || '未知'];
        const layout = stream.ChannelLayout || (stream.Channels ? stream.Channels + 'ch' : '');
        // Emby display titles usually already carry the layout ("… 7.1").
        if (layout && !String(parts[0]).toLowerCase().includes(String(layout).toLowerCase())) parts.push(layout);
        return parts.filter(Boolean).join(' · ');
      }

      async function toggleFavorite(item, remove) {
        const id = item?.Id;
        if (!id || favoriteBusyId.value === id) return;
        const epoch = accountEpoch;
        favoriteBusyId.value = id;
        const previous = item.UserData?.IsFavorite;
        try {
          if (remove) await api(`/Users/${storageGet('eio_user_id')}/FavoriteItems/${id}`, { method: 'DELETE' });
          else await api(`/Users/${storageGet('eio_user_id')}/FavoriteItems/${id}`, { method: 'POST' });
          if (epoch !== accountEpoch) return;
          item.UserData = { ...(item.UserData || {}), IsFavorite: !remove };
          toasts.push(remove ? '已取消收藏' : '已加入收藏');
          if (navPage.value === 'favorites' && remove) loadCollection('favorites');
        } catch (e) {
          if (epoch !== accountEpoch && !(e.status === 401 && !accountId)) return;
          if (item.UserData) item.UserData.IsFavorite = previous;
          toasts.push({ message: '收藏操作失败：' + safeError(e), kind: 'error' });
        } finally {
          if (epoch === accountEpoch) { favoriteBusyId.value = ''; refreshIcons(); }
        }
      }

      /* ---- search ---- */
      const searchQuery = ref('');
      const searchResults = ref([]);
      const searchLoading = ref(false);
      const search = reactive(EIOPages.createSearch({
        api, query, formatError: safeError,
        getUserId: () => storageGet('eio_user_id'),
        isActive: () => navPage.value === 'search' && page.value === 'app' && searchQuery.value.trim().length > 0,
        searchQuery, searchResults, searchLoading,
      }));
      const recentSearches = reactive(EIOUI.createRecentSearches({ getUserId: () => storageGet('eio_user_id') }));

      function onSearchInput() { search.schedule(); }
      function submitSearch() { if (searchQuery.value.trim()) recentSearches.add(searchQuery.value); search.schedule(); }
      function useRecent(term) { searchQuery.value = term; search.schedule(); }
      function removeRecent(term) { recentSearches.remove(term); }
      function recordRecent() { if (searchQuery.value.trim()) recentSearches.add(searchQuery.value); }

      /* ---- images ---- */
      function imageUrl(item, width) {
        if (!item) return '';
        const tag = item.ImageTags?.Primary || item.PrimaryImageTag;
        if (!tag) return '';
        return `/Items/${encodeURIComponent(item.Id)}/Images/Primary?tag=${encodeURIComponent(tag)}&maxWidth=${encodeURIComponent(width)}&quality=85&api_key=${imageApiKey.value}`;
      }
      function wideImageUrl(item) { return item ? window.EIOArtwork.landscapeUrl(item, imageApiKey.value) : ''; }
      function backdropUrl(item) {
        const tag = item?.BackdropImageTags?.[0];
        if (!item || !tag) return '';
        return `/Items/${encodeURIComponent(item.Id)}/Images/Backdrop/0?tag=${encodeURIComponent(tag)}&maxWidth=1920&quality=85&api_key=${imageApiKey.value}`;
      }
      // Hero background requires a real backdrop tag; otherwise CSS gradient.
      function heroImageUrl(item) { return item?.BackdropImageTags?.length ? backdropUrl(item) : ''; }
      const logoErrors = reactive({});
      function logoFor(item) {
        if (!item || appearance?.state.titleStyle === 'text' || logoErrors[item.Id]) return '';
        return window.EIOArtwork.logoUrl(item, imageApiKey.value);
      }
      function logoFailed(id) { logoErrors[id] = true; }
      function setAmbient(img, selector) {
        const host = img.closest(selector);
        const color = window.EIOArtwork.ambientFromImage(img);
        if (color) host.style.setProperty('--ambient', color);
        else host.style.removeProperty('--ambient');
      }
      function onHeroImageLoad(event) { setAmbient(event.target, '.eio-hero'); }
      function onBackdropLoad(event) { setAmbient(event.target, '.eio-detail-hero'); }

      /* ---- player ---- */
      // Subtitle options (timeline offset, text style, local import) are page
      // state: the style is a browser preference and the session binds the
      // controller to each engine it creates, so a version switch keeps it.
      const subtitleSettings = window.EIOPlayerSubtitleOptions.create({
        reactive,
        storage: { get: storageGet, set: storageSet },
      });
      // The /play lifecycle lives in public/web/playback-session.js. Its
      // factory is pure: the Vue reactive factories, the api helpers, the page
      // refs, the data/orchestrator helpers, the playback feature flags and the
      // toast sink are injected here, and the returned identifiers are
      // destructured back into the names the template and the lifecycle hooks
      // already use.
      const {
        playerContainer, playerUI, playerTelemetry, playerPlaybackInfo, playerAlive, playerMode, playItemId, playingItem,
        playSrc, playMediaSourceId, wasmPlaying, wasmTime, wasmDuration, wasmTimeHuman, wasmDurationHuman, playerExperience, playerChapters,
        wasmSubTrack, playerMessage, playVersions, playAudioIndex, episodeQueue, episodeQueueLoading,
        episodeQueuePartial, queueError, trackBusy, subtitleBusy, playerVolume, lastNonZeroVolume,
        seekPreview, previousEpisode, nextEpisode, audioTracks, subtitleTracks, versionOptions,
        audioOptions, subtitleOptions, playerLoadingText, seekTitle, seekPercent, rateUI,
        playItem, startPlayerFromRoute, stopPlayer, resetPlayback, exitPlayer, retryPlayback, selectErrorSource,
        retryEpisodeQueue, toggleEpisodeMenu, refreshPlaybackInfo, switchVersion, selectAudio, selectSubtitle, previewSeek, endScrub,
        cancelScrub, onWasmSeek, changeVolume, toggleMute, toggleFullscreen, wasmTogglePause,
        playAdjacent, selectPlaybackRate, roomTransportLocked, setWatchRoomControl,
        awaitPlaybackStart,
        playbackSnapshot, externalPlay, externalPause, externalSeek, onSessionEnd,
        pendingSelection,
      } = EIOPlaybackSession.create({
        ref, computed, reactive, nextTick,
        api, safeError, storageGet,
        allItems, episodeOrder, defaultAudio, audioTrackLabel, fmtTicks,
        isPartialResults, createPendingSelection, createEpisodeQueue,
        compatibleStream, createCleanupGate,
        page, navPage, toasts,
        playbackFeatures, refreshPlaybackFeatures, dualCacheBudget,
        openItem, refreshIcons, subtitleSettings,
        getArtwork: item => imageUrl(item, 256),
        DETAIL_FIELDS, STARTUP_SEEK_TIMEOUT_MS,
      });

      // Imported subtitles stay local: the file is read with File.text() and
      // passed to the same serialized selection path as a server track.
      async function importLocalSubtitle(event) {
        const input = event?.target;
        const file = input?.files?.[0];
        if (input) input.value = '';
        if (!file) return;
        try { await subtitleSettings.importLocal(file); }
        catch (error) { toasts.push({ message: '本地字幕导入失败：' + safeError(error), kind: 'error' }); }
      }
      function closeSubtitles() {
        if (subtitleSettings.view.localName) subtitleSettings.removeLocal();
        else selectSubtitle(-1);
      }

      /* ---- watch party (execution ticket I: 一起看 MVP) ---- */
      // The room controller owns transport/clock/state (watch-room.js); the UI
      // module owns the Vue-facing view. The playback session contributes only
      // its four narrow seams through this adapter, so ordinary playback code
      // and behavior stay untouched.
      const watchRoom = (window.EIOWatchRoomUI && typeof window.EIOWatchRoomUI.create === 'function')
        ? window.EIOWatchRoomUI.create({
          api, ref, reactive, computed,
          playback: {
            playItem, stopPlayer, exitPlayer,
            playbackSnapshot, externalPlay, externalPause, externalSeek, onSessionEnd,
            // I1/I2 seams: the waitable route startup result and the local
            // transport lock the room controller owns.
            awaitPlaybackStart, setWatchRoomControl,
          },
          getToken: () => storageGet('eio_token'),
          features: () => playbackFeatures,
          onInvalidInvite(message) {
            if (storageGet('eio_token')) toasts.push({ message, kind: 'error' });
            else loginError.value = message;
          },
          toasts,
          location: window.location,
          history: window.history,
        })
        : null;
      // Consume the invite fragment before the router sees it: a reload never
      // falls back to the login page because of an invite fragment.
      const inviteOpened = watchRoom && watchRoom.consumeInviteFragment();

      /* ---- external playback handoff (plan §A2) ---- */
      // A1 issues short-lived tickets; the new module owns request/validation/
      // copy state. Opening the panel or launching an external player has no
      // playback meaning.
      const handoff = (typeof window !== 'undefined' && window.EIOPlaybackHandoff
        && typeof window.EIOPlaybackHandoff.create === 'function')
        ? window.EIOPlaybackHandoff.create({
          api, ref, location: window.location,
          getAccountKey: () => storageGet('eio_user_id') || '',
        })
        : null;
      // playerUI is reactive() in a browser, plain ref objects in the VM harness.
      function playerUIValue(key) {
        const value = playerUI[key];
        return value && typeof value === 'object' && 'value' in value ? value.value : value;
      }
      // A series container owns no media source: only an explicit movie or
      // episode object may issue a ticket; otherwise guide the user to pick one.
      function handoffDetailContext() {
        const detail = itemDetail.value;
        if (!detail || !detail.Id) return { panel: 'detail', itemId: '', guidance: '当前没有可用的播放内容' };
        if (detail.Type === 'Series') return { panel: 'detail', itemId: '', guidance: '请先在剧集列表中选择要播放的具体集，再使用外部播放器' };
        const sources = Array.isArray(detail.MediaSources) ? detail.MediaSources : [];
        if (!sources.length) return { panel: 'detail', itemId: '', guidance: '当前条目没有可用的视频版本' };
        const selected = currentMediaSourceId.value;
        const mediaSourceId = selected && sources.some(s => s.Id === selected) ? selected : (sources[0].Id || null);
        return { panel: 'detail', itemId: detail.Id, mediaSourceId };
      }
      // The player entry follows the version on screen (never a previous
      // generation's id); a failed playback reuses the error retry context.
      function handoffPlayerContext() {
        if (playerUIValue('status') === 'error') {
          const retry = playerUIValue('error')?.retryContext;
          if (retry?.item?.Id) return { panel: 'player', itemId: retry.item.Id, mediaSourceId: retry.mediaSourceId || null };
        }
        const item = playingItem.value;
        if (!item || !item.Id) return { panel: 'player', itemId: '', guidance: '当前没有正在播放的内容' };
        const sources = Array.isArray(item.MediaSources) ? item.MediaSources : [];
        const selected = playMediaSourceId.value;
        return { panel: 'player', itemId: item.Id, mediaSourceId: selected && sources.some(s => s.Id === selected) ? selected : null };
      }
      const detailHandoffPanel = ref(null);
      function openDetailHandoff() {
        if (!handoff) return;
        if (handoff.panel === 'detail') { closeHandoff(); return; }
        playerUI.closeMenu(); detailPicker.close(); closeWatchRoomForm();
        handoff.open(handoffDetailContext());
        nextTick(() => {
          anchorDetailActions();
          const panel = detailHandoffPanel.value;
          if (panel && typeof panel.focus === 'function') panel.focus();
        });
        refreshIcons();
      }
      function closeHandoff() {
        if (!handoff) return;
        handoff.close();
        if (playerUIValue('openMenu') === 'handoff') playerUI.closeMenu();
        refreshIcons();
      }
      function openPlayerHandoff() {
        if (!handoff) return;
        if (playerUIValue('openMenu') === 'handoff') { closeHandoff(); return; }
        // The shared menu slot gives mutual exclusion, Esc/blank-click and controlsVisible.
        playerUI.toggleMenu('handoff');
        handoff.open(handoffPlayerContext());
      }
      function refreshHandoff() { if (handoff) handoff.refresh(); }
      function copyHandoffLink() { if (handoff) handoff.copyLink(); }
      function openHandoffWith(schemeId) { if (handoff) handoff.openWith(schemeId); }
      // Revoking is bound to the link the controller currently shows; the
      // controller's own generation guard drops a late revoke response after a
      // source switch, a panel close or a new ticket.
      function revokeHandoff() { return handoff ? handoff.revoke() : Promise.resolve('unavailable'); }
      // A context change while the panel is open reissues the ticket; the
      // controller's generation guard discards the old context's late response.
      watch([() => itemDetail.value?.Id, currentMediaSourceId], () => {
        if (handoff && handoff.panel === 'detail') handoff.open(handoffDetailContext());
      });
      watch([() => playingItem.value?.Id, playMediaSourceId], () => {
        if (handoff && handoff.panel === 'player' && playerUIValue('openMenu') === 'handoff') {
          handoff.open(handoffPlayerContext());
        }
      });
      watch(() => playerUIValue('openMenu'), (open) => {
        if (handoff && handoff.panel === 'player' && open !== 'handoff') handoff.close(); });

      /* ---- detail selection picker + floating action layers ---- */
      // detail-tracks.js only presents the version/audio/subtitle choices; the
      // refs above stay the single source for playDetail() and the external
      // player context. At most one floating detail layer is open at a time.
      const watchRoomFormOpen = computed(() => !!watchRoom && (watchRoom.panel === 'create' || watchRoom.panel === 'join'));
      function closeWatchRoomForm() { if (watchRoomFormOpen.value) watchRoom.panel = null; }
      function closeDetailHandoff() { if (handoff && handoff.panel === 'detail') closeHandoff(); }
      const pickerApi = window.EIODetailTracks.createPicker({
        vue: { ref, computed, nextTick }, navigator: window.navigator,
        getSource: () => currentSource.value, getSources: () => itemDetail.value?.MediaSources || [],
        getSourceId: () => currentMediaSourceId.value, getAudioIndex: () => detailAudioIndex.value,
        getSubtitleIndex: () => detailSubtitleIndex.value, chooseSource: chooseDetailSource,
        setAudioIndex: (index) => { detailAudioIndex.value = index; },
        setSubtitleIndex: (index) => { detailSubtitleIndex.value = index; },
        mediaSourceTags, sourceRate, isAtmos, audioTrackLabel,
        onOpen: () => { closeDetailHandoff(); closeWatchRoomForm(); },
      });
      const detailPicker = reactive(pickerApi);
      const detailActionsRow = ref(null);
      const detailActionStyle = ref({});
      const detailLayerOpen = computed(() => !!detailPicker.kind || (!!handoff && handoff.panel === 'detail') || watchRoomFormOpen.value);
      function anchorDetailActions() {
        detailActionStyle.value = window.EIODetailTracks.anchorStyle(detailActionsRow.value, 440);
      }
      function closeDetailLayers() { detailPicker.close(); closeDetailHandoff(); closeWatchRoomForm(); }
      // An active room keeps its inline status strip; the button only opens
      // the create form when no room exists.
      function toggleDetailWatchRoom() {
        if (!watchRoom) return;
        if (watchRoomFormOpen.value) { watchRoom.panel = null; return; }
        detailPicker.close(); closeDetailHandoff();
        if (watchRoom.room.roomId) { watchRoom.panel = 'room'; return; }
        watchRoom.openCreate(itemDetail.value, currentMediaSourceId.value);
      }
      watch(() => (handoff && handoff.panel === 'detail') || watchRoomFormOpen.value, (open) => {
        if (open) { detailPicker.close(); nextTick(anchorDetailActions); }
      });
      watch(() => itemDetail.value?.Id, () => detailPicker.close());
      function repositionDetailLayers() { detailPicker.reposition(); if (detailLayerOpen.value) anchorDetailActions(); }

      /* ---- fault number (plan §F) ---- */
      // The player error card displays the server-side fault number of the
      // failed request as plain text and offers to copy it. The number is read
      // from the response header by request-trace.js and carried on the thrown
      // error; a native media error has no response, so the card simply omits
      // the row instead of inventing a number.
      const traceCopy = ref(''); // '' | 'copied' | 'unavailable'
      const playerTraceCopyLabel = computed(() => {
        if (traceCopy.value === 'copied') return '已复制';
        if (traceCopy.value === 'unavailable') return '请手动选择复制';
        return '复制编号';
      });
      function copyPlayerTraceId() {
        const traceId = playerUIValue('error')?.traceId;
        if (!traceId) return Promise.resolve('idle');
        let clipboard = null;
        try {
          clipboard = typeof navigator !== 'undefined' && navigator ? navigator.clipboard : null;
        } catch (e) { clipboard = null; }
        // An insecure origin has no clipboard API: the number stays selectable
        // in the card and the label says to copy it manually.
        if (!clipboard || typeof clipboard.writeText !== 'function') {
          traceCopy.value = 'unavailable';
          return Promise.resolve('unavailable');
        }
        try {
          return Promise.resolve(clipboard.writeText(traceId)).then(() => {
            traceCopy.value = 'copied';
            return 'copied';
          }, () => {
            traceCopy.value = 'unavailable';
            return 'unavailable';
          });
        } catch (e) {
          traceCopy.value = 'unavailable';
          return Promise.resolve('unavailable');
        }
      }
      // A new failure (or a retry that clears the card) must not keep a stale
      // "copied" label from the previous generation.
      watch(() => playerUIValue('error')?.traceId, () => { traceCopy.value = ''; });

      /* ---- playback information panel (plan C2) ---- */
      // The panel renders the normalized view model the session already samples
      // for the current engine generation; it owns no request, timer or engine
      // read, and the shared player menu slot gives it the same Esc/blank-click
      // closing, controlsVisible inheritance and mutual exclusion as the other
      // player menus. It needs no reset of its own: a stopped or replaced
      // player calls playerPlaybackInfo.reset() in the session.
      function togglePlaybackInfo() {
        playerUI.toggleMenu('playback-info');
        if (playerUI.isMenuOpen('playback-info')) refreshPlaybackInfo();
        refreshIcons();
      }
      function closePlaybackInfo() {
        if (playerUIValue('openMenu') === 'playback-info') playerUI.closeMenu();
        refreshIcons();
      }

      /* ---- lifecycle ---- */
      // lucide only converts <i data-lucide> elements that exist when
      // createIcons() runs. refreshIcons re-runs after each DOM update and must
      // stay explicit — never a MutationObserver (that build loops forever).
      function refreshIcons() {
        nextTick(() => { try { lucide.createIcons(); } catch (e) {} });
      }
      // The drawer is a v-if subtree created after mount, so its icons need a
      // refresh once it exists; the topbar button itself is already converted.
      watch(mobileMenu, open => { if (open) refreshIcons(); });
      // The library chips render as soon as Views commits; converting their
      // icons must not wait for the Latest/Resume requests that follow it.
      watch([libServerFilter, libExpanded, filteredLibraries, () => home.viewsLoading], () => {
        try { lucide.createIcons(); } catch (e) {}
      }, { flush: 'post' });

      let accountId = storageGet('eio_user_id');
      function leavePagesToLogin(reason = 'route-leave', localOnly = false) {
        accountEpoch++;
        accountId = null;
        featureRequest = featureToken = null;
        Object.assign(playbackFeatures, { dualCache: false, dualCacheBudget: null, watchParty: false });
        window.EIONav?.closePosterMenu();
        window.EIONav?.markPosterSource(null);
        loginForm.value = { user: '', pass: '' };
        passwordVisible.value = false;
        page.value = 'login';
        currentUser.value = null;
        loginLoading.value = false;
        watchRoom?.onSessionEnded(localOnly);
        closeDetailLayers();
        handoff?.close();
        toasts.clear();
        home.reset(); hero.reset(); search.reset();
        recentSearches.forget();
        libServerFilter.value = ''; libExpanded.value = false;
        library.reset(); libraryScrolled.value = false;
        collection.reset();
        itemRequest?.abort(); itemRequest = null;
        itemDetail.value = null; itemDetailLoading.value = false;
        itemError.value = ''; favoriteBusyId.value = '';
        seriesSeasons.value = []; seasonEpisodes.value = {};
        seriesLoading.value = false; seriesError.value = '';
        seasonLoading.value = {}; seasonErrors.value = {};
        currentMediaSourceId.value = null;
        detailAudioIndex.value = detailSubtitleIndex.value = -1;
        detailView.reset();
        resetPlayback(reason);
      }

      function onAccountStorage(event) {
        syncImageToken(event);
        if (accountId && (!storageGet('eio_token') || accountId !== storageGet('eio_user_id'))) {
          // Shared storage may already contain the next account's credentials.
          leavePagesToLogin('route-leave', true);
          appearance?.leaveSession();
          setHash('#/');
        }
      }

      function syncFromHash() {
        const { r, param } = readHash();
        currentRoute.value = r; routeParam.value = param;
        // Any hash-driven page switch drops a ticket URL from the panel.
        if (handoff) handoff.close();
        if (r === '' || r === 'login') { leavePagesToLogin(); return; }
        if (!storageGet('eio_token')) { leavePagesToLogin(); return; }
        accountId = storageGet('eio_user_id');
        const target = routeMap[r];
        if (!target) return;
        if (target !== 'home') home.cancel();
        if (target !== 'search') search.cancel();
        if (target !== 'library') library.cancel();
        if (target !== 'item') itemRequest?.abort();
        if (target !== 'resume' && target !== 'favorites') collection.cancel();
        if (navPage.value === 'player' && target !== 'player') {
          stopPlayer('route-leave'); playerUI.reset(); playerUI.detach(); pendingSelection.clear();
        }
        page.value = 'app';
        navPage.value = target;
        refreshIcons();
        if (r === 'home') loadHome();
        else if (r === 'resume' || r === 'favorites') loadCollection(r);
        else if (r === 'library') loadLibraryPage(param);
        else if (r === 'item') loadItem(param);
        else if (r === 'search') search.schedule();
        else if (r === 'play') startPlayerFromRoute(param);
      }

      function onScroll() { libraryScrolled.value = window.scrollY > 8; }

      onMounted(async () => {
        window.addEventListener('storage', onAccountStorage);
        window.addEventListener('hashchange', onHashChange);
        window.addEventListener('scroll', onScroll, { passive: true });
        window.addEventListener('resize', repositionDetailLayers, { passive: true });
        lucide.createIcons();
        if (storageGet('eio_token')) {
          const epoch = accountEpoch;
          try {
            const me = await api(`/Users/${storageGet('eio_user_id')}`);
            if (epoch !== accountEpoch) return;
            // An admin token must not keep a web session alive: /admin is the
            // only supported admin entry point.
            if (me.Policy?.IsAdministrator) {
              storageRemove('eio_token');
              storageRemove('eio_user_id');
              if (appearance) appearance.leaveSession();
              loginError.value = '管理员账号请使用 /admin 管理面板登录。';
              page.value = 'login';
              setHash('#/');
              refreshAppearanceRemote();
              return;
            }
            currentUser.value = me;
            refreshPlaybackFeatures();
            if (watchRoom) watchRoom.refreshEnabled();
            if (appearance) appearance.syncIdentity(storageGet('eio_user_id'));
            refreshAppearanceRemote();
            recentSearches.read();
            const hadHash = !!window.location.hash;
            window.location.hash = window.location.hash || '#/home';
            if (hadHash) syncFromHash();
            watchRoom?.joinPending();
          } catch (e) {
            if (epoch !== accountEpoch) return;
            // Only an explicit 401 ends the session. A transient failure (a
            // restarting server, a network blip, a 502) must not destroy a
            // valid token: the user stays on the login form with the session
            // intact, and a refresh retries the check.
            if (e && e.status === 401) { doLogout(); return; }
            loginError.value = '暂时无法连接服务器，请刷新重试。';
            page.value = 'login';
            // Do not keep the post-login fragment in the address bar while the
            // login form is shown: a later successful login would assign the
            // same fragment and fire no hashchange (W-1).
            setHash('#/');
          }
        } else {
          if (!inviteOpened) syncFromHash();
          refreshAppearanceRemote();
        }
      });

      onBeforeUnmount(() => {
        window.removeEventListener('storage', onAccountStorage);
        window.removeEventListener('hashchange', onHashChange);
        window.removeEventListener('scroll', onScroll);
        window.removeEventListener('resize', repositionDetailLayers);
        if (notifySessionExpired === handleSessionExpired) notifySessionExpired = null;
        if (handoff) handoff.dispose();
        if (watchRoom) watchRoom.dispose();
        home.dispose(); search.dispose(); hero.dispose(); toasts.dispose();
        libraryView.dispose(); library.dispose(); playerUI.dispose(); rateUI.dispose();
        itemRequest?.abort(); collection.cancel();
        stopPlayer('unmount');
        if (appearance) appearance.destroy();
        if (themeTransport) themeTransport.destroy();
      });

      if (window.EIONav) window.EIONav.bindPosterMenu({ play: playItem, open: openItem, favorite: toggleFavorite });
      return {
        page, navPage, loginForm, loginError, loginLoading, loginShake, passwordVisible, currentUser, passWrap,
        appearance,
        mobileMenu, pages, sidebarPages, togglePassword, navigateTo, doLogin, doLogout, focusPass, libraryIcon, openItem, openLibrary,
        toasts, home, hero, libraries, libServerFilter, libExpanded, libraryServers, filteredLibraries, libraryDisplayName, latestSections, loadHome,
        collectionItems, collectionLoading, collectionError, collectionNotice, loadCollection, resumeCard: resumeCardView,
        libraryName: library.name, libraryItems: library.items, libraryLoading: library.loading,
        libraryPageLoading: library.pageLoading, libraryTotal: library.total, libraryRetryAppend: library.retryAppend,
        libFilter: library.filter, libSort: library.sort, libGenres: library.genres, libraryHasMore: library.hasMore,
        libraryError: library.error, libraryPageError: library.pageError, libraryCountText: library.countText,
        libraryScrolled, libraryView, loadLibrary: loadLibraryPage, loadLibraryMore: library.loadMore,
        retryLibraryPage: library.retryPage, retryLibrary: library.retry,
        // Package E owns the library partial state (library-state.js); package A
        // only re-exports it so the shared template can bind to it without E
        // touching app.js.
        libraryPartial: library.partial,
        libraryPartialNotice: library.partialNotice,
        libraryPartialCanContinue: library.partialCanContinue,
        continueLibraryPartial: (...args) => library.continuePartial?.(...args),
        setLibraryFilter: library.setFilter, setLibrarySort: library.setSort, clearLibraryFilter: library.clearFilter,
        itemDetail, itemDetailLoading, itemError, retryItem, loadItem, seriesSeasons, seasonEpisodes, seasonErrors, seasonLoading,
        seriesLoading, seriesError, selectSeason, retrySeason, retrySeries, detailView,
        currentMediaSourceId, chooseDetailSource, detailAudioIndex, detailSubtitleIndex, playDetail, playButtonLabel,
        itemDetailIs4K, itemDetailIsHDR, itemDetailIsDV, itemDetailOfficialRating, runtimeMin, runtimeMin_, epProgress,
        latestErrors,
        currentMediaStreams, videoStreams, subtitleStreams, audioStreams, currentVideoStream, mediaSourceTags, sourceRate,
        isAtmos, audioTrackLabel, genreList, toggleFavorite, favoriteBusyId, isFavorite,
        searchQuery, searchResults, searchLoading, search, recentSearches,
        onSearchInput, submitSearch, useRecent, removeRecent, recordRecent,
        imageUrl, wideImageUrl, backdropUrl, heroImageUrl, logoFor, logoFailed, onHeroImageLoad, onBackdropLoad,
        playerContainer, playerUI, playerTelemetry, playerAlive, playerMode, playerExperience, playerChapters,
        rateUI, playbackRate: rateUI.playbackRate, ratePending: rateUI.ratePending, rateError: rateUI.rateError, selectPlaybackRate, roomTransportLocked, playAdjacent, playItem, playItemId, playSrc, playingItem, playVersions, playMediaSourceId,
        playAudioIndex, audioTracks, subtitleTracks, versionOptions, audioOptions, subtitleOptions,
        subtitleSettings, importLocalSubtitle, closeSubtitles,
        previousEpisode, nextEpisode, queueError, retryEpisodeQueue, toggleEpisodeMenu, episodeQueue, episodeQueueLoading, episodeQueuePartial, trackBusy, subtitleBusy, switchVersion, selectAudio, selectSubtitle,
        wasmSubTrack, seekPreview, seekTitle, seekPercent, playerVolume, previewSeek, changeVolume, toggleMute, toggleFullscreen,
        wasmTime, wasmDuration, wasmTimeHuman, wasmDurationHuman, wasmPlaying, playerLoadingText,
        exitPlayer, retryPlayback, selectErrorSource, wasmTogglePause, onWasmSeek, endScrub, cancelScrub,
        handoff, detailHandoffPanel, openDetailHandoff, closeHandoff, openPlayerHandoff,
        detailPicker, detailPickerEl: pickerApi.el, detailActionsRow, detailActionStyle, detailLayerOpen,
        closeDetailLayers, toggleDetailWatchRoom,
        refreshHandoff, copyHandoffLink, openHandoffWith, revokeHandoff,
        playerTraceCopyLabel, copyPlayerTraceId,
        watchRoom,
        playerPlaybackInfo, togglePlaybackInfo, closePlaybackInfo,
      };
    },
  });

  EIOComponents.register(app);
  if (window.EIONav) window.EIONav.register(app);
  if (window.EIOHomeLibraryRow && typeof window.EIOHomeLibraryRow.register === 'function') {
    window.EIOHomeLibraryRow.register(app);
  }
  if (window.EIOAppearance && typeof window.EIOAppearance.register === 'function') {
    window.EIOAppearance.register(app);
  }
  app.mount('#app');
})();
