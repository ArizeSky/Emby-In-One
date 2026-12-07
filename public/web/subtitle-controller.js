/* Track selection and subtitle clocks for native video and libmedia. */
(function () {
  'use strict';

  const LIMITS = Object.freeze({
    text: 16 * 1024 * 1024,
    pgs: 64 * 1024 * 1024,
    font: 16 * 1024 * 1024,
  });

  // Sentinel index for an imported local file. No MediaStream uses it, and the
  // player maps it back to "no server subtitle track" (-1) for reporting.
  const LOCAL_INDEX = 100000;

  // Frozen strict playback prefix. A URL under it is bound to one playback
  // attempt and authenticates with that attempt's capability, not with the
  // local metadata session.
  const STRICT_PLAYBACK_PREFIX = '/eio/playback/v1/';

  function abortError() {
    return new DOMException('Subtitle cancelled', 'AbortError');
  }

  function budgetError(limit) {
    const error = new Error('字幕文件过大（超过 ' + Math.round(limit / 1048576) + ' MiB）');
    error.name = 'SubtitleBudgetError';
    return error;
  }

  function decodeText(bytes) {
    if (typeof TextDecoder === 'function') return new TextDecoder().decode(bytes);
    let text = '';
    for (let offset = 0; offset < bytes.length; offset += 8192) {
      text += String.fromCharCode.apply(null, bytes.subarray(offset, offset + 8192));
    }
    return text;
  }

  function utf8Length(text) {
    let bytes = 0;
    for (const character of text) {
      const code = character.codePointAt(0);
      bytes += code < 0x80 ? 1 : code < 0x800 ? 2 : code < 0x10000 ? 3 : 4;
    }
    return bytes;
  }

  // Stream with a hard budget instead of trusting Content-Length. Unknown
  // lengths and lying headers both stop at the same limit.
  async function readLimited(response, limit, options = {}) {
    const mode = options.mode || 'text';
    const signal = options.signal;
    const declared = Number(response.headers?.get?.('Content-Length')
      ?? response.headers?.['content-length']);
    if (Number.isFinite(declared) && declared > limit) {
      try { await response.body?.cancel?.(); } catch (error) { /* body may already be locked */ }
      throw budgetError(limit);
    }
    if (response.body && typeof response.body.getReader === 'function') {
      const reader = response.body.getReader();
      const chunks = [];
      let total = 0;
      let onAbort;
      const aborted = signal ? new Promise((_, reject) => {
        onAbort = () => reject(abortError());
        if (signal.aborted) onAbort();
        else signal.addEventListener('abort', onAbort, { once: true });
      }) : null;
      try {
        for (;;) {
          const read = reader.read();
          const result = aborted ? await Promise.race([read, aborted]) : await read;
          if (result.done) break;
          const chunk = result.value;
          total += chunk.byteLength;
          if (total > limit) {
            const error = budgetError(limit);
            try { await reader.cancel(error); } catch (cancelError) { /* best effort */ }
            throw error;
          }
          chunks.push(chunk);
        }
      } catch (error) {
        if (error?.name === 'AbortError' || error?.name === 'SubtitleBudgetError') {
          try { await reader.cancel(error); } catch (cancelError) { /* best effort */ }
        }
        throw error;
      } finally {
        if (onAbort) signal.removeEventListener('abort', onAbort);
      }
      const bytes = new Uint8Array(total);
      let offset = 0;
      for (const chunk of chunks) { bytes.set(chunk, offset); offset += chunk.byteLength; }
      return mode === 'text' ? decodeText(bytes) : bytes;
    }
    // Only non-streaming test doubles reach this branch. Production fetch
    // responses expose a body, so they never buffer an unknown length first.
    if (mode === 'text') {
      const text = await response.text();
      if (utf8Length(text) > limit) throw budgetError(limit);
      return text;
    }
    const data = new Uint8Array(await response.arrayBuffer());
    if (data.byteLength > limit) throw budgetError(limit);
    return data;
  }

  window.EIOReadLimited = readLimited;
  window.EIO_SUBTITLE_LIMITS = LIMITS;

  let assFont;
  async function fetchSubtitle(url, limit, mode, signal) {
    const response = await fetch(url, { signal });
    if (!response.ok) throw new Error('字幕资源加载失败（HTTP ' + response.status + '）');
    return readLimited(response, limit, { mode, signal });
  }

  function loadAssFont() {
    if (!assFont) {
      const controller = new AbortController();
      const timeout = setTimeout(() => controller.abort(), 20000);
      assFont = fetchSubtitle('/web/vendor/web/NotoSansSC-Regular.otf', LIMITS.font, 'bytes', controller.signal)
        .catch(error => { assFont = null; throw error; })
        .finally(() => clearTimeout(timeout));
    }
    return assFont;
  }

  async function untilAbort(pending, signal) {
    let onAbort;
    const aborted = new Promise((_, reject) => {
      onAbort = () => reject(abortError());
      if (signal.aborted) onAbort();
      else signal.addEventListener('abort', onAbort, { once: true });
    });
    try { return await Promise.race([pending, aborted]); }
    finally { signal.removeEventListener('abort', onAbort); }
  }

  function parseTime(value) {
    return value.replace(',', '.').split(':').reduce((total, part) => total * 60 + Number(part), 0);
  }

  function parseCues(text) {
    const cues = [];
    let decoder;
    for (const block of text.replace(/\r/g, '').split(/\n\s*\n/)) {
      const lines = block.split('\n');
      const timing = lines.findIndex(line => line.includes('-->'));
      if (timing < 0) continue;
      const times = lines[timing].match(/([\d:. ,]+)\s*-->\s*([\d:.,]+)/);
      if (!times) continue;
      let cueText = lines.slice(timing + 1).join('\n').replace(/<[^>]*>/g, '');
      if (cueText.includes('&')) {
        decoder ||= document.createElement('textarea');
        decoder.innerHTML = cueText;
        cueText = decoder.value;
      }
      cues.push({ start: parseTime(times[1].trim()), end: parseTime(times[2]), text: cueText });
    }
    return cues;
  }

  class EIOSubtitles {
    constructor(player) {
      this.player = player;
      this.serial = 0;
      this.delay = 0;
      this.local = null;
      this._resize = new ResizeObserver(() => this.resize());
      this._resize.observe(player.container);
    }

    clear() {
      this.serial++;
      this.abort?.abort();
      this._unlinkSignal?.();
      this._unlinkSignal = null;
      this.jassub?.destroy();
      this.pgs?.destroy();
      this.layer?.remove();
      this.jassub = this.pgs = this.layer = this.cues = null;
      this.local = null;
      this.player.container?.classList?.remove('eio-sub-plain');
      this.text = '';
      this.player.core?.setSubtitleEnable(false);
    }

    // Positive seconds delay the subtitle (it is rendered as if the video were
    // that much earlier). libmedia's embedded renderer owns its own clock, so
    // it gets the same value through the vendor delay setter.
    setDelay(seconds) {
      const value = Math.max(-10, Math.min(10, Math.round((Number(seconds) || 0) * 10) / 10));
      if (this.delay === value) return value;
      this.delay = value;
      this._applyCoreDelay();
      // Refresh immediately: a paused player emits no time event, and an
      // adjustment must still be reflected at the current position.
      this.render(this.player.positionTicks / 10000000);
      return value;
    }

    _applyCoreDelay() {
      const core = this.player.core;
      if (typeof core?.setSubtitleDelay === 'function') core.setSubtitleDelay(Math.round(this.delay * 1000));
    }

    _url(track, ext) {
      const { item, mediaSource } = this.player;
      let path = track.DeliveryUrl;
      const attempt = this.player.eioAttempt;
      if (!path) {
        const resource = `/Videos/${encodeURIComponent(item.Id)}/${encodeURIComponent(mediaSource.Id)}/Subtitles/${track.Index}/Stream.${ext}`;
        if (attempt) {
          path = `/eio/playback/v1/${encodeURIComponent(attempt.attemptId)}${resource}?api_key=${encodeURIComponent(attempt.token)}`;
        } else if (mediaSource.EioAttemptId) {
          throw new Error('严格字幕缺少播放尝试，已拒绝旧版路径');
        } else { path = resource; }
      }
      if (attempt) path = window.EIOPlaybackIdentity.strictResourceUrl(attempt, path);
      const url = new URL(path, location.origin);
      // All subtitle URLs stay on the authenticated proxy.
      if (url.origin !== location.origin) throw new Error('字幕地址未经过代理');
      // A strict playback URL already carries the attempt-bound playback
      // capability in api_key. Replacing it with the local metadata token would
      // break the attempt identity, so a strict-prefixed URL keeps its own
      // credential (and fails visibly if the server sent none).
      if (url.pathname.startsWith(STRICT_PLAYBACK_PREFIX)) {
        if (!url.searchParams.get('api_key')) throw new Error('严格字幕地址缺少播放能力凭据');
      } else {
        url.searchParams.set('api_key', localStorage.getItem('eio_token') || '');
      }
      url.searchParams.set('MediaSourceId', mediaSource.Id);
      return url.href;
    }

    _linkSignal(external) {
      const controller = new AbortController();
      this.abort = controller;
      let onAbort = null;
      if (external) {
        onAbort = () => controller.abort();
        if (external.aborted) onAbort();
        else external.addEventListener('abort', onAbort, { once: true });
      }
      // The unlink belongs to this request only. A superseded select may
      // settle after a newer one installed its listener; it must remove its
      // own listener and leave the newer one attached.
      const unlink = () => {
        if (!onAbort) return;
        external.removeEventListener('abort', onAbort);
        onAbort = null;
      };
      this._unlinkSignal = unlink;
      return { signal: controller.signal, unlink };
    }

    async select(index, options = {}) {
      this.clear();
      if (index < 0) return true;
      if (this.player._destroyed) throw abortError();
      const local = index === LOCAL_INDEX;
      const track = local
        ? { Index: LOCAL_INDEX, Codec: options.format || '', IsExternal: true }
        : this.player.mediaSource.MediaStreams?.find(s => s.Type === 'Subtitle' && s.Index === index);
      if (!track) return false;
      const serial = this.serial;
      const { signal, unlink } = this._linkSignal(options.signal);
      try {
        const core = this.player.core;
        const codec = (track.Codec || '').toLowerCase();
        const isHls = typeof core?.isHls === 'function' ? core.isHls() : !!core?.isHls;
        const stream = !local && core && !isHls && !track.IsExternal
          && core.getStreams().find(s => s.mediaType?.toLowerCase() === 'subtitle' && s.index === index);
        if (stream && !['pgs', 'pgssub', 'hdmv_pgs_subtitle'].includes(codec)) {
          if (core.getSelectedSubtitleStreamId() !== stream.id) await core.selectSubtitle(stream.id);
          if (serial !== this.serial || this.player._destroyed) return false;
          core.setSubtitleEnable(true);
          this._applyCoreDelay();
          // libmedia renders embedded plain text itself; the marker makes the
          // style variables apply to that renderer only, never to ASS/SSA.
          if (!['ass', 'ssa'].includes(codec)) this.player.container?.classList?.add('eio-sub-plain');
          // Embedded cues may have been consumed while subtitles were disabled.
          // Repositioning goes through the same engine queue as user seeks and
          // reads the current position only when the job executes.
          const refresh = async () => {
            if (serial !== this.serial || this.player._destroyed) return;
            const current = this.player.core;
            if (!current) return;
            const now = current.currentTime;
            if (now != null && Number(now) > 0) await current.seek(now);
          };
          if (typeof this.player._coordinateSeek === 'function') {
            await this.player._coordinateSeek(refresh, { timeout: 8000, label: 'subtitle-seek' });
          } else {
            await refresh();
          }
          return serial === this.serial && !this.player._destroyed;
        }
        if (['pgs', 'pgssub', 'hdmv_pgs_subtitle'].includes(codec)) {
          this.layer = this._canvas();
          this.pgs = new EIOPGSRenderer(this.layer);
          await this.pgs.load(this._url(track, 'sup'), signal);
        } else {
          const ass = codec === 'ass' || codec === 'ssa';
          const text = local
            ? options.fileText
            : fetchSubtitle(this._url(track, ass ? 'ass' : 'vtt'), LIMITS.text, 'text', signal);
          const [content, font] = ass
            ? await untilAbort(Promise.all([text, loadAssFont(), window.EIOPlayerAssets?.ass()]), signal)
            : [await text];
          if (signal.aborted || serial !== this.serial || this.player._destroyed) return false;
          if (ass) {
            // Native video and HLS external ASS use the existing libass canvas clock.
            this.layer = this._canvas();
            this.jassub = new JASSUB({ canvas: this.layer, subContent: content,
              workerUrl: '/web/vendor/web/jassub-worker.js?v=20260930', wasmUrl: '/web/vendor/web/jassub-worker.wasm?v=1.7.17',
              modernWasmUrl: '/web/vendor/web/jassub-worker-modern.wasm?v=1.7.17',
              fallbackFont: 'Noto Sans SC',
              fonts: [font], availableFonts: {},
              targetFps: 24, libassMemoryLimit: 32 * 1024 * 1024, libassGlyphLimit: 16 * 1024 * 1024,
              onDemandRender: false, offscreenRender: false, useLocalFonts: false });
            const renderer = this.jassub;
            renderer.addEventListener('error', () => {
              if (serial === this.serial) this.player._emitState({ subtitleError: 'ASS 字幕渲染失败' });
            });
            this.resize();
          } else {
            this.cues = parseCues(content);
            if (local && !this.cues.length) throw new Error('字幕文件没有可用的字幕行');
            this.layer = document.createElement('div');
            this.layer.className = 'player-subtitle-text';
            this.player.container.append(this.layer);
          }
        }
        if (signal.aborted || serial !== this.serial || this.player._destroyed) return false;
        if (local) this.local = { name: options.name || '本地字幕' };
        const seconds = this.player.positionTicks / 10000000;
        if (this.pgs) this.pgs.render(Math.max(0, seconds - this.delay));
        else this.render(seconds);
        return true;
      } catch (error) {
        if (serial !== this.serial) return false;
        this.clear();
        throw error;
      } finally {
        unlink();
        // Only clear the shared field when it still points at this request;
        // a newer select may already own it.
        if (this._unlinkSignal === unlink) this._unlinkSignal = null;
      }
    }

    _canvas() {
      const canvas = document.createElement('canvas');
      canvas.className = 'absolute inset-0 w-full h-full pointer-events-none';
      canvas.style.zIndex = '10';
      this.player.container.append(canvas);
      return canvas;
    }

    resize() {
      if (this.pgs) {
        this.pgs.invalidateSize();
        this.render(this.player.positionTicks / 10000000);
      }
      if (!this.jassub || !this.layer) return;
      const video = this.player.mediaSource.MediaStreams?.find(s => s.Type === 'Video');
      const host = this.player.container;
      const ratio = (video?.Width || 16) / (video?.Height || 9);
      const width = Math.min(host.clientWidth, host.clientHeight * ratio);
      const height = width / ratio;
      this.layer.style.width = width + 'px';
      this.layer.style.height = height + 'px';
      this.jassub.resize(width, height, (host.clientHeight - height) / 2, (host.clientWidth - width) / 2,
        !this.player.playing);
    }

    render(seconds) {
      // Every text/PGS/ASS layer shares this shifted clock: a positive delay
      // means the subtitle is shown later, so the cue lookup looks backwards.
      const time = Math.max(0, seconds - this.delay);
      try { this.pgs?.render(time); }
      catch (error) {
        this.clear();
        this.player._subtitleStateKnown = false;
        this.player._emitState({ subtitleError: '字幕渲染失败：' + error.message });
      }
      this.jassub?.setCurrentTime(!this.player.playing, time, 1);
      if (this.cues && this.layer) {
        const text = this.cues.filter(cue => cue.start <= time && time < cue.end)
          .map(cue => cue.text).join('\n');
        if (text !== this.text) this.layer.textContent = this.text = text;
      }
    }

    destroy() { this.clear(); this._resize.disconnect(); }
  }

  EIOSubtitles.LOCAL_INDEX = LOCAL_INDEX;
  window.EIOSubtitles = EIOSubtitles;
})();
