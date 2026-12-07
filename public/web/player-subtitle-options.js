/* Player subtitle options: timeline offset, plain-text styling and local import.
 *
 * The offset is session state (it belongs to the current video timeline); the
 * text style is a per-browser preference. The four CSS variables are written on
 * the player container and read only by plain-text renderers: ASS/SSA author
 * styles and PGS bitmaps keep their own rendering untouched.
 */
(function (root, factory) {
  'use strict';
  const api = factory(root);
  if (typeof module === 'object' && module.exports) module.exports = api;
  else root.EIOPlayerSubtitleOptions = api;
})(typeof window === 'undefined' ? globalThis : window, function (browser) {
  'use strict';

  const STYLE_KEY = 'eio_player_subtitle_style';
  const LOCAL_INDEX = browser.EIOSubtitles?.LOCAL_INDEX ?? 100000;
  const DELAY_LIMIT = 10;
  const FORMATS = ['srt', 'vtt', 'ass', 'ssa'];
  const SIZES = { small: 0.85, medium: 1, large: 1.2, xlarge: 1.45 };
  const COLORS = { white: '#ffffff', yellow: '#ffe066', cyan: '#7dd3fc' };
  const BACKGROUNDS = [0, 0.45, 0.75];
  const POSITIONS = { low: '4%', mid: '9%', high: '15%' };
  const DEFAULTS = { size: 'medium', color: 'white', bg: 0.45, bottom: 'mid' };
  const OPTIONS = {
    size: [{ value: 'small', label: '小' }, { value: 'medium', label: '中' },
      { value: 'large', label: '大' }, { value: 'xlarge', label: '特大' }],
    color: [{ value: 'white', label: '白' }, { value: 'yellow', label: '黄' }, { value: 'cyan', label: '青' }],
    bg: [{ value: 0, label: '无' }, { value: 0.45, label: '半透明' }, { value: 0.75, label: '深' }],
    bottom: [{ value: 'low', label: '低' }, { value: 'mid', label: '中' }, { value: 'high', label: '高' }],
  };

  function readStyle(storage) {
    const style = { ...DEFAULTS };
    try {
      const saved = JSON.parse(storage?.get?.(STYLE_KEY) || 'null');
      if (!saved || typeof saved !== 'object') return style;
      if (SIZES[saved.size]) style.size = saved.size;
      if (COLORS[saved.color]) style.color = saved.color;
      if (BACKGROUNDS.includes(saved.bg)) style.bg = saved.bg;
      if (POSITIONS[saved.bottom]) style.bottom = saved.bottom;
    } catch (error) { /* A malformed preference keeps the defaults. */ }
    return style;
  }

  // Container variables are the only styling channel: the player owns its
  // layers, so no element class or inline text style is rewritten here.
  function setHostVars(container, style) {
    const css = container?.style;
    if (!css?.setProperty) return;
    css.setProperty('--eio-sub-size', String(SIZES[style.size] ?? 1));
    css.setProperty('--eio-sub-color', COLORS[style.color] ?? COLORS.white);
    css.setProperty('--eio-sub-bg', style.bg > 0 ? 'rgba(0, 0, 0, ' + style.bg + ')' : 'transparent');
    css.setProperty('--eio-sub-bottom', POSITIONS[style.bottom] ?? POSITIONS.mid);
  }

  function create({ reactive = value => value, storage = null, applyHostVars = setHostVars } = {}) {
    const view = reactive({ delay: 0, style: readStyle(storage), localName: '' });
    let subtitles = null;
    let player = null;

    function persist() {
      try { storage?.set?.(STYLE_KEY, JSON.stringify(view.style)); } catch (error) { /* Storage is optional. */ }
    }

    function apply() { applyHostVars(player?.container || null, view.style); }

    function setDelay(seconds) {
      view.delay = Math.max(-DELAY_LIMIT, Math.min(DELAY_LIMIT, Math.round((Number(seconds) || 0) * 10) / 10));
      subtitles?.setDelay?.(view.delay);
      return view.delay;
    }

    function adjustDelay(delta) { return setDelay(view.delay + (Number(delta) || 0)); }
    function resetDelay() { return setDelay(0); }

    function setStyle(patch = {}) {
      if (SIZES[patch.size]) view.style.size = patch.size;
      if (COLORS[patch.color]) view.style.color = patch.color;
      if (patch.bg !== undefined && BACKGROUNDS.includes(Number(patch.bg))) view.style.bg = Number(patch.bg);
      if (POSITIONS[patch.bottom]) view.style.bottom = patch.bottom;
      persist();
      apply();
    }

    function resetStyle() { view.style = { ...DEFAULTS }; persist(); apply(); }

    function clearLocal() { view.localName = ''; }

    // The offset and the style survive an engine rebuild, so the binding is
    // idempotent and only acts when the player/subtitle pair really changed.
    function bind(next, owner) {
      if (!next || (next === subtitles && owner === player)) return;
      subtitles = next;
      player = owner || player;
      apply();
      subtitles.setDelay?.(view.delay);
    }

    // A local file never leaves the browser: the text is read with File.text()
    // and selected through the same serialized track path as a server track.
    async function importLocal(file) {
      const name = file?.name || '';
      const match = /\.([a-z0-9]+)$/i.exec(name);
      const format = match ? match[1].toLowerCase() : '';
      if (!FORMATS.includes(format)) throw new Error('仅支持 SRT、VTT、ASS 或 SSA 字幕');
      const limit = browser.EIO_SUBTITLE_LIMITS?.text || 16 * 1024 * 1024;
      if (Number(file?.size) > limit) throw new Error('字幕文件过大（超过 ' + Math.round(limit / 1048576) + ' MiB）');
      if (!player || !subtitles) throw new Error('播放器尚未就绪');
      const fileText = await file.text();
      if (!fileText.trim()) throw new Error('字幕文件为空');
      if (await player.selectSubtitle(LOCAL_INDEX, { fileText, format, name }) !== true) {
        throw new Error('字幕无法解析或渲染');
      }
      view.localName = name;
      return true;
    }

    function removeLocal() {
      if (!view.localName) return;
      clearLocal();
      if (!subtitles?.local) return;
      Promise.resolve(player.selectSubtitle(-1)).catch(() => {});
    }

    return {
      view, options: OPTIONS, setDelay, adjustDelay, resetDelay, setStyle, resetStyle,
      clearLocal, removeLocal, bind, importLocal,
    };
  }

  return { create, LOCAL_INDEX, applyHostVars: setHostVars, DEFAULT_STYLE: DEFAULTS };
});
