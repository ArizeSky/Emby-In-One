/* Shared data operations for the Web client. */
(function () {
  'use strict';
  const items = payload => Array.isArray(payload) ? payload : (payload?.Items || []);

  // Thrown by all() when a server marked the merged candidate set partial at
  // the current lower bound. `items` carries the usable prefix so callers can
  // render what exists instead of blanking the list; `lowerBound` is the last
  // TotalRecordCount, which is only a lower bound while partial.
  class PartialResultsError extends Error {
    constructor(items, lowerBound) {
      const count = Array.isArray(items) ? items.length : 0;
      const bound = lowerBound != null ? `，至少 ${lowerBound} 项` : '';
      super(`部分结果：已获取 ${count} 项${bound}，列表可能不完整，请稍后重试`);
      this.name = 'PartialResultsError';
      this.items = Array.isArray(items) ? items.slice() : [];
      this.lowerBound = lowerBound ?? null;
      this.partial = true;
    }
  }

  const ALL_PAGE_LIMIT = 200;
  const ALL_MAX_PAGES = 500;
  const ALL_MAX_RESULTS = 100000;

  // C-5 frozen browse round: the first response of a collection may carry
  // EioBrowseId, every later page replays it so one collection never mixes two
  // rounds, and a page whose round is gone (HTTP 409, kind catalog-browse-*) is
  // never continued as a live list. Every kind shares this prefix.
  const BROWSE_PREFIX = 'catalog-browse-';

  function browseKind(error) {
    if (error?.status !== 409 || error.payload?.restartRequired === false) return '';
    const kind = error && error.payload && error.payload.kind;
    return typeof kind === 'string' && kind.startsWith(BROWSE_PREFIX) ? kind : '';
  }

  function query(path, params) {
    const url = new URL(path, location.origin);
    for (const [key, value] of Object.entries(params)) {
      if (value != null && value !== '') url.searchParams.set(key, value);
    }
    return url.pathname + url.search;
  }
  function positiveInt(value, name) {
    if (!Number.isInteger(value) || value < 1) {
      throw new RangeError(`选项 ${name} 必须是有限正整数`);
    }
    return value;
  }
  async function all(api, path, params = {}, options = {}) {
    if (options == null || typeof options !== 'object') {
      throw new TypeError('options 必须是对象');
    }
    const { maxPages = ALL_MAX_PAGES, maxResults = ALL_MAX_RESULTS, ...fetchOptions } = options;
    positiveInt(maxPages, 'maxPages');
    positiveInt(maxResults, 'maxResults');
    const results = [], seen = new Set();
    let offset = 0;
    let partial = false;
    let lowerBound = null;
    let pages = 0;
    // The frozen round this collection reads. Empty until the first response
    // hands one out; an older backend never does and keeps today's behaviour.
    let browseId = '';
    let restarted = false;
    const partialError = () => new PartialResultsError(results, lowerBound);

    while (true) {
      // The budget is only exhausted while the listing is known to continue,
      // so the collected items are a genuine lower bound: keep them.
      if (results.length >= maxResults) throw partialError();
      if (++pages > maxPages) {
        if (partial) throw partialError();
        throw new Error('列表分页超过安全上限，请重试');
      }
      let payload;
      try {
        payload = await api(query(path, {
          ...params, EioBrowseId: browseId, Limit: ALL_PAGE_LIMIT, StartIndex: offset,
        }), fetchOptions);
      } catch (error) {
        const kind = browseKind(error);
        // The round this collection reads is gone. Never continue on a live
        // list: restart the collection once from the first page with a fresh
        // round. The items of the dead round are dropped rather than mixed,
        // because they belong to a different membership/order.
        if (kind && !restarted && (browseId || offset > 0)) {
          restarted = true;
          browseId = ''; offset = 0;
          results.length = 0; seen.clear();
          partial = false; lowerBound = null;
          continue;
        }
        // A second failure (or a rejection that cannot be fixed by restarting)
        // reaches the caller with the kind attached: the page is not a plain
        // load failure and must offer a refresh instead of retrying silently.
        if (kind) error.browseKind = kind;
        throw error;
      }
      // Remember the round so every later page stays inside it.
      if (typeof payload?.EioBrowseId === 'string' && payload.EioBrowseId) {
        browseId = payload.EioBrowseId;
      }
      const incomplete = payload?.EioIncompleteResults === true;
      if (incomplete) partial = true;
      if (payload?.TotalRecordCount != null) lowerBound = payload.TotalRecordCount;

      const batch = items(payload);
      if (!batch.length) {
        if (offset < (payload?.TotalRecordCount ?? 0)) {
          // A short/empty page before the reported lower bound is either an
          // upstream gap or a partial snapshot; always bounded, never silent.
          // A partial prefix already collected stays usable.
          if (incomplete || partial) throw partialError();
          throw new Error('列表分页结果不完整，请重试');
        }
        // An explicitly complete page confirms the listing; a trailing
        // partial response never claims it is complete.
        if (!incomplete) partial = false;
        break;
      }

      let added = 0, truncated = false;
      for (const item of batch) {
        if (seen.has(item.Id)) continue;
        // Check the budget before every push so a page can never overshoot it.
        if (results.length >= maxResults) { truncated = true; break; }
        seen.add(item.Id); results.push(item); added++;
      }
      // Uncollected items remain, so the prefix is only a lower bound.
      if (truncated) throw partialError();
      if (!added) {
        // A repeated page (or a snapshot shift that only yields duplicates)
        // must not spin. Keep the usable prefix for partial callers.
        if (incomplete || partial) throw partialError();
        throw new Error('列表分页未推进，请重试');
      }
      offset += batch.length;
      const total = payload?.TotalRecordCount;
      const atEnd = total != null ? offset >= total : batch.length < ALL_PAGE_LIMIT;
      if (atEnd) {
        if (!incomplete) partial = false;
        break;
      }
    }
    if (partial) throw partialError();
    return results;
  }
  function episodeOrder(a, b) {
    return (a.ParentIndexNumber ?? 0) - (b.ParentIndexNumber ?? 0)
      || (a.IndexNumber ?? 0) - (b.IndexNumber ?? 0) || String(a.Id).localeCompare(String(b.Id));
  }
  // Some upstreams answer 0 for "no default", which is usually the video track.
  // A declared default therefore counts only when it names a listed track of its
  // own type; -1 leaves the choice to the player.
  function defaultAudio(source) {
    const tracks = source?.MediaStreams?.filter(s => s.Type === 'Audio') || [];
    return (tracks.find(s => s.Index === source.DefaultAudioStreamIndex) || tracks.find(s => s.IsDefault) || tracks[0])?.Index ?? -1;
  }
  function defaultSubtitle(source) {
    const tracks = source?.MediaStreams?.filter(s => s.Type === 'Subtitle') || [];
    if (source?.DefaultSubtitleStreamIndex === -1) return -1;
    return (tracks.find(s => s.Index === source.DefaultSubtitleStreamIndex) || tracks.find(s => s.IsDefault))?.Index ?? -1;
  }
  function deviceProfile() {
    // Emby PlaybackInfoRequest / Dlna.DeviceProfile. Identity headers do not
    // change these actual playback capabilities. Output dimensions belong to
    // TranscodingProfile, not undeclared top-level PlaybackInfoRequest fields.
    return { MaxStreamingBitrate: 120000000,
      DirectPlayProfiles: [{ Container: 'mp4,m4v', Type: 'Video', VideoCodec: 'h264,avc', AudioCodec: 'aac,mp3' }],
      TranscodingProfiles: [
        { Container: 'mp4', Type: 'Video', VideoCodec: 'h264', AudioCodec: 'aac', Protocol: 'hls', MaxWidth: 1920, MaxHeight: 1080 },
        { Container: 'ts', Type: 'Video', VideoCodec: 'h264', AudioCodec: 'aac', Protocol: 'hls', MaxWidth: 1920, MaxHeight: 1080 } ],
      CodecProfiles: [], SubtitleProfiles: [{ Format: 'vtt', Method: 'External' }, { Format: 'ass', Method: 'External' }] };
  }
  window.EIOData = { items, query, all, PartialResultsError, episodeOrder, defaultAudio, defaultSubtitle, deviceProfile };
})();
