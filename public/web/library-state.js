/* Emby-in-One Web client — media library page controller (V1.4.4-rc2).
 *
 * Owns the library list state: name/type, items, first-page vs paging status,
 * sort/filter, the real paging cursor and the sentinel observer. The caller
 * injects api/query, the shared EIOUI library view and the page-activity
 * check; this module never reads auth or builds its own requests.
 *
 * The listing parameters come from the shared EIOLibraryQuery builder
 * (library-query.js) so the home row preview and this paging listing always
 * request exactly the same first page. A missing global is a script-order bug,
 * so this module throws instead of silently falling back to another parameter
 * set. Paging, dedupe, partial and cursor semantics are unchanged.
 *
 * C-5 frozen browse round: a first-page response may carry EioBrowseId /
 * EioBrowseExpiresAt. That id is replayed on every append page so the server
 * keeps serving one frozen membership and order, and a page whose round is gone
 * (HTTP 409 with a catalog-browse-* kind) never silently continues on a live
 * list: the shown items stay, auto-paging stops and only an explicit refresh
 * starts a new round. Continuing a partial listing is therefore "refresh to keep
 * collecting" instead of "load more". A backend that never sends an id keeps
 * today's unfrozen paging behaviour exactly.
 */
(function () {
  'use strict';

  const EIOLibraryQuery = window.EIOLibraryQuery;
  const PAGE_LIMIT = EIOLibraryQuery.PAGE_LIMIT;
  // Kept as the shared constant: this module holds no local copy of the field
  // list any more, and the builder is the only place that assembles a request.
  const FIELDS = EIOLibraryQuery.FIELDS;
  // Every browse-round rejection shares this prefix (catalog-browse-expired /
  // -changed / -mismatch / -required). The parsed body's `kind` is the durable
  // signal; the status is always 409 and is not needed to classify it.
  const BROWSE_PREFIX = 'catalog-browse-';
  // Deliberately different from '加载失败：…' and '分页未推进，请重试': a dead round
  // is not a network failure and not a stalled window, it needs a refresh.
  const BROWSE_STALE_NOTICE = '列表已更新，请刷新后继续';

  function browseKind(e) {
    if (e?.status !== 409 || e.payload?.restartRequired === false) return '';
    const kind = e && e.payload && e.payload.kind;
    return typeof kind === 'string' && kind.startsWith(BROWSE_PREFIX) ? kind : '';
  }

  function create(deps) {
    const { ref, computed } = window.Vue;
    const name = ref('');
    const items = ref([]);
    const loading = ref(false);        // first page / switching library
    const pageLoading = ref(false);    // append paging
    const total = ref(null);
    const retryAppend = ref(false);
    const filter = ref('');
    const sort = ref('DateCreated,Descending');
    const genres = ref([]);
    const hasMore = ref(false);
    // `partial` is sticky for the current library/filter/sort listing: it only
    // clears on a new listing or on an explicitly complete end page. It is
    // deliberately separate from hasMore, which is just the cursor vs. the
    // reported (lower-bound) total and must never trigger auto-paging alone.
    const partial = ref(false);
    const partialStalled = ref(false);
    const error = ref('');
    const pageError = ref('');
    // C-5: the frozen round this list came from. Empty means either an older
    // backend that has no frozen rounds (nothing is sent) or a round a refresh
    // has already dropped.
    const browseId = ref('');
    const browseExpiresAt = ref('');
    // The server no longer accepts the round these items came from: they stay on
    // screen, auto-paging stops and the page offers a refresh instead.
    const browseStale = ref(false);
    // Explicit refresh in flight (continue-collecting re-reads the first page).
    const browseRefreshing = ref(false);
    // The shown items are a stand-in for the first page that is still loading:
    // no total, no paging, replaced as a whole when the listing answers.
    const previewing = ref(false);
    let listing = 0;
    // Round identity for the late-response guard. An id can be empty on older
    // backends, so the epoch — not the id — is what tells two rounds apart.
    let browseEpoch = 0;
    const seenIds = new Set();
    let offset = 0;                    // StartIndex of the next page
    let id = '';
    let type = '';
    let request = null;
    let pageRequest = null;
    const view = deps.view;

    const countText = computed(() => {
      if (previewing.value) return '正在更新…';
      if (partial.value) {
        return total.value != null
          ? `至少 ${total.value} 项（部分结果）`
          : `已加载 ${items.value.length} 项（部分结果）`;
      }
      return total.value != null
        ? `共 ${total.value} 项`
        : `已加载 ${items.value.length} 项`;
    });

    const partialNotice = computed(() => {
      if (!partial.value) return '';
      const loaded = items.value.length;
      const scope = total.value != null
        ? `已加载 ${loaded} 项，至少 ${total.value} 项`
        : `已加载 ${loaded} 项`;
      return partialStalled.value
        ? `部分结果：${scope}，本次未发现更多新内容。可稍后继续尝试，当前列表可能不完整。`
        : `部分结果：${scope}，部分服务器响应可能不完整。可主动继续获取，当前列表可能不完整。`;
    });

    const partialCanContinue = computed(() =>
      partial.value && !loading.value && !pageLoading.value && !browseRefreshing.value);

    function uid() { return deps.getUserId?.(); }
    function active() { return !!deps.isActive?.(); }

    // Dropping the round also bumps the epoch, so an answer that is still in
    // flight for the previous round can never land on the new one.
    function dropBrowseRound() {
      browseId.value = ''; browseExpiresAt.value = ''; browseEpoch += 1;
    }

    function markBrowseStale() {
      browseStale.value = true;
      dropBrowseRound();
    }

    function resetPaging() {
      seenIds.clear();
      offset = 0; total.value = null; hasMore.value = false;
      partial.value = false; partialStalled.value = false;
      retryAppend.value = false; pageError.value = '';
      // A new listing never inherits the previous listing's frozen round.
      browseStale.value = false;
      dropBrowseRound();
    }

    function canPage() {
      return active() && hasMore.value && !pageLoading.value && !pageError.value
        && !loading.value && !browseRefreshing.value;
    }

    function canAutoPage() {
      return canPage() && !partial.value && !partialStalled.value;
    }

    async function load(nextId) {
      request?.abort(); pageRequest?.abort();
      const current = request = new AbortController();
      id = nextId; name.value = ''; type = '';
      items.value = []; error.value = '';
      listing += 1; previewing.value = false;
      resetPaging();
      filter.value = ''; genres.value = [];
      view.disconnect();
      loading.value = true;
      try {
        const lib = deps.libraries.value.find(l => l.Id === nextId)
          || await deps.api(`/Users/${uid()}/Items/${nextId}`, { signal: current.signal });
        if (request !== current) return;
        name.value = lib.Name;
        type = lib.CollectionType || '';
      } catch (e) {
        if (e.name === 'AbortError') return;
        if (request === current) error.value = '媒体库信息加载失败';
      }
      if (request !== current || current.signal.aborted) return;
      // Genres are decorative chips: a failure here must never block items.
      deps.api(`/Genres?ParentId=${nextId}&UserId=${uid()}&Limit=50`, { signal: current.signal, prefetch: true })
        .then(res => { if (request === current) genres.value = (res.Items || []).map(g => g.Name); })
        .catch(() => { if (request === current) genres.value = []; });
      await openListing();
    }

    function firstPage() {
      return EIOLibraryQuery.pageParams({
        id, type, sort: sort.value, filter: filter.value, limit: PAGE_LIMIT, startIndex: 0,
      });
    }

    // Starts a listing. Its first page needs the whole library collected on the
    // server, so show what is known at once: the last answer seen in this tab, or
    // else a quick preview requested next to the listing itself.
    async function openListing() {
      const current = listing += 1;
      const params = firstPage();
      const cached = deps.pageCache?.get(params);
      const controller = new AbortController();
      const show = known => {
        if (current !== listing || !known?.length || !active()) return;
        items.value = known.slice();
        previewing.value = true; loading.value = false;
        deps.refreshIcons?.();
      };
      loading.value = true; previewing.value = false;
      show(cached);
      if (!cached && deps.preview) {
        deps.api(deps.query(`/Users/${uid()}/Items`, { ...params, EioPreview: 1 }), { signal: controller.signal, prefetch: true })
          .then(res => { if (res?.EioPreview === true && !controller.signal.aborted) show(res.Items); }, () => {});
      }
      await loadItems(false);
      controller.abort();
      if (current !== listing) return;
      loading.value = false; previewing.value = false;
      if (!error.value && !partial.value && active()) deps.pageCache?.put(params, items.value);
      deps.refreshIcons?.();
      armObserver();
    }

    async function loadItems(append, forcePartial) {
      if (!id || !active() || request?.signal.aborted) return;
      if (append) {
        // A partial lower bound may be reached with hasMore=false (or with
        // hasMore=true); the explicit retry action is allowed either way, but
        // only while the listing is still partial.
        if (forcePartial) {
          if (!partial.value || loading.value || pageLoading.value) return;
        } else if (!canPage()) return;
        pageLoading.value = true;
      } else {
        pageRequest?.abort();
        // The aborted append no longer owns the append state (its own finally
        // cannot release it once a newer request owns the slot).
        pageLoading.value = false;
        // A first page always starts a fresh round: the previous round and any
        // answer still in flight for it are dropped before the request.
        browseStale.value = false;
        dropBrowseRound();
      }
      const current = pageRequest = new AbortController();
      const parentId = id;
      const requestOffset = append ? offset : 0;
      const roundEpoch = browseEpoch;
      const filterSnapshot = filter.value;
      pageError.value = ''; retryAppend.value = false;
      try {
        const params = {
          ...EIOLibraryQuery.pageParams({
            id, type, sort: sort.value, filter: filter.value,
            limit: PAGE_LIMIT, startIndex: requestOffset,
            // Only an append page continues the frozen round; a refresh from
            // offset 0 must never ask the server to reopen an old one.
            browseId: append ? browseId.value : '',
          }),
        };
        const result = await deps.api(deps.query(`/Users/${uid()}/Items`, params), { signal: current.signal });
        if (pageRequest !== current || id !== parentId || current.signal.aborted) return;
        if (filter.value !== filterSnapshot) return; // filter changed under us
        if (browseEpoch !== roundEpoch) return;      // a newer round owns the list
        // Remember the round of this listing so later pages stay inside one
        // frozen membership/order. A backend that sends no id keeps today's
        // unfrozen paging untouched.
        const responseId = result?.EioBrowseId;
        if (typeof responseId === 'string' && responseId) {
          browseId.value = responseId;
          browseExpiresAt.value = typeof result.EioBrowseExpiresAt === 'string'
            ? result.EioBrowseExpiresAt : '';
          browseStale.value = false;
        }
        const incomplete = result?.EioIncompleteResults === true;
        const batch = result.Items || [];
        if (!append) seenIds.clear();
        const fresh = batch.filter(item => {
          if (seenIds.has(item.Id)) return false;
          seenIds.add(item.Id);
          return true;
        });
        if (append && !fresh.length) {
          const reported = result.TotalRecordCount != null ? result.TotalRecordCount : null;
          if (incomplete) {
            // Still partial at the current lower bound, but this page did not
            // advance. Keep the cursor where it is, keep the partial notice,
            // and wait for a user-initiated retry instead of auto-looping.
            partial.value = true; partialStalled.value = true;
            if (reported != null) total.value = reported;
            hasMore.value = false;
          } else if (batch.length) {
            // Repeated page: stop auto-paging instead of looping forever.
            hasMore.value = false; retryAppend.value = true;
            pageError.value = '分页未推进，请重试';
          } else if (reported == null || requestOffset >= reported) {
            // Explicit complete empty page at (or past) the reported total:
            // the listing genuinely ended, so any earlier partial lower bound
            // is confirmed and must stop showing a partial notice.
            hasMore.value = false;
            if (reported != null) total.value = reported;
            partial.value = false; partialStalled.value = false;
          } else {
            // A complete empty page while the server still reports items past
            // this offset is a paging anomaly, not an end-of-listing proof:
            // keep the loaded items and partial state, and let the user retry.
            hasMore.value = false; retryAppend.value = true;
            pageError.value = '分页未推进，请重试';
            if (partial.value) partialStalled.value = true;
            if (reported != null) total.value = reported;
          }
        } else {
          if (append) items.value.push(...fresh);
          else items.value = fresh;
          // The cursor advances by the raw batch length, never by the deduped list.
          offset = requestOffset + batch.length;
          if (result.TotalRecordCount != null) {
            total.value = result.TotalRecordCount;
            hasMore.value = offset < result.TotalRecordCount;
          } else {
            total.value = null;
            hasMore.value = batch.length > 0;
          }
          if (incomplete) {
            // A first page/refresh is a new round's own first page, so "no new
            // items compared with the list it replaces" is not a stalled round.
            partial.value = true; partialStalled.value = append ? !fresh.length : false;
          } else if (!hasMore.value) {
            // An explicitly complete end page confirms this listing.
            partial.value = false; partialStalled.value = false;
          }
        }
      } catch (e) {
        if (e.name === 'AbortError' || pageRequest !== current) return;
        if (browseEpoch !== roundEpoch) return;      // already owned by a newer round
        if (browseKind(e)) {
          // The frozen round is gone (expired / changed / mismatch / required).
          // Never fall back to a live page: keep everything already shown, stop
          // auto-paging and let only an explicit refresh start a new round.
          markBrowseStale();
          hasMore.value = false;
          retryAppend.value = false;
          if (append) pageError.value = BROWSE_STALE_NOTICE;
          else error.value = BROWSE_STALE_NOTICE;
        } else if (append) { pageError.value = '加载失败：' + deps.formatError(e); retryAppend.value = true; }
        else error.value = '加载失败：' + deps.formatError(e);
      } finally {
        if (pageRequest === current) pageLoading.value = false;
      }
      armObserver();
      deps.refreshIcons?.();
    }

    function armObserver() {
      if (!canAutoPage()) { view.disconnect(); return; }
      deps.nextTick(() => {
        if (!canAutoPage()) { view.disconnect(); return; }
        view.attachObserver(() => { if (canAutoPage()) loadMore(); });
      });
    }

    function loadMore() { if (!canPage()) return; return loadItems(true); }

    // Explicit refresh of the same library/filter/sort: drop the round, request
    // offset 0 without an id and replace the list when the answer arrives.
    function refresh() {
      if (!id || !active() || browseRefreshing.value) return;
      browseRefreshing.value = true;
      const done = () => { browseRefreshing.value = false; };
      // loadItems(false) owns the request, the round reset and the error slots;
      // it never rejects, but the busy flag is released either way.
      return Promise.resolve(loadItems(false)).then(done, done);
    }

    function retryPage() {
      pageError.value = ''; retryAppend.value = false;
      // 加载更多 only pages the current round, so the retry action for a round
      // the server rejected is a refresh, never a silent live page.
      if (browseStale.value) return refresh();
      if (partial.value) return loadItems(true, true);
      return loadItems(true);
    }
    // "Continue collecting" is a refresh in the C-5 protocol: a frozen round is
    // never extended by loading more. The shown list and its partial notice stay
    // until the new answer arrives, then the list is replaced by the new round.
    function continuePartial() {
      if (!partialCanContinue.value) return;
      return refresh();
    }
    function retry() { return load(id); }

    function set(kind, value) {
      const target = kind === 'sort' ? sort : filter;
      if (target.value === value) return;
      target.value = value;
      resetPaging();
      items.value = []; error.value = '';
      openListing();
    }
    function setFilter(value) { set('filter', value); }
    function setSort(value) { set('sort', value); }
    function clearFilter() { setFilter(''); }

    function cancel() {
      request?.abort(); request = null;
      pageRequest?.abort(); pageRequest = null;
      view.disconnect();
      listing += 1; previewing.value = false;
      partial.value = false; partialStalled.value = false;
      loading.value = false; pageLoading.value = false;
      browseRefreshing.value = false;
      // The listing is abandoned: its frozen round must not be reused later.
      browseStale.value = false;
      dropBrowseRound();
    }
    function reset() {
      cancel();
      deps.pageCache?.clear();
      resetPaging();
      id = type = name.value = error.value = filter.value = '';
      items.value = []; genres.value = [];
      sort.value = 'DateCreated,Descending';
    }
    function dispose() { reset(); }

    return { name, items, loading, pageLoading, total, retryAppend, filter, sort, genres, hasMore,
      previewing, partial, partialStalled, partialNotice, partialCanContinue, error, pageError, countText, view,
      // C-5 browse round: the id/expiry the list is frozen on, whether the
      // server rejected it, and the refresh action the page offers for it.
      browseId, browseExpiresAt, browseStale, refresh,
      load, loadMore, retryPage, continuePartial, retry,
      setFilter, setSort, clearFilter, cancel, reset, dispose };
  }

  window.EIOLibrary = { create };
})();
