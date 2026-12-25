/* Emby-in-One Web client — page request controllers (V1.4.4-rc2).
 *
 * Each controller owns an AbortController and a monotonically increasing
 * generation. Every load/schedule/retry bumps the generation and aborts the
 * previous request; a result may only commit while it still belongs to the
 * current generation, its signal is live, the page is still active and the
 * user id has not changed. Failure/finally paths are guarded the same way so
 * a late response can never overwrite a newer page.
 */
(function () {
  'use strict';

  const LATEST_FIELDS = 'PrimaryImageAspectRatio,ProductionYear,CommunityRating,Overview,Genres,RunTimeTicks,UserData,BackdropImageTags,OfficialRating,OriginalTitle';
  const RESUME_FIELDS = 'PrimaryImageAspectRatio,RunTimeTicks,UserData,SeriesName,SeriesId,SeasonId,IndexNumber,ParentIndexNumber';
  const SEARCH_FIELDS = 'PrimaryImageAspectRatio,ProductionYear,Overview';
  const SLOW_MS = 8000;
  // The home hero shows five items with a backdrop. Three libraries are asked
  // first; more follow, three at a time, only while they do not supply enough.
  const HERO_ITEMS = 5;
  const HERO_BATCH = 3;
  const HERO_MAX_LIBRARIES = 9;
  const HERO_TYPES = new Set(['', 'movies', 'tvshows', 'mixed']);

  function slowFlag() {
    const { ref } = window.Vue;
    const slow = ref(false);
    let timer = null;
    return {
      slow,
      start() { slow.value = false; this.stop(); timer = setTimeout(() => { slow.value = true; }, SLOW_MS); },
      stop() { if (timer != null) { clearTimeout(timer); timer = null; } slow.value = false; },
    };
  }

  /* Home: one Views + a few Latest + one bounded Resume request. */
  function createHome(deps) {
    const { ref } = window.Vue;
    const resumeItems = ref([]);
    const viewsLoading = ref(false);
    const viewsError = ref('');
    const resumeLoading = ref(false);
    const resumeError = ref('');
    const latestLoading = ref({});
    const latestError = ref({});
    // Second, independent home data channel: one first page of the complete
    // library per row, loaded on demand by the row component. The Latest
    // channel above stays the hero source and is not reused for rows.
    const libraryRows = window.EIOHomeLibraryRows.create({
      api: deps.api,
      query: deps.query,
      getUserId: deps.getUserId,
      isActive: deps.isActive,
      pageCache: deps.pageCache,
    });
    const viewsSlow = slowFlag();
    const resumeSlow = slowFlag();
    const latestSlow = slowFlag();
    let generation = 0;
    let controller = null;

    function uid() { return deps.getUserId?.(); }
    function live(gen, signal) { return gen === generation && owner === uid() && !signal.aborted && !!deps.isActive?.(); }

    async function loadResume(gen, signal) {
      resumeLoading.value = true; resumeError.value = ''; resumeSlow.start();
      try {
        const res = await deps.api(deps.query(`/Users/${uid()}/Items/Resume`, { Limit: 12, Fields: RESUME_FIELDS }), { signal });
        if (!live(gen, signal)) return;
        resumeItems.value = res.Items || [];
      } catch (e) {
        if (e.name === 'AbortError' || !live(gen, signal)) return;
        resumeError.value = '继续观看加载失败';
      } finally {
        if (gen === generation && !signal.aborted) { resumeLoading.value = false; resumeSlow.stop(); }
      }
    }

    async function loadViews(gen, signal) {
      viewsLoading.value = true; viewsError.value = ''; viewsSlow.start();
      try {
        const res = await deps.api(`/Users/${uid()}/Views`, { signal });
        if (!live(gen, signal)) return;
        const items = res.Items || [];
        deps.libraries.value = items;
        // Keep same-account previews visible until the visible rows refresh.
        libraryRows.reset(items, true);
      } catch (e) {
        if (e.name === 'AbortError' || !live(gen, signal)) return;
        viewsError.value = '媒体库加载失败';
      } finally {
        if (gen === generation && !signal.aborted) { viewsLoading.value = false; viewsSlow.stop(); }
      }
    }

    function mergeSection(lib, items) {
      const rest = deps.latestSections.value.filter(sec => sec.key !== lib.Id);
      if (items.length) rest.push({ key: lib.Id, title: lib.Name, items });
      deps.latestSections.value = rest;
    }

    async function loadLatest(gen, signal, lib) {
      latestLoading.value = { ...latestLoading.value, [lib.Id]: true };
      latestSlow.start();
      const cleared = { ...latestError.value }; delete cleared[lib.Id]; latestError.value = cleared;
      try {
        const res = await deps.api(deps.query(`/Users/${uid()}/Items/Latest`, { Limit: 12, ParentId: lib.Id, Fields: LATEST_FIELDS }), { signal });
        if (!live(gen, signal)) return;
        // /Items/Latest answers with a bare array; accept both shapes.
        const items = Array.isArray(res) ? res : (res?.Items || []);
        mergeSection(lib, items);
      } catch (e) {
        if (e.name === 'AbortError' || !live(gen, signal)) return;
        latestError.value = { ...latestError.value, [lib.Id]: '本区加载失败，请重试' };
      } finally {
        if (gen === generation && !signal.aborted) {
          latestLoading.value = { ...latestLoading.value, [lib.Id]: false };
          const anyLoading = Object.values(latestLoading.value).some(Boolean);
          if (!anyLoading) latestSlow.stop();
        }
      }
    }

    async function loadLatestGroup(gen, signal) {
      const libraries = deps.libraries.value.filter(lib => lib.CollectionType !== 'playlists');
      const first = libraries.slice(0, HERO_BATCH);
      // Later libraries are only asked for hero items, so skip music and the like.
      const targets = first.concat(libraries.slice(HERO_BATCH)
        .filter(lib => HERO_TYPES.has(lib.CollectionType || ''))).slice(0, HERO_MAX_LIBRARIES);
      for (let i = 0; i < targets.length; i += HERO_BATCH) {
        if (i && (!live(gen, signal) || heroItemCount() >= HERO_ITEMS)) return;
        await Promise.allSettled(targets.slice(i, i + HERO_BATCH).map(lib => loadLatest(gen, signal, lib)));
      }
    }

    function heroItemCount() {
      const ids = new Set();
      for (const section of deps.latestSections.value) {
        for (const item of section.items) {
          if ((item.Type === 'Movie' || item.Type === 'Series') && item.BackdropImageTags?.length) ids.add(item.Id);
        }
      }
      return ids.size;
    }

    function cancel(keepRows = false) {
      generation++;
      controller?.abort();
      controller = null;
      if (!keepRows) libraryRows.cancel();
      viewsSlow.stop(); resumeSlow.stop(); latestSlow.stop();
      viewsLoading.value = false; resumeLoading.value = false;
    }

    let owner = uid();
    function reset() {
      cancel();
      deps.libraries.value = [];
      deps.latestSections.value = [];
      resumeItems.value = [];
      viewsError.value = resumeError.value = '';
      latestLoading.value = {}; latestError.value = {};
      owner = null;
    }

    function load() {
      if (owner !== uid()) reset();
      else cancel(true);
      owner = uid();
      const gen = generation;
      const ctrl = controller = new AbortController();
      const signal = ctrl.signal;
      latestLoading.value = {}; latestError.value = {};
      // Views/Latest and Resume start together and never await each other.
      const viewsChain = (async () => {
        await loadViews(gen, signal);
        if (!live(gen, signal)) return;
        await loadLatestGroup(gen, signal);
      })();
      return Promise.allSettled([viewsChain, loadResume(gen, signal)]);
    }

    function retryResume() {
      const gen = generation;
      const signal = controller?.signal;
      if (!signal) return Promise.resolve();
      return loadResume(gen, signal);
    }
    function retryLatest(lib) {
      const gen = generation;
      const signal = controller?.signal;
      if (!signal) return Promise.resolve();
      return loadLatest(gen, signal, lib);
    }
    function dispose() { cancel(); libraryRows.dispose(); }

    return { resumeItems, viewsLoading, viewsError, resumeLoading, resumeError,
      latestLoading, latestError, viewsSlow, resumeSlow, latestSlow, libraryRows,
      load, cancel, reset, retryResume, retryLatest, dispose };
  }

  /* Search: generation-guarded debounce + request, grouped results. */
  function createSearch(deps) {
    const { ref, computed } = window.Vue;
    // Search errors are rendered in the page, so they must use the same stable
    // formatter as the other pages (safeError strips upstream URLs and api_key
    // values). The fallback keeps this module usable in isolation.
    const formatError = typeof deps.formatError === 'function' ? deps.formatError : (e) => (e && e.message) || '未知错误';
    const error = ref('');
    const submittedQuery = ref('');
    const waiting = ref(false);
    const slow = slowFlag();
    let generation = 0;
    let controller = null;
    let debounceTimer = null;

    const movieResults = computed(() => deps.searchResults.value.filter(item => item.Type === 'Movie'));
    const seriesResults = computed(() => deps.searchResults.value.filter(item => item.Type === 'Series'));

    function clearResults() {
      deps.searchResults.value = [];
      deps.searchLoading.value = false;
      waiting.value = false;
      slow.stop();
    }

    function cancel() {
      generation++;
      controller?.abort(); controller = null;
      if (debounceTimer != null) { clearTimeout(debounceTimer); debounceTimer = null; }
      slow.stop();
      deps.searchLoading.value = false;
      waiting.value = false;
    }

    function schedule() {
      const term = String(deps.searchQuery.value || '').trim();
      generation++;
      controller?.abort(); controller = null;
      if (debounceTimer != null) { clearTimeout(debounceTimer); debounceTimer = null; }
      error.value = ''; slow.stop();
      if (!term) { clearResults(); submittedQuery.value = ''; return; }
      waiting.value = true;
      deps.searchLoading.value = true;
      debounceTimer = setTimeout(() => { debounceTimer = null; run(term); }, 400);
    }

    async function run(term) {
      const gen = generation;
      const ctrl = controller = new AbortController();
      const signal = ctrl.signal;
      waiting.value = false;
      deps.searchLoading.value = true;
      error.value = '';
      slow.start();
      try {
        const path = deps.query(`/Users/${deps.getUserId()}/Items`, {
          SearchTerm: term, Limit: 30, Recursive: true,
          IncludeItemTypes: 'Series,Movie', Fields: SEARCH_FIELDS,
        });
        const res = await deps.api(path, { signal });
        if (gen !== generation || signal.aborted || !deps.isActive?.()) return;
        deps.searchResults.value = res.Items || [];
        submittedQuery.value = term;
      } catch (e) {
        if (e.name === 'AbortError' || gen !== generation) return;
        error.value = '搜索失败：' + formatError(e);
        submittedQuery.value = term;
      } finally {
        if (gen === generation && !signal.aborted) {
          deps.searchLoading.value = false;
          slow.stop();
        }
      }
    }

    function retry() {
      const term = submittedQuery.value || String(deps.searchQuery.value || '').trim();
      if (!term) return Promise.resolve();
      generation++;
      controller?.abort(); controller = null;
      if (debounceTimer != null) { clearTimeout(debounceTimer); debounceTimer = null; }
      return run(term);
    }

    function reset() {
      cancel();
      deps.searchQuery.value = submittedQuery.value = error.value = '';
      clearResults();
    }
    function dispose() { cancel(); }

    return { error, submittedQuery, waiting, slow, movieResults, seriesResults, schedule, retry, cancel, reset, dispose };
  }

  function createCollection({ api, allItems, storageGet, isPartialResults, safeError, refreshIcons }) {
    const { ref } = window.Vue;
    const collectionItems = ref([]);
    const collectionLoading = ref(false);
    const collectionError = ref('');
    // A partial (incomplete) list is shown with a non-blocking notice; it is
    // never pretended to be the complete collection.
    const collectionNotice = ref('');
    let collectionRequest = null;

    async function loadCollection(kind) {
      collectionRequest?.abort();
      const request = collectionRequest = new AbortController();
      collectionLoading.value = true; collectionError.value = ''; collectionNotice.value = '';
      collectionItems.value = [];
      const path = `/Users/${storageGet('eio_user_id')}/Items`;
      try {
        const params = {
          Fields: kind === 'resume'
            ? 'PrimaryImageAspectRatio,RunTimeTicks,UserData,SeriesName,SeriesId,SeasonId,IndexNumber,ParentIndexNumber'
            : 'PrimaryImageAspectRatio,RunTimeTicks,UserData,SeriesName',
          Recursive: true,
        };
        if (kind === 'favorites') { params.Filters = 'IsFavorite'; params.IncludeItemTypes = 'Movie,Series,Episode'; }
        let items;
        try {
          items = await allItems(api, kind === 'resume' ? path + '/Resume' : path, params, { signal: request.signal });
        } catch (e) {
          // A partial candidate set is still usable; show it with a notice
          // instead of an empty page or an exact-looking total (W04 handoff).
          if (!isPartialResults(e)) throw e;
          items = e.items.slice();
          if (collectionRequest === request) collectionNotice.value = '列表可能不完整，可稍后重试补全';
        }
        if (collectionRequest === request && !request.signal.aborted) collectionItems.value = items;
      } catch (e) {
        if (e.name !== 'AbortError' && collectionRequest === request && !request.signal.aborted) {
          collectionError.value = '加载失败：' + safeError(e);
        }
      } finally {
        if (collectionRequest === request) collectionLoading.value = false;
      }
      refreshIcons();
    }

    function cancel() {
      collectionRequest?.abort();
      collectionRequest = null;
      collectionLoading.value = false;
    }
    function reset() {
      cancel();
      collectionItems.value = [];
      collectionNotice.value = collectionError.value = '';
    }
    return { collectionItems, collectionLoading, collectionError, collectionNotice, loadCollection, cancel, reset };
  }

  window.EIOPages = { createHome, createSearch, createCollection };
})();
