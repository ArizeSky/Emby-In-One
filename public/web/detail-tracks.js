/* Emby-in-One Web client — detail-page playback selection presentation.
 *
 * Owns how the item detail page presents its version / audio / subtitle
 * choices: compact summary rows, a grouped and searchable picker, the
 * read-only technical summary and the anchoring of floating detail layers.
 *
 * Pure presentation: no network, no auth and no playback meaning. The
 * selection itself stays in app.js (chooseDetailSource / detailAudioIndex /
 * detailSubtitleIndex); this module only reads it and calls the injected
 * setters, so playDetail() and the external-player context are unchanged.
 */
(function () {
  'use strict';

  const LANG_NAMES = {
    zh: '中文', yue: '粤语', en: '英语', ja: '日语', ko: '韩语', fr: '法语', de: '德语',
    es: '西班牙语', it: '意大利语', ru: '俄语', pt: '葡萄牙语', th: '泰语', vi: '越南语',
    ar: '阿拉伯语', hi: '印地语', id: '印尼语', ms: '马来语', nl: '荷兰语', pl: '波兰语',
    tr: '土耳其语', sv: '瑞典语', da: '丹麦语', no: '挪威语', fi: '芬兰语', cs: '捷克语',
    el: '希腊语', he: '希伯来语', hu: '匈牙利语', ro: '罗马尼亚语', uk: '乌克兰语',
  };
  const LANG_ALIASES = {
    chi: 'zh', zho: 'zh', chs: 'zh', cht: 'zh', cmn: 'zh', eng: 'en', jpn: 'ja', kor: 'ko',
    fre: 'fr', fra: 'fr', ger: 'de', deu: 'de', spa: 'es', ita: 'it', rus: 'ru', por: 'pt',
    tha: 'th', vie: 'vi', ara: 'ar', hin: 'hi', ind: 'id', may: 'ms', msa: 'ms', dut: 'nl',
    nld: 'nl', pol: 'pl', tur: 'tr', swe: 'sv', dan: 'da', nor: 'no', nob: 'no', fin: 'fi',
    cze: 'cs', ces: 'cs', gre: 'el', ell: 'el', heb: 'he', hun: 'hu', rum: 'ro', ron: 'ro',
    ukr: 'uk', und: '', unk: '', mis: '', zxx: '',
  };
  const TITLE_HINTS = [
    [/粤|cantonese/i, 'yue'],
    [/中文|简|繁|chinese|\bchs\b|\bcht\b|\bgb\b|\bbig5\b/i, 'zh'],
    [/english/i, 'en'],
    [/日本語|日语|japanese/i, 'ja'],
    [/한국어|韩语|korean/i, 'ko'],
  ];
  const IMAGE_SUBTITLES = /^(pgs|pgssub|hdmv_pgs_subtitle|vobsub|dvdsub|dvd_subtitle|dvb_subtitle|dvbsub)$/i;
  const SEARCH_THRESHOLD = 8;
  const GROUP_THRESHOLD = 4;
  const MAX_GROUPS = 5;
  const POP_MARGIN = 12;

  function text(value) {
    return value == null ? '' : String(value).trim();
  }

  function languageKey(stream) {
    const raw = text(stream && stream.Language).toLowerCase();
    if (raw) {
      const primary = raw.split(/[-_]/)[0];
      const alias = Object.prototype.hasOwnProperty.call(LANG_ALIASES, primary) ? LANG_ALIASES[primary] : primary;
      // 'und' and friends fall through to the title hints below.
      if (alias && alias.length <= 3) return alias;
    }
    const hint = text(stream && stream.Title) + ' ' + text(stream && stream.DisplayTitle) + ' ' + raw;
    for (const [pattern, key] of TITLE_HINTS) if (pattern.test(hint)) return key;
    return '';
  }

  function languageName(key) {
    if (!key) return '未标注语言';
    return LANG_NAMES[key] || key.toUpperCase();
  }

  // The client UI is Chinese, so Chinese tracks always lead; the browser's
  // own languages follow.
  function preferredLanguages(nav) {
    const list = [];
    const langs = nav && Array.isArray(nav.languages) ? nav.languages : [];
    for (const lang of ['zh'].concat(langs, [nav && nav.language])) {
      const key = languageKey({ Language: lang });
      if (key && !list.includes(key)) list.push(key);
    }
    return list;
  }

  function codecLabel(codec) {
    const value = text(codec).toLowerCase();
    if (!value) return '';
    if (value === 'subrip') return 'SRT';
    if (value === 'hdmv_pgs_subtitle' || value === 'pgssub') return 'PGS';
    if (value === 'dvd_subtitle' || value === 'dvdsub') return 'VobSub';
    if (value === 'mov_text') return 'TX3G';
    return value.toUpperCase();
  }

  // Display titles often already name the codec ("English (ASS)"): repeating
  // it in the secondary line is noise.
  function metaWithout(label, parts) {
    const lower = text(label).toLowerCase();
    return parts.filter(part => part && !lower.includes(String(part).toLowerCase())).join(' · ');
  }

  function streamFlags(stream) {
    const flags = [];
    if (stream.IsDefault) flags.push('默认');
    if (stream.IsForced) flags.push('强制');
    if (stream.IsExternal) flags.push('外挂');
    if (stream.IsHearingImpaired) flags.push('SDH');
    if (stream.Type === 'Subtitle' && IMAGE_SUBTITLES.test(text(stream.Codec))) flags.push('图形');
    return flags;
  }

  function resolutionLabel(video) {
    const width = Number(video && video.Width) || 0;
    const height = Number(video && video.Height) || 0;
    if (!width && !height) return '';
    if (width >= 3800 || height >= 2100) return '2160p';
    if (width >= 2500 || height >= 1400) return '1440p';
    if (width >= 1900 || height >= 1000) return '1080p';
    if (width >= 1200 || height >= 700) return '720p';
    return (height || Math.round(width * 9 / 16)) + 'p';
  }

  function rangeLabel(video) {
    const range = text(video && video.VideoRange);
    if (range === 'DOVI') return 'Dolby Vision';
    if (range === 'HDR10' || range === 'HDR10Plus' || range === 'HLG') return range === 'HDR10Plus' ? 'HDR10+' : range;
    return '';
  }

  function formatSize(bytes) {
    const value = Number(bytes) || 0;
    if (value <= 0) return '';
    if (value >= 1e9) return (value / 1e9).toFixed(value >= 1e11 ? 0 : 1) + ' GB';
    return Math.max(1, Math.round(value / 1e6)) + ' MB';
  }

  function formatKbps(bitrate) {
    const value = Number(bitrate) || 0;
    if (value <= 0) return '';
    return value >= 1e6 ? (value / 1e6).toFixed(1) + ' Mbps' : Math.round(value / 1000) + ' kbps';
  }

  function videoOf(source) {
    return (source && Array.isArray(source.MediaStreams) ? source.MediaStreams : []).find(s => s.Type === 'Video') || null;
  }

  function streamsOf(source, type) {
    return (source && Array.isArray(source.MediaStreams) ? source.MediaStreams : []).filter(s => s.Type === type);
  }

  /* Tags shared by every version say nothing about which one to pick, so a
   * multi-version list only keeps the tags that tell versions apart. */
  function distinctTags(sources, tagsOf) {
    const lists = sources.map(src => tagsOf(src) || []);
    if (lists.length < 2) return lists;
    const shared = lists[0].filter(tag => lists.every(list => list.includes(tag)));
    return lists.map(list => list.filter(tag => !shared.includes(tag)));
  }

  function versionItems(sources, deps) {
    const tagLists = distinctTags(sources, src => {
      const video = videoOf(src);
      return [resolutionLabel(video)].concat(deps.mediaSourceTags(src)).filter(Boolean);
    });
    return sources.map((src, index) => ({
      id: src.Id,
      label: text(src.Name) || '默认版本',
      meta: [deps.sourceRate(src), formatSize(src.Size)].filter(Boolean).join(' · '),
      chips: tagLists[index],
      flags: [],
      lang: '',
    }));
  }

  function audioItem(stream, deps) {
    const chips = deps.isAtmos(stream) ? ['Atmos'] : [];
    return {
      id: stream.Index,
      label: deps.audioTrackLabel(stream),
      meta: metaWithout(deps.audioTrackLabel(stream), [codecLabel(stream.Codec), formatKbps(stream.BitRate)]),
      chips,
      flags: streamFlags(stream),
      lang: languageKey(stream),
    };
  }

  function subtitleItem(stream) {
    const lang = languageKey(stream);
    const title = text(stream.Title);
    const display = text(stream.DisplayTitle);
    const label = display || title || languageName(lang);
    return {
      id: stream.Index,
      label,
      meta: metaWithout(label, [title, codecLabel(stream.Codec)]),
      chips: [],
      flags: streamFlags(stream),
      lang,
    };
  }

  function groupByLanguage(items, preferred, fold = true) {
    const groups = new Map();
    for (const item of items) {
      if (!groups.has(item.lang)) groups.set(item.lang, { key: item.lang, label: languageName(item.lang), items: [] });
      groups.get(item.lang).items.push(item);
    }
    const rank = key => {
      const index = preferred.indexOf(key);
      if (index >= 0) return index;
      return key ? preferred.length : preferred.length + 1;
    };
    const sorted = Array.from(groups.values()).sort((a, b) => rank(a.key) - rank(b.key)
      || b.items.length - a.items.length || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
    // Many one-track languages would each cost a header row: fold them into
    // one "other languages" group (labels still name each language).
    const minor = sorted.filter(g => g.key && !preferred.includes(g.key) && g.items.length === 1);
    if (!fold || sorted.length <= MAX_GROUPS || minor.length < 2) return sorted;
    const kept = sorted.filter(g => !minor.includes(g));
    const other = { key: '*', label: '其他语言', items: minor.map(g => g.items[0]) };
    const unknown = kept.findIndex(g => !g.key);
    kept.splice(unknown < 0 ? kept.length : unknown, 0, other);
    return kept;
  }

  function itemMatches(item, groupLabel, query) {
    if (!query) return true;
    const haystack = [item.label, item.meta, groupLabel, item.lang ? languageName(item.lang) : '']
      .concat(item.chips, item.flags).join(' ').toLowerCase();
    return haystack.includes(query);
  }

  function languageSummary(streams) {
    const groups = groupByLanguage(streams.map(subtitleItem), [], false);
    return groups.map(group => {
      const codecs = Array.from(new Set(group.items.map(item => codecLabel(streams.find(s => s.Index === item.id)?.Codec)).filter(Boolean)));
      return group.label + ' ×' + group.items.length + (codecs.length ? '（' + codecs.join('/') + '）' : '');
    });
  }

  /* Read-only technical summary of the selected version. Selection never
   * happens here: it only explains what the picker rows chose. */
  function techRows(source, deps) {
    if (!source) return [];
    const rows = [];
    const overview = [text(source.Container).toUpperCase(), formatSize(source.Size), deps.sourceRate(source)].filter(Boolean);
    if (overview.length) rows.push({ label: '文件', values: [overview.join(' · ')] });
    const videos = streamsOf(source, 'Video').map(v => [
      [codecLabel(v.Codec), text(v.Profile)].filter(Boolean).join(' '),
      v.Width && v.Height ? v.Width + '×' + v.Height : '',
      v.RealFrameRate || v.AverageFrameRate ? Number(v.RealFrameRate || v.AverageFrameRate).toFixed(3).replace(/\.?0+$/, '') + ' fps' : '',
      rangeLabel(v), text(v.BitDepth) ? v.BitDepth + ' bit' : '', formatKbps(v.BitRate),
    ].filter(Boolean).join(' · '));
    if (videos.length) rows.push({ label: '视频', values: videos });
    const audios = streamsOf(source, 'Audio').map(a => {
      const item = audioItem(a, deps);
      return [item.label, item.meta].concat(item.chips, item.flags).filter(Boolean).join(' · ');
    });
    if (audios.length) rows.push({ label: '音频', values: audios });
    const subtitles = streamsOf(source, 'Subtitle');
    if (subtitles.length) rows.push({ label: '字幕', values: languageSummary(subtitles) });
    return rows;
  }

  /* Floating detail layers live under <body> (the main column is a size
   * container, which would capture position:fixed). Desktop anchors them in
   * document coordinates; the phone layout ignores the variables and docks a
   * bottom sheet instead. */
  function anchorStyle(el, width, win) {
    const w = win || (typeof window !== 'undefined' ? window : null);
    if (!el || typeof el.getBoundingClientRect !== 'function' || !w) return {};
    const rect = el.getBoundingClientRect();
    const scrollX = w.scrollX || 0;
    const scrollY = w.scrollY || 0;
    const viewport = w.innerWidth || 0;
    const panel = Math.min(width, Math.max(0, viewport - POP_MARGIN * 2));
    const left = Math.max(POP_MARGIN, Math.min(rect.left, viewport - panel - POP_MARGIN));
    return {
      '--eio-pop-x': Math.round(left + scrollX) + 'px',
      '--eio-pop-y': Math.round(rect.bottom + scrollY + 8) + 'px',
      '--eio-pop-w': Math.round(panel) + 'px',
    };
  }

  function createPicker(deps) {
    const { ref, computed, nextTick } = deps.vue;
    const kind = ref(null);
    const query = ref('');
    const toggled = ref({});
    const style = ref({});
    const el = ref(null);
    let anchorEl = null;
    const preferred = preferredLanguages(deps.navigator);

    const source = computed(() => deps.getSource());
    const sources = computed(() => deps.getSources());
    const audio = computed(() => streamsOf(source.value, 'Audio'));
    const subtitles = computed(() => streamsOf(source.value, 'Subtitle'));

    const rows = computed(() => {
      const src = source.value;
      if (!src) return [];
      const list = [];
      const video = videoOf(src);
      list.push({
        kind: 'version', label: '版本', value: text(src.Name) || '默认版本',
        meta: [resolutionLabel(video), rangeLabel(video), deps.sourceRate(src)].filter(Boolean).join(' · '),
        chips: [], count: sources.value.length, interactive: sources.value.length > 1,
      });
      const selectedAudio = audio.value.find(s => s.Index === deps.getAudioIndex());
      if (audio.value.length) {
        const item = selectedAudio ? audioItem(selectedAudio, deps) : null;
        list.push({
          kind: 'audio', label: '音频', value: item ? item.label : '默认音轨', meta: item ? metaWithout(item.label, [codecLabel(selectedAudio.Codec)]) : '',
          chips: item ? item.chips : [], count: audio.value.length, interactive: audio.value.length > 1,
        });
      }
      const selectedSub = subtitles.value.find(s => s.Index === deps.getSubtitleIndex());
      const subItem = selectedSub ? subtitleItem(selectedSub) : null;
      list.push({
        kind: 'subtitle', label: '字幕',
        value: subtitles.value.length ? (subItem ? subItem.label : '关闭') : '无字幕',
        meta: subItem ? metaWithout(subItem.label, [codecLabel(selectedSub.Codec)]) : '', chips: [],
        count: subtitles.value.length, interactive: subtitles.value.length > 0,
      });
      return list;
    });

    function selectedId(k) {
      if (k === 'version') return deps.getSourceId();
      return k === 'audio' ? deps.getAudioIndex() : deps.getSubtitleIndex();
    }

    function rawItems(k) {
      if (k === 'version') return versionItems(sources.value, deps);
      if (k === 'audio') return audio.value.map(s => audioItem(s, deps));
      return subtitles.value.map(subtitleItem);
    }

    const view = computed(() => {
      const k = kind.value;
      if (!k) return null;
      const items = rawItems(k);
      const current = selectedId(k);
      const q = query.value.trim().toLowerCase();
      const byLanguage = k === 'version' ? [{ key: '', label: '', items }] : groupByLanguage(items, preferred);
      // Short lists stay one flat list; headers only pay off on long ones.
      const grouped = k !== 'version' && byLanguage.length > 1 && items.length > GROUP_THRESHOLD;
      const single = byLanguage.length < 2 || items.length <= SEARCH_THRESHOLD;
      const groups = byLanguage.map(group => {
        const visible = group.items.filter(item => itemMatches(item, group.label, q))
          .map(item => ({ ...item, selected: item.id === current }));
        const id = k + ':' + group.key;
        const automatic = single || preferred.includes(group.key) || visible.some(item => item.selected);
        const expanded = q ? true : (id in toggled.value ? toggled.value[id] : automatic);
        return { id, key: group.key, label: group.label, count: group.items.length, items: visible, expanded };
      }).filter(group => group.items.length);
      return {
        kind: k,
        title: k === 'version' ? '选择版本' : k === 'audio' ? '选择音轨' : '选择字幕',
        total: items.length,
        searchable: items.length > SEARCH_THRESHOLD,
        grouped,
        offSelected: k === 'subtitle' && current === -1,
        groups,
        empty: !groups.length,
      };
    });

    function focusInitial() {
      nextTick(() => {
        const root = el.value;
        if (!root || typeof root.querySelector !== 'function') return;
        const target = root.querySelector('[aria-checked="true"]') || root.querySelector('.eio-pick-option');
        if (target && typeof target.focus === 'function') target.focus({ preventScroll: true });
      });
    }

    function open(k, event) {
      const row = rows.value.find(r => r.kind === k);
      if (!row || !row.interactive) return;
      if (kind.value === k) { close(); return; }
      if (typeof deps.onOpen === 'function') deps.onOpen();
      anchorEl = event && event.currentTarget ? event.currentTarget : null;
      query.value = '';
      toggled.value = {};
      kind.value = k;
      reposition();
      focusInitial();
    }

    function close() {
      const wasOpen = !!kind.value;
      kind.value = null;
      query.value = '';
      if (wasOpen && anchorEl && typeof anchorEl.focus === 'function') {
        try { anchorEl.focus({ preventScroll: true }); } catch (e) { /* detached anchor */ }
      }
      anchorEl = null;
    }

    function reposition() {
      if (kind.value && anchorEl) style.value = anchorStyle(anchorEl, 440);
    }

    function toggleGroup(group) {
      toggled.value = { ...toggled.value, [group.id]: !group.expanded };
    }

    function select(id) {
      const k = kind.value;
      if (k === 'version') deps.chooseSource(id);
      else if (k === 'audio') deps.setAudioIndex(id);
      else if (k === 'subtitle') deps.setSubtitleIndex(id);
      close();
    }

    function techInfo() {
      return techRows(source.value, deps);
    }

    return { kind, query, style, el, rows, view, open, close, reposition, toggleGroup, select, techInfo };
  }

  window.EIODetailTracks = {
    createPicker, anchorStyle, languageKey, languageName, preferredLanguages, distinctTags,
    resolutionLabel, formatSize, techRows, subtitleItem, groupByLanguage,
  };
})();
