/* Emby-in-One Web client — shared library listing query builder (V1.4.4-rc2).
 *
 * One frozen source of truth for the `/Users/{uid}/Items` parameters of a
 * complete-library listing. The library page (paging + sort/filter) and the
 * home preview rows (first page only) both build their request from here, so
 * the two data channels can never drift apart.
 *
 * Pure: no Vue, no network, no auth, no module state. `pageParams` returns a
 * brand-new plain object and never reads or mutates anything else.
 */
(function () {
  'use strict';

  const PAGE_LIMIT = 50;
  const FIELDS = 'PrimaryImageAspectRatio,ProductionYear,ProviderIds,CommunityRating,RunTimeTicks,UserData';

  // `sort` is always "Field,Direction": a missing direction intentionally
  // yields SortOrder === undefined, exactly like the pre-refactor library page.
  // `filter` is the genre filter and stays an empty string when unused, so
  // EIOData.query() drops both it and an empty IncludeItemTypes from the URL.
  //
  // `browseId` is the optional frozen-browse round (C-5): only an append page of
  // an already started round carries it, so a first page / refresh never asks
  // the server to reopen an old round. When it is absent the returned object is
  // byte-identical to the pre-C-5 parameter set (same keys, same order), which
  // is what keeps an older backend on exactly today's paging behaviour.
  function pageParams({
    id, type, sort = 'DateCreated,Descending', filter = '', limit = PAGE_LIMIT, startIndex = 0,
    browseId = '',
  } = {}) {
    const [sortField, sortDir] = sort.split(',');
    const params = {
      ParentId: id,
      Limit: limit,
      SortBy: sortField,
      SortOrder: sortDir,
      Genres: filter,
      Fields: FIELDS,
      Recursive: true,
      IncludeItemTypes: type === 'tvshows' ? 'Series' : type === 'movies' ? 'Movie' : '',
      StartIndex: startIndex,
    };
    if (browseId) params.EioBrowseId = browseId;
    return params;
  }

  // First pages already seen in this browser tab, newest last. The library page
  // and the home rows ask for the same first page, so either can show the
  // other's answer while its own request runs. Never a substitute for it.
  function createPageCache({ getUserId, limit = 40 }) {
    const pages = new Map();
    const keyOf = params => JSON.stringify([getUserId?.() || '', params]);
    return {
      get(params) { return pages.get(keyOf(params)) || null; },
      put(params, items) {
        const key = keyOf(params);
        pages.delete(key);
        if (!getUserId?.() || !items?.length) return;
        pages.set(key, items.slice(0, PAGE_LIMIT));
        if (pages.size > limit) pages.delete(pages.keys().next().value);
      },
      clear() { pages.clear(); },
    };
  }

  window.EIOLibraryQuery = { PAGE_LIMIT, FIELDS, pageParams, createPageCache };
})();
