/* The queue belongs to a series and account. The one speculative detail
 * belongs to the next episode only. Neither owns a playback attempt. */
(function (root) {
  'use strict';

  const TTL_MS = 60000;

  function create({ ref, computed, api, allItems, episodeOrder, createEpisodeQueue,
    playingItem, storageGet, roomLocked, DETAIL_FIELDS }) {
    const episodeQueue = ref([]);
    const episodeQueueLoading = ref(false);
    const episodeQueuePartial = ref(false);
    const queueError = ref('');
    const currentIndex = computed(() => episodeQueue.value.findIndex(e => e.Id === playingItem.value?.Id));
    const previousEpisode = computed(() => episodeQueue.value[currentIndex.value - 1] || null);
    const nextEpisode = computed(() => currentIndex.value < 0 ? null : episodeQueue.value[currentIndex.value + 1] || null);
    const user = () => storageGet('eio_user_id');
    let queue = null;
    let route = null;
    let pending = null;

    function discard() {
      if (!pending) return;
      clearTimeout(pending.timer);
      pending.controller.abort();
      pending = null;
    }

    function cancelPrefetch() {
      discard();
      if (route) route.cancelled = true;
    }

    function clearQueue() {
      discard();
      loader.invalidate();
      queue?.controller.abort();
      queue = null;
      episodeQueue.value = [];
      episodeQueueLoading.value = false;
      episodeQueuePartial.value = false;
      queueError.value = '';
    }

    function accountChanged(event) {
      if (event.key === null || event.key === 'eio_user_id' || event.key === 'eio_token') stop(true);
    }

    function stop(leave) {
      route = null;
      if (leave) {
        root.removeEventListener?.('storage', accountChanged);
        clearQueue();
      }
    }

    function prepare(id, item, exact, signal) {
      const uid = user();
      const series = item?.SeriesId || episodeQueue.value.find(e => e.Id === id)?.SeriesId;
      if (queue && (queue.uid !== uid || (series && queue.series !== series))) clearQueue();
      if (pending && (exact || roomLocked() || pending.id !== id || pending.uid !== uid || item?.MediaSources?.length)) discard();
      route = { id, uid, signal, started: false, cancelled: false };
      root.removeEventListener?.('storage', accountChanged);
      root.addEventListener?.('storage', accountChanged);
    }

    function bind(item) {
      if (queue && queue.series !== item?.SeriesId) clearQueue();
    }

    function active() {
      return route && !route.signal.aborted && route.uid === user();
    }

    function requestDetail(uid, id, signal, exact, prefetch = false) {
      const query = '?Fields=' + DETAIL_FIELDS + (exact ? '&EioWaitAllSources=1' : '');
      return api('/Users/' + uid + '/Items/' + id + query, { signal, prefetch });
    }

    // Once consumed, the in-flight read follows the foreground signal. A
    // rejected speculative read gets one ordinary foreground attempt.
    async function detail(id, signal, exact) {
      const uid = user();
      const hit = pending;
      if (!exact && hit && hit.id === id && hit.uid === uid && !roomLocked() && Date.now() < hit.expires) {
        clearTimeout(hit.timer);
        pending = null;
        const abort = () => hit.controller.abort();
        if (signal.aborted) {
          abort();
          throw new DOMException('Aborted', 'AbortError');
        }
        signal.addEventListener('abort', abort, { once: true });
        try {
          const item = await hit.promise;
          if (signal.aborted || !active() || route.signal !== signal) throw new DOMException('Aborted', 'AbortError');
          if (item) return item;
        } finally {
          signal.removeEventListener('abort', abort);
        }
      } else discard();
      return requestDetail(uid, id, signal, exact);
    }

    function prefetch() {
      if (!active() || !route.uid || !route.started || route.cancelled || roomLocked() || !queue ||
          queue.uid !== route.uid || queue.series !== playingItem.value?.SeriesId ||
          route.id !== playingItem.value?.Id || episodeQueueLoading.value || episodeQueuePartial.value) return;
      const next = nextEpisode.value;
      if (!next?.Id || next.SeriesId !== queue.series || next.MediaSources?.length || next.Id === route.id) return;
      // A sorted tie is a display order, not proof of a unique next episode.
      const ambiguous = item => item.IndexNumber == null || episodeQueue.value.some(other => other !== item &&
        (other.Id === item.Id || (other.IndexNumber === item.IndexNumber &&
          other.ParentIndexNumber === item.ParentIndexNumber)));
      if (ambiguous(episodeQueue.value[currentIndex.value]) || ambiguous(next)) return;
      if (pending?.id === next.Id && Date.now() < pending.expires) return;
      discard();
      const entry = pending = { id: next.Id, uid: queue.uid, series: queue.series,
        controller: new AbortController(), expires: Date.now() + TTL_MS };
      entry.timer = setTimeout(() => { if (pending === entry) discard(); }, TTL_MS);
      entry.timer.unref?.(); // Node fixtures need not wait for a browser cache expiry.
      entry.promise = requestDetail(entry.uid, entry.id, entry.controller.signal, false, true)
        .then(item => {
          if (entry.controller.signal.aborted || entry.uid !== user() || item?.Id !== entry.id ||
              item.SeriesId !== entry.series || !item.MediaSources?.length) return null;
          return item;
        })
        .catch(() => null)
        .then(item => {
          if (!item && pending === entry) discard();
          return item;
        });
    }

    function started() {
      if (!route || route.started) return;
      route.started = true;
      prefetch();
    }

    const loader = createEpisodeQueue({
      load: (item, signal) => allItems(api, '/Shows/' + item.SeriesId + '/Episodes', {
        UserId: user(), Fields: 'SeriesId,RunTimeTicks,UserData' }, { signal }),
      succeed: (episodes, meta) => {
        episodeQueue.value = episodes.slice().sort(episodeOrder);
        episodeQueuePartial.value = !meta.complete;
        episodeQueueLoading.value = false;
        queueError.value = meta.complete ? '' : '相邻剧集列表可能不完整，请手动选择要播放的集';
        prefetch();
      },
      fail: () => {
        episodeQueue.value = [];
        episodeQueuePartial.value = true;
        episodeQueueLoading.value = false;
        queueError.value = '相邻剧集加载失败，可重试';
      },
      abort: () => { episodeQueueLoading.value = false; },
    });

    function loadEpisodeQueue(retry = false) {
      const item = playingItem.value;
      if (!active() || !item?.SeriesId || route.id !== item.Id) return;
      bind(item);
      if (queue && (episodeQueueLoading.value || !retry)) return queue.request;
      clearQueue();
      const current = queue = { uid: route.uid, series: item.SeriesId, controller: new AbortController() };
      episodeQueueLoading.value = true;
      current.request = loader.start(item, current.controller.signal, () => queue === current && current.uid === user());
      return current.request;
    }

    return { episodeQueue, episodeQueueLoading, episodeQueuePartial, queueError,
      previousEpisode, nextEpisode, loadEpisodeQueue, prepare, bind, detail,
      started, prefetch, cancelPrefetch, stop, active };
  }

  root.EIOPlaybackPrefetch = { create };
})(window);
