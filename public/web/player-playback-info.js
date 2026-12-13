/*!
 * EIO playback information view model (UMD).
 *
 * Exposed as `window.EIOPlayerPlaybackInfo` (or `globalThis` outside a browser)
 * and as `module.exports`. One frozen factory creates the panel's pure view
 * model: the engine trace emitted by `player-libmedia.js` and the selected
 * version / confirmed track indices forwarded by `playback-session.js` are
 * normalized into safe display values. No DOM, no timer, no fetch, no storage,
 * no worker and no authorization URL is read here.
 *
 * Rules enforced here (see docs/web-handoff-client-compatibility-and-playback-info-plan.md §C1):
 *  - two independent groups. `transport` is `unknown / original /
 *    compatibility`, derived only from the URL branch of the load that actually
 *    succeeded. `engine` is `unknown / native / libmedia-mse /
 *    libmedia-decoder`, derived from the engine that actually loaded (libmedia
 *    uses its confirmed `isMSE()`). A `SupportsDirectPlay` flag, a URL name or a
 *    native `<video>` element never proves the server skipped repackaging;
 *  - source metadata (`Name`, `EioServerName`, `Container`, `Bitrate`, the
 *    allowlisted `MediaStreams` fields) is always reported with `source`
 *    provenance. Only the engine may confirm something else: native
 *    `videoWidth / videoHeight` and libmedia's decoded size. Codec, HDR and
 *    source bitrate stay source-labelled even on a compatibility stream whose
 *    output metadata the current engine cannot prove;
 *  - the current audio/subtitle track is resolved with the confirmed
 *    `AudioStreamIndex / SubtitleStreamIndex` only, so a requested index is
 *    never shown as applied;
 *  - early states may only say "attempting": `transport / engine / reason` stay
 *    unknown until the engine confirms the successful attempt. A fallback shows
 *    a compatibility stream only after that attempt succeeded;
 *  - `reason` uses the finite `user-request / engine-start-failed /
 *    engine-runtime-failed` vocabulary. Upstream transcode reasons are accepted
 *    only as structured members of an allowlist: an unknown string, source URL
 *    or raw error text is dropped, and no reason at all renders as the em dash;
 *  - dual cache uses the lightweight `getEioDualCacheActive()` facts captured by
 *    the engine at its commit point. A confirmed native/decoder engine, HLS, or
 *    a non-candidate path is "not applicable"; an active configuration is
 *    "active"; a page configuration that explicitly disabled it is "disabled";
 *    a requested feature whose interface is missing or whose empty answer cannot
 *    be explained stays "unknown". The full snapshot is never polled;
 *  - the start-up trace row is a closed stage vocabulary (detail / negotiate / cleanup /
 *    load / play / firstFrame / confirmed / fallback) plus integer milliseconds
 *    from `EIOPlayerStartupTrace`; URLs, item ids and error text never enter it;
 *  - every generation gate lives here too: a sample from an older engine
 *    generation is dropped whole and a newer generation first discards the
 *    previous engine's confirmed values, so an old source never receives the
 *    new source's status.
 */
(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = api;
  }
  if (root && typeof root === 'object') {
    root.EIOPlayerPlaybackInfo = api;
  }
}(
  typeof window !== 'undefined'
    ? window
    : (typeof globalThis !== 'undefined' ? globalThis : (typeof self !== 'undefined' ? self : this)),
  function () {
    'use strict';

    var UNKNOWN_TEXT = '\u2014';
    var MAX_NAME = 80;
    var MAX_SERVER = 40;
    var MAX_TOKEN = 24;
    var MAX_CODEC = 24;
    var MAX_BUFFER_TEXT = 32;
    var MAX_UPSTREAM_REASONS = 3;
    var MAX_STREAM_INDEX = 100000;
    var MAX_DIMENSION = 20000;
    var MAX_STARTUP_MS = 600000;
    var MAX_STARTUP_ENTRIES = 8;
    var MAX_STARTUP_ITEMS = 7;

    var TRANSPORTS = Object.freeze(['unknown', 'original', 'compatibility']);
    var ENGINES = Object.freeze(['unknown', 'native', 'libmedia-mse', 'libmedia-decoder']);
    var REASONS = Object.freeze(['unknown', 'user-request', 'engine-start-failed', 'engine-runtime-failed']);
    var DUAL_CACHE = Object.freeze(['unknown', 'active', 'disabled', 'not-applicable']);
    var STARTUP_STAGES = Object.freeze({
      detail: '详情', negotiate: '协商', cleanup: '释放', load: '加载', play: '起播',
      firstFrame: '首帧', confirmed: '确认', fallback: '回退',
    });
    var UPSTREAM_REASONS = Object.freeze([
      'ContainerNotSupported', 'VideoCodecNotSupported', 'AudioCodecNotSupported',
      'AudioBitrateNotSupported', 'VideoBitrateNotSupported', 'AudioChannelsNotSupported',
      'VideoResolutionNotSupported', 'VideoProfileNotSupported', 'VideoLevelNotSupported',
      'AudioProfileNotSupported', 'AudioSampleRateNotSupported', 'VideoFramerateNotSupported',
      'VideoBitDepthNotSupported', 'VideoRangeTypeNotSupported',
    ]);

    var TRANSPORT_TEXT = Object.freeze({
      unknown: '待确认',
      original: '原源',
      compatibility: '兼容流',
    });
    var ENGINE_TEXT = Object.freeze({
      unknown: '待确认',
      native: '原生视频',
      'libmedia-mse': '本地 MSE',
      'libmedia-decoder': '本地直解',
    });
    var REASON_TEXT = Object.freeze({
      unknown: UNKNOWN_TEXT,
      'user-request': '用户选择兼容播放',
      'engine-start-failed': '引擎启动失败后自动切换',
      'engine-runtime-failed': '引擎运行失败后自动切换',
    });
    var DUAL_CACHE_TEXT = Object.freeze({
      unknown: UNKNOWN_TEXT,
      active: '启用',
      disabled: '关闭',
      'not-applicable': '不适用',
      declined: '未启用（该媒体不在严格计账范围内）',
    });
    var UPSTREAM_REASON_TEXT = Object.freeze({
      ContainerNotSupported: '容器不支持',
      VideoCodecNotSupported: '视频编码不支持',
      AudioCodecNotSupported: '音频编码不支持',
      AudioBitrateNotSupported: '音频码率不支持',
      VideoBitrateNotSupported: '视频码率不支持',
      AudioChannelsNotSupported: '声道数不支持',
      VideoResolutionNotSupported: '分辨率不支持',
      VideoProfileNotSupported: '视频档次不支持',
      VideoLevelNotSupported: '视频等级不支持',
      AudioProfileNotSupported: '音频档次不支持',
      AudioSampleRateNotSupported: '音频采样率不支持',
      VideoFramerateNotSupported: '帧率不支持',
      VideoBitDepthNotSupported: '位深不支持',
      VideoRangeTypeNotSupported: 'HDR 类型不支持',
    });
    var CODEC_TEXT = Object.freeze({
      h264: 'H.264', avc: 'H.264', hevc: 'HEVC', h265: 'HEVC', av1: 'AV1',
      vp8: 'VP8', vp9: 'VP9', mpeg2: 'MPEG-2', mpeg4: 'MPEG-4',
      aac: 'AAC', ac3: 'AC3', eac3: 'EAC3', dts: 'DTS', truehd: 'TrueHD',
      flac: 'FLAC', opus: 'Opus', mp3: 'MP3', vorbis: 'Vorbis', pcm: 'PCM',
      subrip: 'SubRip', srt: 'SRT', ass: 'ASS', ssa: 'SSA', mov_text: 'MOV Text',
      webvtt: 'WebVTT', vtt: 'WebVTT', pgssub: 'PGS', dvdsub: 'DVD Sub',
    });
    var HDR_TEXT = Object.freeze({
      HDR10: 'HDR10',
      'HDR10+': 'HDR10+',
      HDR10PLUS: 'HDR10+',
      HLG: 'HLG',
      HDR: 'HDR',
      DOVI: 'Dolby Vision',
      DOLBYVISION: 'Dolby Vision',
      SDR: 'SDR',
    });

    function isNumber(value) {
      return typeof value === 'number' && Number.isFinite(value);
    }

    function has(object, key) {
      return Object.prototype.hasOwnProperty.call(object, key);
    }

    function readEpoch(value) {
      return Number.isSafeInteger(value) && value >= 0 ? value : null;
    }

    function readPositiveInteger(value, max) {
      return Number.isSafeInteger(value) && value > 0 && value <= max ? value : null;
    }

    function readMilliseconds(value) {
      return typeof value === 'number' && Number.isFinite(value) && value >= 0 && value <= MAX_STARTUP_MS
        ? Math.round(value) : null;
    }

    // Display text never carries control characters or an unbounded upstream
    // string. This is presentation only: nothing here is ever sent anywhere.
    function readText(value, max) {
      if (typeof value !== 'string') return null;
      var text = value.replace(/[\u0000-\u001f\u007f]/g, '').trim();
      if (!text) return null;
      return text.length > max ? text.slice(0, max) : text;
    }

    // Short ASCII tokens: codecs, containers, languages and HDR names. A value
    // matching the token shape but unknown to the label map is still source
    // metadata, so it is shown verbatim; anything else is unknown.
    function readToken(value, max) {
      if (typeof value !== 'string') return null;
      var text = value.trim();
      return text.length > 0 && text.length <= max && /^[A-Za-z0-9][A-Za-z0-9._+-]*$/.test(text)
        ? text : null;
    }

    function codecText(value) {
      var token = readToken(value, MAX_CODEC);
      if (!token) return UNKNOWN_TEXT;
      var known = CODEC_TEXT[token.toLowerCase()];
      return known || token;
    }

    function projectStream(stream) {
      if (!stream || typeof stream !== 'object') return null;
      var type = stream.Type === 'Video' || stream.Type === 'Audio' || stream.Type === 'Subtitle'
        ? stream.Type : null;
      if (!type) return null;
      return {
        type: type,
        index: Number.isSafeInteger(stream.Index) ? stream.Index : null,
        codec: readToken(stream.Codec, MAX_CODEC),
        language: readToken(stream.Language, 16),
        displayTitle: readText(stream.DisplayTitle, MAX_NAME),
        title: readText(stream.Title, MAX_NAME),
        channels: readPositiveInteger(stream.Channels, 64),
        width: readPositiveInteger(stream.Width, MAX_DIMENSION),
        height: readPositiveInteger(stream.Height, MAX_DIMENSION),
        videoRange: readToken(stream.VideoRange, 16),
      };
    }

    // Copies the allowlisted fields of one selected MediaSource. The raw object
    // (URLs, headers, capabilities, subtitles delivery URLs, diagnostics) is
    // never retained or exposed: only these primitives leave this function.
    function projectVersion(mediaSource) {
      if (!mediaSource || typeof mediaSource !== 'object') return null;
      var streams = Array.isArray(mediaSource.MediaStreams) ? mediaSource.MediaStreams : [];
      var video = null;
      var audio = [];
      var subtitles = [];
      for (var index = 0; index < streams.length; index += 1) {
        var projected = projectStream(streams[index]);
        if (!projected) continue;
        if (projected.type === 'Video') {
          if (!video) video = projected;
        } else if (projected.type === 'Audio') {
          audio.push(projected);
        } else {
          subtitles.push(projected);
        }
      }
      var container = readToken(mediaSource.Container, MAX_TOKEN);
      return {
        name: readText(mediaSource.Name, MAX_NAME),
        serverName: readText(mediaSource.EioServerName, MAX_SERVER),
        container: container ? container.toUpperCase() : null,
        bitrate: isNumber(mediaSource.Bitrate) && mediaSource.Bitrate > 0
          ? Math.round(mediaSource.Bitrate) : null,
        video: video,
        audio: audio,
        subtitles: subtitles,
      };
    }

    function normalizeDualCacheFacts(value) {
      if (!value || typeof value !== 'object') return null;
      return {
        requested: value.requested === true,
        api: value.api === 'available' ? 'available' : 'missing',
        candidate: typeof value.candidate === 'boolean' ? value.candidate : null,
        active: typeof value.active === 'boolean' ? value.active : null,
        declined: value.declined === true,
        planReason: typeof value.planReason === 'string' && /^[a-z0-9][a-z0-9-]{0,63}$/.test(value.planReason)
          ? value.planReason : null,
      };
    }

    function normalizeReason(value) {
      return value === 'user-request' || value === 'engine-start-failed'
        || value === 'engine-runtime-failed' ? value : 'unknown';
    }

    function normalizeUpstreamReasons(value) {
      var list = [];
      if (!Array.isArray(value)) return Object.freeze(list);
      for (var index = 0; index < value.length && list.length < MAX_UPSTREAM_REASONS; index += 1) {
        var reason = value[index];
        // Structured allowlist members only. A URL, a free-form error string or
        // any other upstream text is dropped before it can reach a panel.
        if (typeof reason === 'string' && UPSTREAM_REASONS.indexOf(reason) >= 0
            && list.indexOf(reason) < 0) {
          list.push(reason);
        }
      }
      return Object.freeze(list);
    }

    function normalizeEngineSample(raw) {
      if (!raw || typeof raw !== 'object') return null;
      var phase = raw.phase === 'attempting' || raw.phase === 'confirmed' ? raw.phase : 'idle';
      var branch = raw.branch === 'original' || raw.branch === 'compatibility'
        ? raw.branch : 'unknown';
      var engineKind = raw.engineKind === 'native' || raw.engineKind === 'libmedia'
        ? raw.engineKind : 'unknown';
      var width = readPositiveInteger(raw.width, MAX_DIMENSION);
      var height = readPositiveInteger(raw.height, MAX_DIMENSION);
      return {
        generation: readEpoch(raw.generation),
        phase: phase,
        branch: branch,
        engineKind: engineKind,
        mse: typeof raw.mse === 'boolean' ? raw.mse : null,
        hls: typeof raw.hls === 'boolean' ? raw.hls : null,
        width: width && height ? width : null,
        height: width && height ? height : null,
        dualCacheFacts: normalizeDualCacheFacts(raw.dualCache),
        reason: normalizeReason(raw.reason),
      };
    }

    // The startup trace sample is a closed stage vocabulary plus integer
    // milliseconds; a malformed stage is dropped instead of being displayed.
    function normalizeStartup(raw) {
      if (!raw || typeof raw !== 'object') return null;
      var stages = [];
      if (Array.isArray(raw.stages)) {
        for (var index = 0; index < raw.stages.length && stages.length < MAX_STARTUP_ENTRIES; index += 1) {
          var stage = raw.stages[index];
          if (!stage || typeof stage !== 'object' || typeof stage.name !== 'string'
              || !has(STARTUP_STAGES, stage.name)) continue;
          stages.push({ name: stage.name, ms: readMilliseconds(stage.ms), failed: stage.failed === true });
        }
      }
      return { generation: readEpoch(raw.generation), totalMs: readMilliseconds(raw.totalMs), stages: stages };
    }

    function initialState() {
      return {
        generation: null,     // accepted engine generation
        phase: 'idle',        // idle | attempting | confirmed
        branch: 'unknown',    // original | compatibility | unknown
        engineKind: 'unknown',// native | libmedia | unknown
        mse: null,            // confirmed libmedia MSE flag
        hls: null,            // confirmed libmedia HLS flag
        width: null,          // engine-confirmed decoded width
        height: null,         // engine-confirmed decoded height
        dualCacheFacts: null, // { requested, api, candidate, active }
        reason: 'unknown',    // one finite EIO fallback reason
        upstreamReasons: Object.freeze([]),
        version: null,        // projected selected version (safe fields only)
        audioIndex: null,     // confirmed index, never the requested one
        subtitleIndex: null,  // confirmed index: -1 means subtitles off
        bufferText: null,     // same measurement the telemetry HUD shows
        startup: null,        // normalized startup trace of the current route
      };
    }

    function booleanOrNull(value) {
      return typeof value === 'boolean' ? value : null;
    }

    function freezeRows(rows) {
      for (var index = 0; index < rows.length; index += 1) Object.freeze(rows[index]);
      return Object.freeze(rows);
    }

    function row(key, label, value, source) {
      return { key: key, label: label, value: value, source: source || null };
    }

    /**
     * @param {{reactive?: Function}} [deps] `reactive` is Vue's reactive()
     *   factory; the module wraps its own state with it so templates track the
     *   getters below. Called without it the module stays plain (fake tests).
     */
    function create(deps) {
      var reactive = deps && typeof deps.reactive === 'function' ? deps.reactive : null;
      var state = initialState();
      if (reactive) state = reactive(state);
      // The selected MediaSource object is immutable for one playback attempt:
      // project its allowlisted fields once instead of on every engine state
      // emission (time updates arrive several times per second).
      var projectedSource = null;
      var computed = deps && typeof deps.computed === 'function' ? deps.computed : read => ({ get value() { return read(); } });

      function clearEngineConfirmed() {
        state.mse = null;
        state.hls = null;
        state.width = null;
        state.height = null;
        state.dualCacheFacts = null;
        state.reason = 'unknown';
      }

      function clearEngine() {
        state.phase = 'idle';
        state.branch = 'unknown';
        state.engineKind = 'unknown';
        state.upstreamReasons = Object.freeze([]);
        clearEngineConfirmed();
      }

      function applyVersion(value) {
        if (value === projectedSource) return;
        projectedSource = value || null;
        state.version = projectVersion(value);
      }

      function applyPlaybackState(value) {
        if (!value || typeof value !== 'object') {
          state.audioIndex = null;
          state.subtitleIndex = null;
          return;
        }
        state.audioIndex = Number.isSafeInteger(value.AudioStreamIndex) && value.AudioStreamIndex >= 0
          ? value.AudioStreamIndex : null;
        state.subtitleIndex = Number.isSafeInteger(value.SubtitleStreamIndex) && value.SubtitleStreamIndex >= -1
          ? value.SubtitleStreamIndex : null;
      }

      function applyTelemetry(value) {
        var text = value && typeof value === 'object' ? value.bufferText : null;
        if (text === state.bufferText) return;
        state.bufferText = typeof text === 'string' && text.length > 0
          && text.length <= MAX_BUFFER_TEXT && !/[\u0000-\u001f\u007f]/.test(text)
          ? text : null;
      }

      function applyEngine(sample) {
        if (!sample || sample.phase === 'idle') {
          clearEngine();
          return;
        }
        state.phase = sample.phase;
        state.branch = sample.branch;
        if (sample.phase === 'attempting') {
          // Early states may only say "attempting": the previous generation's
          // confirmed engine values must not survive into the new attempt.
          state.engineKind = 'unknown';
          clearEngineConfirmed();
          return;
        }
        state.engineKind = sample.engineKind;
        state.mse = sample.mse;
        state.hls = sample.hls;
        state.width = sample.width;
        state.height = sample.height;
        state.dualCacheFacts = sample.dualCacheFacts;
        state.reason = sample.reason;
      }

      function readGeneration(sample) {
        var engineSample = has(sample, 'engine') ? normalizeEngineSample(sample.engine) : null;
        var generation = engineSample ? engineSample.generation : null;
        if (generation === null) generation = readEpoch(sample.generation);
        return { generation: generation, engineSample: engineSample };
      }

      /**
       * Applies one session sample:
       * `{ generation?, engine?, mediaSource?, playbackState?, telemetry?, upstreamReasons? }`.
       * A non-object sample is a reset. A stale engine generation drops the
       * whole sample; a newer one discards the previous engine's confirmed
       * values before the new attempt is applied.
       */
      function update(sample) {
        if (sample === null || typeof sample !== 'object') {
          reset();
          return;
        }
        var read = readGeneration(sample);
        if (read.generation !== null) {
          if (state.generation !== null && read.generation < state.generation) return;
          if (state.generation === null || read.generation > state.generation) {
            state.generation = read.generation;
            clearEngine();
          }
        }
        if (has(sample, 'mediaSource')) applyVersion(sample.mediaSource);
        if (has(sample, 'playbackState')) applyPlaybackState(sample.playbackState);
        if (has(sample, 'telemetry')) applyTelemetry(sample.telemetry);
        if (has(sample, 'upstreamReasons')) state.upstreamReasons = normalizeUpstreamReasons(sample.upstreamReasons);
        if (has(sample, 'startup')) state.startup = normalizeStartup(sample.startup);
        if (has(sample, 'engine')) {
          // An engine sample carrying an object but no readable generation
          // cannot be ordered against the accepted one. Dropping the engine
          // half keeps a stale delivery from slipping in through a malformed
          // marker; an explicit null engine still clears.
          var unordered = sample.engine !== null && typeof sample.engine === 'object'
            && read.generation === null;
          if (!unordered) applyEngine(read.engineSample);
        }
      }

      function reset() {
        var fresh = initialState();
        var keys = Object.keys(fresh);
        for (var index = 0; index < keys.length; index += 1) state[keys[index]] = fresh[keys[index]];
        projectedSource = null;
      }

      function versionValue() {
        return state.version;
      }

      function currentAudio() {
        var version = state.version;
        if (!version || state.audioIndex === null) return null;
        for (var index = 0; index < version.audio.length; index += 1) {
          if (version.audio[index].index === state.audioIndex) return version.audio[index];
        }
        return null;
      }

      function currentSubtitle() {
        var version = state.version;
        if (!version || state.subtitleIndex === null || state.subtitleIndex < 0) return null;
        for (var index = 0; index < version.subtitles.length; index += 1) {
          if (version.subtitles[index].index === state.subtitleIndex) return version.subtitles[index];
        }
        return null;
      }

      function transportValue() {
        if (state.phase !== 'confirmed') return 'unknown';
        return state.branch === 'original' || state.branch === 'compatibility'
          ? state.branch : 'unknown';
      }

      function engineValue() {
        if (state.phase !== 'confirmed') return 'unknown';
        if (state.engineKind === 'native') return 'native';
        if (state.engineKind === 'libmedia') {
          if (state.mse === true) return 'libmedia-mse';
          if (state.mse === false) return 'libmedia-decoder';
        }
        return 'unknown';
      }

      function hlsConfirmed() {
        return engineValue().indexOf('libmedia') === 0 && state.hls === true;
      }

      function dualCacheValue() {
        var engine = engineValue();
        if (engine === 'native' || engine === 'libmedia-decoder') return 'not-applicable';
        if (engine !== 'libmedia-mse') return 'unknown';
        if (state.hls === true) return 'not-applicable';
        var facts = state.dualCacheFacts;
        if (!facts || typeof facts !== 'object') return 'unknown';
        // Requested, refused by the strict planner, running baseline MSE.
        if (facts.declined === true && facts.active !== true) return 'declined';
        if (facts.candidate === false) return 'not-applicable';
        if (facts.candidate !== true) return 'unknown';
        if (facts.active === true) return 'active';
        // The page configuration explicitly disabled the feature: an MSE
        // candidate exists but nobody asked to activate it. A requested feature
        // that came back empty is not "disabled" but unexplained/unknown.
        return facts.requested === false ? 'disabled' : 'unknown';
      }

      // The declined row names the planner's typed reason for diagnosis.
      function dualCacheRowText() {
        var value = dualCacheValue();
        var reason = value === 'declined' && state.dualCacheFacts ? state.dualCacheFacts.planReason : null;
        return DUAL_CACHE_TEXT[value] + (reason ? '：' + reason : '');
      }

      function reasonValue() {
        if (transportValue() !== 'compatibility') return 'unknown';
        return REASONS.indexOf(state.reason) >= 0 && state.reason !== 'unknown'
          ? state.reason : 'unknown';
      }

      function resolutionInfo() {
        if (state.phase === 'confirmed' && state.width && state.height) {
          return { value: state.width + '\u00d7' + state.height, source: 'engine' };
        }
        var version = state.version;
        if (version && version.video && version.video.width && version.video.height) {
          return { value: version.video.width + '\u00d7' + version.video.height, source: 'source' };
        }
        return { value: UNKNOWN_TEXT, source: 'unknown' };
      }

      function hdrInfo() {
        var version = state.version;
        var token = version && version.video ? version.video.videoRange : null;
        var text = token ? HDR_TEXT[token.toUpperCase()] : null;
        return text ? { value: text, source: 'source' } : { value: UNKNOWN_TEXT, source: 'unknown' };
      }

      function videoCodecInfo() {
        var version = state.version;
        var codec = version && version.video ? version.video.codec : null;
        return codec ? { value: codecText(codec), source: 'source' }
          : { value: UNKNOWN_TEXT, source: 'unknown' };
      }

      function audioCodecInfo() {
        var audio = currentAudio();
        return audio && audio.codec ? { value: codecText(audio.codec), source: 'source' }
          : { value: UNKNOWN_TEXT, source: 'unknown' };
      }

      function bitrateInfo() {
        var version = state.version;
        if (!version || !isNumber(version.bitrate)) return { value: UNKNOWN_TEXT, source: 'unknown' };
        return { value: (version.bitrate / 1e6).toFixed(1) + ' Mbps', source: 'source' };
      }

      function subtitleTextValue() {
        if (state.subtitleIndex === null) return UNKNOWN_TEXT;
        if (state.subtitleIndex < 0) return '关闭';
        var subtitle = currentSubtitle();
        if (!subtitle) return '已选 ' + state.subtitleIndex;
        var codec = subtitle.codec ? codecText(subtitle.codec) : null;
        return codec || subtitle.displayTitle || subtitle.title || ('已选 ' + state.subtitleIndex);
      }

      // One compact line: total time to the confirmed start, then the
      // non-zero phases in order (zero-length phases are omitted).
      function startupTextValue() {
        var startup = state.startup;
        if (!startup) return UNKNOWN_TEXT;
        var parts = [];
        for (var index = 0; index < startup.stages.length && parts.length < MAX_STARTUP_ITEMS; index += 1) {
          var stage = startup.stages[index];
          if (stage.ms === null || stage.ms === 0 || stage.name === 'confirmed') continue;
          parts.push(STARTUP_STAGES[stage.name] + ' ' + stage.ms + 'ms' + (stage.failed ? ' 失败' : ''));
        }
        var total = startup.totalMs === null ? UNKNOWN_TEXT : startup.totalMs + 'ms';
        return parts.length ? total + ' \u00b7 ' + parts.join(' \u00b7 ') : total;
      }

      function reasonTextValue() {
        if (transportValue() === 'compatibility') {
          if (state.reason !== 'unknown') return REASON_TEXT[state.reason];
          if (state.upstreamReasons.length) {
            var labels = [];
            for (var index = 0; index < state.upstreamReasons.length; index += 1) {
              var label = UPSTREAM_REASON_TEXT[state.upstreamReasons[index]];
              if (label) labels.push(label);
            }
            if (labels.length) return '上游原因：' + labels.join('、');
          }
        }
        return UNKNOWN_TEXT;
      }

      function rowsValue() {
        var videoCodec = videoCodecInfo();
        var audioCodec = audioCodecInfo();
        var bitrate = bitrateInfo();
        var version = versionValue();
        return freezeRows([
          row('version', '版本', version && version.name ? version.name : UNKNOWN_TEXT),
          row('server', '来源节点', version && version.serverName ? version.serverName : UNKNOWN_TEXT),
          row('transport', '传输', TRANSPORT_TEXT[transportValue()]),
          row('engine', '引擎', engineTextValue()),
          row('startup', '起播耗时', startupTextValue()),
          row('reason', '兼容原因', reasonTextValue()),
          row('container', '容器', version && version.container ? version.container : UNKNOWN_TEXT),
          row('videoCodec', '视频编码', videoCodec.value, videoCodec.source),
          row('audioCodec', '音轨编码', audioCodec.value, audioCodec.source),
          row('bitrate', '码率', bitrate.value, bitrate.source),
          row('buffer', '缓冲', state.bufferText || UNKNOWN_TEXT),
          row('dualCache', '双缓存', dualCacheRowText()),
        ]);
      }

      function engineTextValue() {
        var engine = engineValue();
        var text = ENGINE_TEXT[engine] || UNKNOWN_TEXT;
        if (hlsConfirmed()) text += ' · HLS';
        return text;
      }

      var view = computed(() => {
        var version = versionValue();
        var resolution = resolutionInfo();
        var hdr = hdrInfo();
        var videoCodec = videoCodecInfo();
        var audioCodec = audioCodecInfo();
        var bitrate = bitrateInfo();
        var audio = currentAudio();
        var subtitle = currentSubtitle();
        return Object.freeze({
          versionName: version && version.name ? version.name : UNKNOWN_TEXT,
          serverName: version && version.serverName ? version.serverName : UNKNOWN_TEXT,
          transport: transportValue(),
          transportText: TRANSPORT_TEXT[transportValue()],
          engine: engineValue(),
          engineText: engineTextValue(),
          hls: hlsConfirmed(),
          reason: reasonValue(),
          reasonText: reasonTextValue(),
          startup: startupTextValue(),
          upstreamReasons: state.upstreamReasons,
          container: version && version.container ? version.container : UNKNOWN_TEXT,
          videoCodec: videoCodec.value,
          videoCodecSource: videoCodec.source,
          resolution: resolution.value,
          resolutionSource: resolution.source,
          hdr: hdr.value,
          hdrSource: hdr.source,
          audioCodec: audioCodec.value,
          audioCodecSource: audioCodec.source,
          audioTrack: audio ? (audio.displayTitle || audio.title || audio.language || UNKNOWN_TEXT) : UNKNOWN_TEXT,
          subtitle: subtitleTextValue(),
          subtitleTrack: subtitle
            ? (subtitle.displayTitle || subtitle.title || subtitle.language || UNKNOWN_TEXT)
            : UNKNOWN_TEXT,
          bitrate: bitrate.value,
          bitrateSource: bitrate.source,
          buffer: state.bufferText || UNKNOWN_TEXT,
          dualCache: dualCacheValue(),
          dualCacheText: DUAL_CACHE_TEXT[dualCacheValue()],
          dualCachePlanReason: dualCacheValue() === 'declined' && state.dualCacheFacts
            ? state.dualCacheFacts.planReason : null,
          unknown: UNKNOWN_TEXT,
        });
      });
      var rows = computed(rowsValue);
      var api = {
        update: update,
        reset: reset,
        get view() { return view.value; },
        get rows() { return rows.value; },
        // Individual getters keep template bindings and accessibility labels
        // working without re-reading the whole view object.
        get versionName() { return this.view.versionName; },
        get serverName() { return this.view.serverName; },
        get transport() { return transportValue(); },
        get transportText() { return TRANSPORT_TEXT[transportValue()]; },
        get engine() { return engineValue(); },
        get engineText() { return engineTextValue(); },
        get hls() { return hlsConfirmed(); },
        get reason() { return reasonValue(); },
        get reasonText() { return reasonTextValue(); },
        get startupText() { return startupTextValue(); },
        get containerText() {
          var version = versionValue();
          return version && version.container ? version.container : UNKNOWN_TEXT;
        },
        get videoCodecText() { return videoCodecInfo().value; },
        get audioCodecText() { return audioCodecInfo().value; },
        get resolutionText() { return resolutionInfo().value; },
        get hdrText() { return hdrInfo().value; },
        get bitrateText() { return bitrateInfo().value; },
        get bufferText() { return state.bufferText || UNKNOWN_TEXT; },
        get subtitleText() { return subtitleTextValue(); },
        get dualCache() { return dualCacheValue(); },
        get dualCacheText() { return DUAL_CACHE_TEXT[dualCacheValue()]; },
        get generation() { return state.generation; },
      };

      return reactive ? reactive(api) : api;
    }

    return Object.freeze({
      create: create,
      UNKNOWN_TEXT: UNKNOWN_TEXT,
      TRANSPORTS: TRANSPORTS,
      ENGINES: ENGINES,
      REASONS: REASONS,
      DUAL_CACHE: DUAL_CACHE,
      UPSTREAM_REASONS: UPSTREAM_REASONS,
      TRANSPORT_TEXT: TRANSPORT_TEXT,
      ENGINE_TEXT: ENGINE_TEXT,
      REASON_TEXT: REASON_TEXT,
      DUAL_CACHE_TEXT: DUAL_CACHE_TEXT,
    });
  }
));
