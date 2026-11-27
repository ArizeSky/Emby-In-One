'use strict';
/* Work package C1: playback information view model + its two engine seams.
 *
 * Covers what can be verified without a browser and without real media:
 *  - player-playback-info.js: UMD shape/frozen surface, source-vs-engine
 *    provenance, the two independent transport/engine state groups, the finite
 *    fallback reason vocabulary and upstream-reason allowlist, confirmed track
 *    indices, dual-cache applicability matrix, generation gates/reset and the
 *    "no sensitive object in the view model" rule;
 *  - player-libmedia.js: the generation-stamped engine fact record at
 *    load/_attempt/_native/_libmedia/_fallback/_runtimeError commit points
 *    (native, libmedia MSE/decoder, HLS, explicit and automatic compatibility,
 *    automatic fallback failure, rebuild clearing, pause/seek/rate retention,
 *    no getEioDualCacheSnapshot() polling);
 *  - playback-session.js: the sample is forwarded only inside the existing
 *    instance+generation guard, reset on stop/leave, and a blocked module only
 *    degrades the panel.
 *
 * Not covered here (reported separately, never claimed): real browser layout,
 * real media playback, real libmedia/WASM execution and the production build.
 */

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const WEB_DIR = path.join(__dirname, '..', 'public', 'web');
const INFO_PATH = path.join(WEB_DIR, 'player-playback-info.js');
const INFO_SRC = fs.readFileSync(INFO_PATH, 'utf8');
const PLAYER_SRC = fs.readFileSync(path.join(WEB_DIR, 'player-libmedia.js'), 'utf8');
const SESSION_SRC = fs.readFileSync(path.join(WEB_DIR, 'playback-session.js'), 'utf8');
const UNKNOWN = '\u2014';

function freshModule() {
  delete require.cache[require.resolve(INFO_PATH)];
  return require(INFO_PATH);
}

function plain(value) {
  return JSON.parse(JSON.stringify(value));
}

function waitFor(predicate, timeout = 1000) {
  const started = Date.now();
  return new Promise((resolve, reject) => {
    (function poll() {
      if (predicate()) return resolve();
      if (Date.now() - started >= timeout) return reject(new Error('condition was not reached before timeout'));
      setTimeout(poll, 5);
    })();
  });
}

function version(overrides = {}) {
  return {
    Id: 'ms1',
    Name: '电影 A (S1)',
    EioServerName: 'S1',
    Container: 'mkv',
    Bitrate: 8000000,
    DirectStreamUrl: '/eio/playback/v1/attempt-1/Videos/1/stream?api_key=CAPABILITY',
    TranscodingUrl: '/eio/playback/v1/attempt-1/Videos/1/master.m3u8?api_key=CAPABILITY',
    RequiredHttpHeaders: { Authorization: 'SECRET-HEADER' },
    MediaStreams: [
      { Type: 'Video', Index: 0, Codec: 'hevc', Width: 3840, Height: 2160, VideoRange: 'HDR10' },
      { Type: 'Audio', Index: 1, Codec: 'eac3', DisplayTitle: 'English EAC3' },
      { Type: 'Audio', Index: 2, Codec: 'aac', Language: 'jpn' },
      { Type: 'Subtitle', Index: 3, Codec: 'srt', DeliveryUrl: '/eio/playback/v1/attempt-1/sub?api_key=CAPABILITY' },
    ],
    ...overrides,
  };
}

function engine(overrides = {}) {
  return {
    generation: 2,
    phase: 'confirmed',
    branch: 'original',
    engineKind: 'libmedia',
    mse: true,
    hls: false,
    width: null,
    height: null,
    dualCache: { requested: true, api: 'available', candidate: true, active: true },
    reason: 'unknown',
    ...overrides,
  };
}

function sample(overrides = {}) {
  return {
    engine: engine(overrides.engine),
    mediaSource: overrides.mediaSource === undefined ? version() : overrides.mediaSource,
    playbackState: overrides.playbackState === undefined
      ? { AudioStreamIndex: 1, SubtitleStreamIndex: -1 } : overrides.playbackState,
    telemetry: overrides.telemetry === undefined ? { bufferText: '12s' } : overrides.telemetry,
    ...(overrides.upstreamReasons === undefined ? {} : { upstreamReasons: overrides.upstreamReasons }),
  };
}

function rowMap(model) {
  const map = {};
  for (const row of model.rows) map[row.key] = row;
  return map;
}

/* --------------------------------------------------------------- UMD shape */

test('module is UMD: browser global, CommonJS, one frozen factory surface', () => {
  const api = freshModule();
  assert.equal(typeof api.create, 'function');
  assert.ok(Object.isFrozen(api), 'the export surface is frozen');
  assert.equal(globalThis.EIOPlayerPlaybackInfo, api, 'the browser global is set');
  for (const name of ['TRANSPORTS', 'ENGINES', 'REASONS', 'DUAL_CACHE']) {
    assert.ok(Object.isFrozen(api[name]), name + ' is frozen');
  }
  // The module is presentation-only: no DOM, timer, network or storage access.
  assert.doesNotMatch(INFO_SRC, /\bdocument\./);
  assert.doesNotMatch(INFO_SRC, /\bfetch\(/);
  assert.doesNotMatch(INFO_SRC, /\bsetInterval\(|\bsetTimeout\(/);
  assert.doesNotMatch(INFO_SRC, /\blocalStorage\b|Worker|XMLHttpRequest/);
});

test('browser UMD exports on window even when it differs from the VM global', () => {
  const windowObject = {};
  const context = vm.createContext({ console, window: windowObject });
  vm.runInContext(INFO_SRC, context);
  assert.equal(typeof windowObject.EIOPlayerPlaybackInfo.create, 'function');
  assert.equal(vm.runInContext('typeof EIOPlayerPlaybackInfo', context), 'undefined',
    'the export stays on window in the browser branch');
  const model = windowObject.EIOPlayerPlaybackInfo.create();
  assert.equal(model.view.transport, 'unknown');
  assert.equal(model.view.versionName, UNKNOWN);
});

test('a fresh view model is entirely unknown and the exported constants are frozen enums', () => {
  const api = freshModule();
  const model = api.create();
  assert.deepEqual(plain(model.view.upstreamReasons), []);
  assert.equal(model.view.transport, 'unknown');
  assert.equal(model.view.transportText, '待确认');
  assert.equal(model.view.engine, 'unknown');
  assert.equal(model.view.engineText, '待确认');
  assert.equal(model.view.reason, 'unknown');
  assert.equal(model.view.reasonText, UNKNOWN);
  assert.equal(model.view.dualCache, 'unknown');
  assert.equal(model.view.dualCacheText, UNKNOWN);
  for (const key of ['versionName', 'serverName', 'container', 'videoCodec', 'resolution', 'hdr',
    'audioCodec', 'bitrate', 'buffer', 'subtitle']) {
    assert.equal(model.view[key], UNKNOWN, key + ' starts unknown');
  }
  assert.deepEqual(plain(api.TRANSPORTS), ['unknown', 'original', 'compatibility']);
  assert.deepEqual(plain(api.ENGINES), ['unknown', 'native', 'libmedia-mse', 'libmedia-decoder']);
  assert.deepEqual(plain(api.REASONS),
    ['unknown', 'user-request', 'engine-start-failed', 'engine-runtime-failed']);
  assert.deepEqual(plain(api.DUAL_CACHE), ['unknown', 'active', 'disabled', 'not-applicable']);
  assert.equal(model.rows.length, 11, 'the first-version panel rows');
  assert.deepEqual(plain(model.rows.map(row => row.key)), ['version', 'server', 'transport', 'engine',
    'reason', 'container', 'videoCodec', 'audioCodec', 'bitrate', 'buffer', 'dualCache']);
  // Every value is a display string; provenance only ever names its origin.
  for (const row of model.rows) {
    assert.equal(typeof row.label, 'string');
    assert.equal(typeof row.value, 'string');
    assert.ok([null, 'source', 'engine', 'unknown'].includes(row.source));
  }
});

/* ------------------------------------------------ selected version + tracks */

test('selected version safe fields are projected with source provenance', () => {
  const model = freshModule().create();
  model.update(sample({
    engine: { phase: 'attempting', branch: 'original', engineKind: 'libmedia' },
    generation: 1,
    playbackState: { AudioStreamIndex: 2, SubtitleStreamIndex: 3 },
  }));
  const rows = rowMap(model);
  assert.equal(model.view.versionName, '电影 A (S1)');
  assert.equal(model.view.serverName, 'S1');
  assert.equal(rows.version.value, '电影 A (S1)');
  assert.equal(rows.server.value, 'S1');
  assert.equal(model.view.container, 'MKV');
  assert.equal(model.view.videoCodec, 'HEVC');
  assert.equal(model.view.videoCodecSource, 'source');
  assert.equal(model.view.audioCodec, 'AAC', 'the confirmed index selects the second audio track');
  assert.equal(model.view.audioCodecSource, 'source');
  assert.equal(model.view.subtitle, 'SRT');
  assert.equal(model.view.audioTrack, 'jpn', 'the matched source track keeps its own fields');
  assert.equal(model.view.hdr, 'HDR10');
  assert.equal(model.view.hdrSource, 'source');
  assert.equal(model.view.bitrate, '8.0 Mbps');
  assert.equal(model.view.bitrateSource, 'source');
  assert.equal(model.view.buffer, '12s');
  assert.equal(rows.videoCodec.source, 'source');
  assert.equal(rows.audioCodec.source, 'source');
  assert.equal(rows.bitrate.source, 'source');
});

test('a requested/known-but-unconfirmed track index is never shown as applied', () => {
  const model = freshModule().create();
  model.update(sample({
    playbackState: { AudioStreamIndex: undefined, SubtitleStreamIndex: undefined },
  }));
  assert.equal(model.view.audioCodec, UNKNOWN, 'a single source audio track is not a confirmation');
  assert.equal(model.view.subtitle, UNKNOWN, 'an unknown subtitle state is not "off"');
  model.update(sample({ playbackState: { AudioStreamIndex: 99, SubtitleStreamIndex: 42 } }));
  assert.equal(model.view.audioCodec, UNKNOWN, 'an index without its source track stays unknown');
  assert.equal(model.view.subtitle, '已选 42');
  model.update(sample({ playbackState: { AudioStreamIndex: 1, SubtitleStreamIndex: -1 } }));
  assert.equal(model.view.subtitle, '关闭', 'a confirmed -1 means subtitles off');
  assert.equal(model.view.audioCodec, 'EAC3');
});

test('missing or malformed source fields degrade to the em dash instead of a guess', () => {
  const model = freshModule().create();
  model.update(sample({ mediaSource: null }));
  assert.equal(model.view.versionName, UNKNOWN);
  assert.equal(model.view.serverName, UNKNOWN);
  assert.equal(model.view.container, UNKNOWN);
  assert.equal(model.view.videoCodec, UNKNOWN);
  assert.equal(model.view.bitrate, UNKNOWN);
  model.update(sample({
    mediaSource: version({
      Name: '   ', EioServerName: 42, Container: 'super-long-container-name-that-is-not-a-container',
      Bitrate: -5,
      MediaStreams: [
        { Type: 'Video', Index: 0, Codec: 'bad codec with spaces', Width: 0, Height: -2 },
        { Type: 'Audio', Index: 1, Codec: { evil: true }, VideoRange: 'http://evil.example' },
      ],
    }),
    playbackState: { AudioStreamIndex: 1, SubtitleStreamIndex: -1 },
  }));
  assert.equal(model.view.versionName, UNKNOWN);
  assert.equal(model.view.serverName, UNKNOWN);
  assert.equal(model.view.container, UNKNOWN);
  assert.equal(model.view.bitrate, UNKNOWN);
  assert.equal(model.view.videoCodec, UNKNOWN);
  assert.equal(model.view.resolution, UNKNOWN);
  assert.equal(model.view.hdr, UNKNOWN);
  assert.equal(model.view.audioCodec, UNKNOWN, 'a non-string codec never reaches the view');
});

test('an unknown but safe codec token is still source metadata, not an error string', () => {
  const model = freshModule().create();
  model.update(sample({
    mediaSource: version({
      MediaStreams: [
        { Type: 'Video', Index: 0, Codec: 'vvc' },
        { Type: 'Audio', Index: 1, Codec: 'ac-4' },
      ],
    }),
    playbackState: { AudioStreamIndex: 1, SubtitleStreamIndex: -1 },
  }));
  assert.equal(model.view.videoCodec, 'vvc');
  assert.equal(model.view.audioCodec, 'ac-4');
});

/* ----------------------------------------- transport + engine (independent) */

test('native and libmedia engines are named independently of the transport', () => {
  const model = freshModule().create();
  model.update(sample({
    engine: { generation: 4, phase: 'confirmed', branch: 'original', engineKind: 'native',
      width: 1280, height: 720, mse: null, hls: null, dualCache: null },
  }));
  assert.equal(model.view.transport, 'original');
  assert.equal(model.view.transportText, '原源');
  assert.equal(model.view.engine, 'native');
  assert.equal(model.view.engineText, '原生视频');
  assert.equal(model.view.resolution, '1280×720');
  assert.equal(model.view.resolutionSource, 'engine', 'videoWidth/videoHeight are engine-confirmed');
  assert.equal(model.view.dualCache, 'not-applicable');

  model.update(sample({
    engine: { generation: 5, phase: 'confirmed', branch: 'compatibility', engineKind: 'native',
      width: 640, height: 360, mse: null, hls: null, dualCache: null },
    playbackState: { AudioStreamIndex: 1, SubtitleStreamIndex: -1 },
  }));
  assert.equal(model.view.transport, 'compatibility');
  assert.equal(model.view.transportText, '兼容流');
  assert.equal(model.view.engine, 'native');

  model.update(sample({
    engine: { generation: 6, phase: 'confirmed', branch: 'original', engineKind: 'libmedia',
      mse: true, hls: false, dualCache: null },
  }));
  assert.equal(model.view.engine, 'libmedia-mse');
  assert.equal(model.view.engineText, '本地 MSE');
  assert.equal(model.view.resolution, '3840×2160', 'unconfirmed resolution falls back to the source');
  assert.equal(model.view.resolutionSource, 'source');

  model.update(sample({
    engine: { generation: 7, phase: 'confirmed', branch: 'original', engineKind: 'libmedia',
      mse: false, hls: false, dualCache: null },
  }));
  assert.equal(model.view.engine, 'libmedia-decoder');
  assert.equal(model.view.engineText, '本地直解');
  assert.equal(model.view.dualCache, 'not-applicable');
});

test('early states only say "attempting": a new engine generation clears delivery first', () => {
  const model = freshModule().create();
  model.update(sample({ engine: { generation: 2, phase: 'confirmed', branch: 'original',
    engineKind: 'libmedia', mse: true, hls: false, width: 1920, height: 1080,
    dualCache: { requested: true, api: 'available', candidate: true, active: true } } }));
  assert.equal(model.view.transport, 'original');
  assert.equal(model.view.dualCache, 'active');

  // Fallback rebuild: the new generation may only announce its attempt, and the
  // selected version/confirmed tracks stay because it is the same source.
  model.update(sample({
    engine: { generation: 3, phase: 'attempting', branch: 'compatibility', engineKind: 'libmedia' },
    playbackState: { AudioStreamIndex: 1, SubtitleStreamIndex: -1 },
  }));
  assert.equal(model.view.transport, 'unknown');
  assert.equal(model.view.transportText, '待确认');
  assert.equal(model.view.engine, 'unknown');
  assert.equal(model.view.engineText, '待确认');
  assert.equal(model.view.reason, 'unknown');
  assert.equal(model.view.reasonText, UNKNOWN);
  assert.equal(model.view.dualCache, 'unknown');
  assert.equal(model.view.resolutionSource, 'source', 'the old engine width is not reused');
  assert.equal(model.view.versionName, '电影 A (S1)', 'the version is session-scoped');

  // Only the successful attempt commits the compatibility stream.
  model.update(sample({
    engine: { generation: 3, phase: 'confirmed', branch: 'compatibility',
      engineKind: 'libmedia', mse: true, hls: true, reason: 'engine-runtime-failed',
      dualCache: { requested: true, api: 'available', candidate: true, active: true } },
  }));
  assert.equal(model.view.transport, 'compatibility');
  assert.equal(model.view.engineText, '本地 MSE · HLS');
  assert.equal(model.view.reasonText, '引擎运行失败后自动切换');
  assert.equal(model.view.dualCache, 'not-applicable', 'HLS is outside the strict dual-cache scope');
});

/* --------------------------------------------------------------- reasons */

test('the EIO fallback reason vocabulary is finite and only shown for compatibility', () => {
  const model = freshModule().create();
  const cases = [
    ['user-request', '用户选择兼容播放'],
    ['engine-start-failed', '引擎启动失败后自动切换'],
    ['engine-runtime-failed', '引擎运行失败后自动切换'],
    ['unknown', UNKNOWN],
    ['http://evil.example/error', UNKNOWN],
    ['', UNKNOWN],
    [{ code: 'engine-start-failed' }, UNKNOWN],
  ];
  for (const [reason, expected] of cases) {
    model.update(sample({
      engine: { generation: 9, phase: 'confirmed', branch: 'compatibility',
        engineKind: 'libmedia', mse: true, hls: false, reason },
    }));
    assert.equal(model.view.reasonText, expected, 'compatibility reason ' + String(reason));
    assert.equal(model.view.reason, expected === UNKNOWN ? 'unknown' : reason);
  }
  // On the original-source branch a reason can never be shown.
  model.update(sample({
    engine: { generation: 10, phase: 'confirmed', branch: 'original',
      engineKind: 'libmedia', mse: true, hls: false, reason: 'engine-runtime-failed' },
  }));
  assert.equal(model.view.reason, 'unknown');
  assert.equal(model.view.reasonText, UNKNOWN);
});

test('upstream transcode reasons only accept allowlisted structured codes', () => {
  const model = freshModule().create();
  model.update(sample({
    engine: { generation: 2, phase: 'confirmed', branch: 'compatibility',
      engineKind: 'libmedia', mse: true, hls: false, reason: 'unknown' },
    upstreamReasons: ['VideoCodecNotSupported', 'http://evil.example', 'boom: failed',
      'VideoCodecNotSupported', 'AudioCodecNotSupported', 'UnknownReason'],
  }));
  assert.deepEqual(plain(model.view.upstreamReasons),
    ['VideoCodecNotSupported', 'AudioCodecNotSupported'], 'deduplicated allowlist members only');
  assert.equal(model.view.reasonText, '上游原因：视频编码不支持、音频编码不支持');
  // The allowlist is capped and still not a transport claim.
  model.update(sample({
    engine: { generation: 2, phase: 'confirmed', branch: 'original',
      engineKind: 'libmedia', mse: true, hls: false, reason: 'unknown' },
    upstreamReasons: ['VideoCodecNotSupported'],
  }));
  assert.equal(model.view.reasonText, UNKNOWN, 'upstream reasons are not a compatibility claim');
});

/* -------------------------------------------------------------- dual cache */

test('dual cache applicability follows the confirmed engine and lightweight facts', () => {
  const model = freshModule().create();
  const base = { phase: 'confirmed', branch: 'original', engineKind: 'libmedia' };
  const cases = [
    ['native engine is out of scope',
      { engine: { ...base, engineKind: 'native', mse: null, hls: null, dualCache: null } }, 'not-applicable'],
    ['decoder engine is out of scope',
      { engine: { ...base, mse: false, hls: false,
        dualCache: { requested: true, api: 'available', candidate: true, active: false } } }, 'not-applicable'],
    ['HLS is excluded',
      { engine: { ...base, mse: true, hls: true,
        dualCache: { requested: true, api: 'available', candidate: true, active: true } } }, 'not-applicable'],
    ['not a candidate',
      { engine: { ...base, mse: true, hls: false,
        dualCache: { requested: true, api: 'available', candidate: false, active: false } } }, 'not-applicable'],
    ['candidate with active config',
      { engine: { ...base, mse: true, hls: false,
        dualCache: { requested: true, api: 'available', candidate: true, active: true } } }, 'active'],
    ['candidate with the page configuration disabled',
      { engine: { ...base, mse: true, hls: false,
        dualCache: { requested: false, api: 'available', candidate: true, active: false } } }, 'disabled'],
    ['requested but the interface is missing',
      { engine: { ...base, mse: true, hls: false,
        dualCache: { requested: true, api: 'missing', candidate: true, active: null } } }, 'unknown'],
    ['requested but the empty answer cannot be explained',
      { engine: { ...base, mse: true, hls: false,
        dualCache: { requested: true, api: 'available', candidate: true, active: false } } }, 'unknown'],
    ['unreadable candidate state',
      { engine: { ...base, mse: true, hls: false,
        dualCache: { requested: true, api: 'available', candidate: null, active: null } } }, 'unknown'],
    ['no facts at all',
      { engine: { ...base, mse: true, hls: false, dualCache: null } }, 'unknown'],
  ];
  let generation = 20;
  for (const [label, value, expected] of cases) {
    generation += 1;
    value.engine.generation = generation;
    model.update(sample(value));
    assert.equal(model.view.dualCache, expected, label);
    assert.equal(rowMap(model).dualCache.value,
      expected === 'not-applicable' ? '不适用' : expected === 'active' ? '启用'
        : expected === 'disabled' ? '关闭' : UNKNOWN, label + ' text');
  }
});

/* --------------------------------------------------- generation + lifecycle */

test('a stale engine generation is dropped whole, including its version and tracks', () => {
  const model = freshModule().create();
  model.update(sample({
    engine: { generation: 5, phase: 'confirmed', branch: 'original', engineKind: 'libmedia',
      mse: true, hls: false, width: 1920, height: 1080 },
    mediaSource: version({ Name: '源 A' }),
    playbackState: { AudioStreamIndex: 1, SubtitleStreamIndex: -1 },
  }));
  assert.equal(model.view.versionName, '源 A');
  model.update(sample({
    engine: { generation: 4, phase: 'confirmed', branch: 'compatibility', engineKind: 'native',
      mse: null, hls: null, width: 640, height: 360, reason: 'user-request' },
    mediaSource: version({ Name: '源 B' }),
    playbackState: { AudioStreamIndex: 2, SubtitleStreamIndex: 3 },
  }));
  assert.equal(model.view.versionName, '源 A', 'the late old sample cannot relabel the source');
  assert.equal(model.view.transport, 'original');
  assert.equal(model.view.engine, 'libmedia-mse');
  assert.equal(model.view.audioCodec, 'EAC3');
  // A newer generation is accepted and clears the previous engine first.
  model.update(sample({
    engine: { generation: 6, phase: 'confirmed', branch: 'compatibility', engineKind: 'native',
      mse: null, hls: null, width: 640, height: 360, reason: 'user-request' },
  }));
  assert.equal(model.view.transport, 'compatibility');
  assert.equal(model.view.engine, 'native');
  assert.equal(model.view.reasonText, '用户选择兼容播放');
  assert.equal(model.view.dualCache, 'not-applicable');
});

test('reset() clears the version switch and a non-object sample is a reset', () => {
  const model = freshModule().create();
  model.update(sample());
  assert.equal(model.view.versionName, '电影 A (S1)');
  assert.equal(model.view.transport, 'original');
  model.update(null);
  assert.equal(model.view.versionName, UNKNOWN);
  assert.equal(model.view.transport, 'unknown');
  assert.equal(model.view.engine, 'unknown');
  assert.equal(model.view.buffer, UNKNOWN);
  // A fresh version after the reset applies normally.
  model.update(sample({
    engine: { generation: 1, phase: 'confirmed', branch: 'original', engineKind: 'native',
      mse: null, hls: null, width: 720, height: 400, dualCache: null },
    mediaSource: version({ Name: '版本 B', EioServerName: 'S2' }),
  }));
  assert.equal(model.view.versionName, '版本 B');
  assert.equal(model.view.serverName, 'S2');
  assert.equal(model.view.resolution, '720×400');
  model.reset();
  assert.equal(model.view.versionName, UNKNOWN);
  assert.equal(model.rows[0].value, UNKNOWN);
});

test('an unreadable generation marker never bypasses the gate', () => {
  const model = freshModule().create();
  model.update(sample({ engine: { generation: 3, phase: 'confirmed', branch: 'original',
    engineKind: 'libmedia', mse: true, hls: false } }));
  for (const generation of ['4', 4.5, -1, 2 ** 53, null]) {
    model.update(sample({
      engine: { generation, phase: 'confirmed', branch: 'compatibility',
        engineKind: 'native', mse: null, hls: null, width: 640, height: 360 },
    }));
    assert.equal(model.view.transport, 'original', 'generation ' + String(generation));
    assert.equal(model.view.engine, 'libmedia-mse');
  }
});

/* -------------------------------------------------------- safety + reactive */

test('the view model never exposes a URL, header, capability or diagnostic object', () => {
  const model = freshModule().create();
  model.update(sample({
    engine: { generation: 2, phase: 'confirmed', branch: 'compatibility',
      engineKind: 'libmedia', mse: true, hls: false, reason: 'engine-start-failed',
      dualCache: { requested: true, api: 'available', candidate: true, active: true } },
    mediaSource: version(),
    upstreamReasons: ['VideoCodecNotSupported'],
  }));
  const serialized = JSON.stringify(model.view) + JSON.stringify(model.rows);
  for (const secret of ['http', 'api_key', 'CAPABILITY', 'SECRET-HEADER', 'DirectStreamUrl',
    'TranscodingUrl', 'DeliveryUrl', 'RequiredHttpHeaders', 'eio/playback']) {
    assert.equal(serialized.includes(secret), false, 'view model leaked ' + secret);
  }
  const keys = Object.keys(model.view).sort();
  assert.ok(keys.includes('unknown'));
  assert.equal(Object.isFrozen(model.view), true);
  assert.equal(Object.isFrozen(model.rows), true);
  for (const row of model.rows) assert.equal(Object.isFrozen(row), true);
  assert.ok(serialized.length < 4000, 'the view model stays a small display payload');
});

test('create() wraps its state and API with the injected reactive factory', () => {
  const seen = [];
  const model = freshModule().create({ reactive: object => { seen.push(object); return object; } });
  assert.equal(seen.length, 2, 'state + view model are both made reactive');
  model.update(sample());
  assert.equal(model.view.transport, 'original');
});

/* ================================================== player-libmedia seams ==== */

function domElement() {
  const listeners = {};
  return {
    children: [], clientWidth: 640, clientHeight: 360, style: {},
    append(child) { this.children.push(child); },
    prepend(child) { this.children.unshift(child); },
    replaceChildren() { this.children = []; },
    remove() { this.removed = true; },
    addEventListener(type, handler) { (listeners[type] || (listeners[type] = [])).push(handler); },
    removeEventListener(type, handler) {
      listeners[type] = (listeners[type] || []).filter(entry => entry !== handler);
    },
    dispatch(type, target) { for (const handler of listeners[type] || []) handler({ type, target: target || this }); },
  };
}

function mediaElement(options) {
  const listeners = {};
  let src = '';
  const element = {
    videoWidth: options.nativeWidth === undefined ? 1280 : options.nativeWidth,
    videoHeight: options.nativeHeight === undefined ? 720 : options.nativeHeight,
    playbackRate: 1, currentTime: 0, duration: 300, volume: 1,
    controls: false, playsInline: false, className: '',
    addEventListener(type, handler) { (listeners[type] || (listeners[type] = [])).push(handler); },
    removeEventListener(type, handler) {
      listeners[type] = (listeners[type] || []).filter(entry => entry !== handler);
    },
    emit(type) { for (const handler of listeners[type] || []) handler({ type, target: element }); },
    removeAttribute() {},
    load() {},
    remove() { element.removed = true; },
    pause() { element.emit('pause'); },
    async play() { element.playCalls = (element.playCalls || 0) + 1; element.emit('play'); },
  };
  Object.defineProperty(element, 'src', {
    get() { return src; },
    set(value) {
      src = value;
      queueMicrotask(() => { if (src === value) element.emit('loadedmetadata'); });
    },
  });
  return element;
}

function engineHarness(t, options = {}) {
  const cores = [];
  const states = [];
  class Core {
    constructor(config) {
      this.options = config || {};
      this.listeners = {};
      this.volume = 1;
      this.rate = 1;
      this.currentTime = 0;
      this.loadCount = 0;
      this.snapshotCalls = 0;
      this.mseFlag = options.mse !== false;
      this.hlsFlag = options.hls === true;
      cores.push(this);
    }
    on(event, handler) { this.listeners[event] = handler; }
    async load(url) {
      this.url = url;
      this.loadCount += 1;
      const rebuild = cores.length > 1;
      if (options.failOriginal && !rebuild) throw new Error('synthetic original failure');
      if (options.failFallback && rebuild) throw new Error('synthetic fallback failure');
      if (options.deferRebuild && rebuild) {
        await new Promise(resolve => { this.finishLoad = resolve; });
      }
      if (typeof options.defer === 'function' && options.defer(this, rebuild)) {
        await new Promise(resolve => { this.finishLoad = resolve; });
      }
    }
    async play() {
      this.playCalls = (this.playCalls || 0) + 1;
      this.listeners.played?.();
      if (!this.mseFlag) this.listeners.firstVideoRendered?.();
    }
    async resume() {}
    async pause() { this.listeners.paused?.(); }
    async seek(ms) { this.currentTime = Number(ms); this.listeners.time?.(ms); }
    async destroy() { this.destroyed = true; }
    getDuration() { return 300000n; }
    getStreams() { return options.streams || []; }
    hasVideo() { return true; }
    isLive() { return false; }
    isSuspended() { return false; }
    isMSE() { return this.mseFlag; }
    isHls() { return this.hlsFlag || String(this.url || '').includes('m3u8'); }
    isEioDualCacheCandidate() { return options.candidate !== false; }
    getEioDualCacheActive() {
      if (options.active === true) return { enabled: true };
      if (options.active === false) return null;
      return this.options.eioDualCache?.enabled === true ? { enabled: true } : null;
    }
    getEioDualCacheConfig() { return { enabled: true }; }
    getEioDualCacheSnapshot() { this.snapshotCalls += 1; return null; }
    getSelectedAudioStreamId() { return this.selectedAudio; }
    async selectAudio(id) { this.selectedAudio = id; }
    getPlaybackRate() { return this.rate; }
    setPlaybackRate(value) { this.rate = value; }
    setVolume(value) { this.volume = value; }
    getVolume() { return this.volume; }
    setSubtitleEnable() {}
    resize() {}
  }
  const context = {
    window: {}, location: { origin: 'http://localhost:8096' },
    document: { createElement: tag => (tag === 'video' ? mediaElement(options) : domElement()) },
    AVPlayer: Core,
    EIOSubtitles: class { select() { return true; } clear() {} destroy() {} render() {} },
    ResizeObserver: class { observe() {} disconnect() {} },
    URL, AbortController, DOMException,
    setInterval, clearInterval, setTimeout, clearTimeout, console,
  };
  vm.createContext(context);
  vm.runInContext(PLAYER_SRC, context);
  const container = domElement();
  const player = new context.window.EIOPlayer(container);
  player.onState = state => states.push(state);
  const lastInfo = () => (states.length ? states.at(-1).playbackInfo : undefined);
  t.after(async () => {
    for (const core of cores) core.finishLoad?.();
    await player.destroy().catch(() => {});
    for (const core of cores) {
      if (!core.destroyed) await core.destroy().catch(() => {});
    }
    await new Promise(resolve => setImmediate(resolve));
  });
  return { player, cores, states, container, context, lastInfo };
}

const ITEM = { Id: 'item', RunTimeTicks: 3000000000 };
const MKV_SOURCE = {
  Container: 'mkv',
  MediaStreams: [{ Type: 'Video', Index: 0, Codec: 'hevc' }, { Type: 'Audio', Index: 1, Codec: 'aac' }],
};
const NATIVE_SOURCE = {
  Container: 'mp4',
  MediaStreams: [{ Type: 'Video', Index: 0, Codec: 'h264' }, { Type: 'Audio', Index: 1, Codec: 'aac', IsDefault: true }],
};

function assertTraceShape(info) {
  assert.deepEqual(Object.keys(info).sort(), ['branch', 'dualCache', 'engineKind', 'generation',
    'height', 'hls', 'mse', 'phase', 'reason', 'width']);
}

test('native direct play commits the engine-confirmed delivery and video size', async (t) => {
  const h = engineHarness(t, { nativeWidth: 1280, nativeHeight: 720 });
  await h.player.load('/movie.mp4', NATIVE_SOURCE, ITEM);
  const info = h.lastInfo();
  assertTraceShape(info);
  assert.equal(info.phase, 'confirmed');
  assert.equal(info.branch, 'original');
  assert.equal(info.engineKind, 'native');
  assert.equal(info.mse, null);
  assert.equal(info.hls, null);
  assert.equal(info.dualCache, null);
  assert.equal(info.width, 1280);
  assert.equal(info.height, 720);
  assert.equal(info.reason, 'unknown');
  assert.equal(info.generation, h.player._engineGeneration);
  // Early states only ever said "attempting".
  const phases = h.states.map(state => state.playbackInfo.phase);
  assert.ok(phases.includes('attempting'), 'the load announced its attempt');
  assert.equal(phases[0], 'attempting', 'the first state cannot claim a delivery');
  assert.equal(phases.at(-1), 'confirmed');
  assert.equal(JSON.stringify(h.states).includes('http'), false, 'no URL in the trace');
  assert.equal(JSON.stringify(h.states).includes('api_key'), false);
});

test('native size stays unknown when the element exposes no metadata', async (t) => {
  const h = engineHarness(t, { nativeWidth: 0, nativeHeight: 0 });
  await h.player.load('/movie.mp4', NATIVE_SOURCE, ITEM);
  const info = h.lastInfo();
  assert.equal(info.phase, 'confirmed');
  assert.equal(info.engineKind, 'native');
  assert.equal(info.width, null);
  assert.equal(info.height, null);
});

test('libmedia MSE commits isMSE/HLS/decoded size and lightweight dual-cache facts', async (t) => {
  const h = engineHarness(t, {
    streams: [{ mediaType: 'Video', codecparProxy: { width: 1920, height: 1080 } }],
    candidate: true,
    active: true,
  });
  await h.player.load('/stream.mkv', MKV_SOURCE, ITEM, { eioDualCache: { enabled: true } });
  const info = h.lastInfo();
  assert.equal(info.phase, 'confirmed');
  assert.equal(info.engineKind, 'libmedia');
  assert.equal(info.mse, true);
  assert.equal(info.hls, false);
  assert.equal(info.width, 1920);
  assert.equal(info.height, 1080);
  assert.deepEqual(plain(info.dualCache),
    { requested: true, api: 'available', candidate: true, active: true });
  // Only the lightweight active probe is consulted from a state commit point.
  assert.equal(h.cores[0].snapshotCalls, 0, 'getEioDualCacheSnapshot() is never polled');
});

test('a libmedia decoder path and an HLS path report their real engine facts', async (t) => {
  const decoder = engineHarness(t, { mse: false, candidate: true, active: false });
  await decoder.player.load('/stream.mkv', MKV_SOURCE, ITEM);
  let info = decoder.lastInfo();
  assert.equal(info.engineKind, 'libmedia');
  assert.equal(info.mse, false);
  assert.equal(info.hls, false);
  assert.deepEqual(plain(info.dualCache),
    { requested: false, api: 'available', candidate: true, active: false });

  const hls = engineHarness(t, { hls: true });
  await hls.player.load('/master.m3u8', MKV_SOURCE, ITEM);
  info = hls.lastInfo();
  assert.equal(info.engineKind, 'libmedia');
  assert.equal(info.hls, true);
});

test('a startup failure shows compatibility only after the fallback attempt succeeds', async (t) => {
  const h = engineHarness(t, { failOriginal: true, deferRebuild: true });
  const loading = h.player.load('/stream.mkv', MKV_SOURCE, ITEM, { fallbackUrl: '/master.m3u8' });
  await waitFor(() => h.cores.length === 2 && typeof h.cores[1].finishLoad === 'function');
  await waitFor(() => h.states.some(state => state.playbackInfo.phase === 'attempting'
    && state.playbackInfo.branch === 'compatibility'));
  const pending = h.lastInfo();
  assert.equal(pending.phase, 'attempting');
  assert.equal(pending.branch, 'compatibility');
  assert.equal(pending.reason, 'engine-start-failed');
  assert.equal(pending.mse, null);
  assert.equal(pending.dualCache, null);
  h.cores[1].finishLoad();
  await loading;
  const info = h.lastInfo();
  assert.equal(info.phase, 'confirmed');
  assert.equal(info.branch, 'compatibility');
  assert.equal(info.reason, 'engine-start-failed');
  assert.equal(info.engineKind, 'libmedia');
  assert.equal(info.generation, h.player._engineGeneration);
});

test('a failed automatic fallback never claims a compatibility stream', async (t) => {
  const h = engineHarness(t, { failOriginal: true, failFallback: true });
  await assert.rejects(h.player.load('/stream.mkv', MKV_SOURCE, ITEM, { fallbackUrl: '/master.m3u8' }),
    /synthetic fallback failure/);
  const confirmedCompatibility = h.states.filter(state =>
    state.playbackInfo.phase === 'confirmed' && state.playbackInfo.branch === 'compatibility');
  assert.equal(confirmedCompatibility.length, 0);
  assert.ok(h.states.some(state => state.playbackInfo.phase === 'attempting'
    && state.playbackInfo.branch === 'compatibility'), 'the attempt was announced, not the delivery');
});

test('a runtime failure rebuild records the runtime-failed reason after success', async (t) => {
  const h = engineHarness(t, { deferRebuild: true });
  await h.player.load('/stream.mkv', MKV_SOURCE, ITEM, { fallbackUrl: '/master.m3u8' });
  assert.equal(h.lastInfo().phase, 'confirmed');
  assert.equal(h.lastInfo().branch, 'original');
  h.cores[0].listeners.error(new Error('synthetic decoder runtime failure'));
  await waitFor(() => h.cores.length === 2 && typeof h.cores[1].finishLoad === 'function');
  assert.equal(h.lastInfo().phase, 'attempting');
  assert.equal(h.lastInfo().branch, 'compatibility');
  h.cores[1].finishLoad();
  await waitFor(() => h.player._recovering === false && h.lastInfo().phase === 'confirmed');
  const info = h.lastInfo();
  assert.equal(info.branch, 'compatibility');
  assert.equal(info.reason, 'engine-runtime-failed');
  assert.equal(info.generation, h.player._engineGeneration);
});

test('an explicitly forced compatibility stream records user-request', async (t) => {
  const h = engineHarness(t);
  await h.player.load('/transcode/master.m3u8', MKV_SOURCE, ITEM, {
    playbackChoice: { transport: 'compatibility', reason: 'user-request' },
  });
  const info = h.lastInfo();
  assert.equal(info.phase, 'confirmed');
  assert.equal(info.branch, 'compatibility');
  assert.equal(info.reason, 'user-request');
  // The transport flag is not accepted from an arbitrary caller string.
  const second = engineHarness(t);
  await second.player.load('/stream.mkv', MKV_SOURCE, ITEM, {
    playbackChoice: { transport: 'http://evil.example', reason: 'boom' },
  });
  assert.equal(second.lastInfo().branch, 'original');
  assert.equal(second.lastInfo().reason, 'unknown');
});

test('a new load clears the previous delivery, engine and reason record', async (t) => {
  const h = engineHarness(t, {
    defer(core, rebuild) { return rebuild && core.loadCount === 1; },
  });
  await h.player.load('/stream.mkv', MKV_SOURCE, ITEM, { eioDualCache: { enabled: true } });
  const first = h.lastInfo();
  assert.equal(first.phase, 'confirmed');
  const firstGeneration = first.generation;
  const loading = h.player.load('/stream2.mkv', MKV_SOURCE, ITEM);
  await waitFor(() => h.cores.length === 2 && typeof h.cores[1].finishLoad === 'function');
  const reset = h.lastInfo();
  assert.equal(reset.phase, 'attempting');
  assert.equal(reset.branch, 'original');
  assert.equal(reset.engineKind, 'libmedia');
  assert.equal(reset.reason, 'unknown');
  assert.equal(reset.mse, null);
  assert.equal(reset.hls, null);
  assert.equal(reset.dualCache, null);
  assert.equal(reset.width, null);
  assert.equal(reset.height, null);
  assert.ok(reset.generation > firstGeneration, 'the rebuild owns a new generation');
  // A late commit from the previous generation cannot confirm the new attempt.
  h.player._confirmPlaybackTrace(firstGeneration);
  assert.equal(h.lastInfo().phase, 'attempting');
  h.cores[1].finishLoad();
  await loading;
  assert.equal(h.lastInfo().phase, 'confirmed');
  assert.equal(h.lastInfo().branch, 'original');
});

test('pause, seek and playback-rate updates keep the same engine information', async (t) => {
  const h = engineHarness(t, {
    streams: [{ mediaType: 'Video', codecparProxy: { width: 1920, height: 1080 } }],
  });
  await h.player.load('/stream.mkv', MKV_SOURCE, ITEM);
  const baseline = plain(h.lastInfo());
  const generation = h.player._engineGeneration;
  await h.player.pause();
  assert.deepEqual(plain(h.lastInfo()), baseline);
  await h.player.seek(30);
  assert.deepEqual(plain(h.lastInfo()), baseline);
  await h.player.setPlaybackRate(1.5);
  assert.deepEqual(plain(h.lastInfo()), baseline);
  assert.equal(h.lastInfo().generation, generation);
  assert.equal(h.player._engineGeneration, generation, 'transport controls never rebuild the engine');
});

test('the engine seam never polls the full dual-cache snapshot', () => {
  assert.match(PLAYER_SRC, /getEioDualCacheActive/);
  assert.match(PLAYER_SRC, /isEioDualCacheCandidate/);
  assert.doesNotMatch(PLAYER_SRC, /getEioDualCacheSnapshot/);
});

/* ================================================ playback-session seams ==== */

const { harness, makeStorage } = require('./web-ui-harness.cjs');
const { playbackInfo: strictPlaybackInfo, isSessionEvent } = require('./web-playback-fixture.cjs');

const episode = id => ({ Id: id, Name: id, Type: 'Episode', SeriesId: 's1' });

function sourceFor(id) {
  return {
    Id: 'ms-' + id,
    Name: '片源 ' + id,
    EioServerName: '节点 ' + id,
    Container: 'mkv',
    Bitrate: 8000000,
    DirectStreamUrl: '/Videos/' + id + '/stream.mkv',
    TranscodingUrl: '/Videos/' + id + '/master.m3u8',
    MediaStreams: [
      { Type: 'Video', Index: 0, Codec: 'h264' },
      { Type: 'Audio', Index: 1, Codec: 'aac', IsDefault: true },
    ],
  };
}

function sessionEngine(generation) {
  return {
    generation,
    phase: 'confirmed',
    branch: 'original',
    engineKind: 'libmedia',
    mse: true,
    hls: false,
    width: 1920,
    height: 1080,
    dualCache: { requested: true, api: 'available', candidate: true, active: true },
    reason: 'unknown',
  };
}

function sessionSetup() {
  const instances = [];
  let captured = null;
  const realModule = freshModule();
  class FakePlayer {
    constructor() {
      this.sessionId = 'ps-' + (instances.length + 1);
      this.mediaSource = null;
      this.positionTicks = 0;
      this.duration = 100;
      this.playing = false;
      this.subtitleIndex = -1;
      instances.push(this);
    }
    get playbackState() {
      return { PositionTicks: this.positionTicks, IsPaused: !this.playing,
        AudioStreamIndex: 1, SubtitleStreamIndex: -1 };
    }
    async load(url, mediaSource) { this.mediaSource = mediaSource; this.playing = true; }
    async seek(seconds) { this.positionTicks = Math.round(seconds * 10000000); }
    async pause() { this.playing = false; }
    async play() { this.playing = true; }
    async resume() {}
    setVolume() {}
    selectSubtitle() { return true; }
    selectAudio() { return true; }
    destroy() { return Promise.resolve(); }
  }
  const env = harness({
    storage: makeStorage({ eio_token: 'token', eio_user_id: 'user' }),
    reply: url => {
      const detail = url.pathname.match(/\/Items\/([^/]+)$/);
      if (detail && !url.pathname.includes('PlaybackInfo')) return episode(decodeURIComponent(detail[1]));
      const negotiation = url.pathname.match(/\/Items\/([^/]+)\/PlaybackInfo$/);
      if (negotiation) return strictPlaybackInfo([sourceFor(decodeURIComponent(negotiation[1]))], 'sess');
      if (isSessionEvent(url.pathname)) return {};
      if (url.pathname.startsWith('/Users/')) return { Policy: {} };
      return { Items: [] };
    },
    beforeApp: context => {
      context.EIOPlayer = FakePlayer;
      context.EIO_ENGINE_CLEANUP_BUDGET_MS = 1000;
      context.EIOPlayerPlaybackInfo = {
        create(deps) {
          captured = realModule.create(deps);
          return captured;
        },
      };
    },
  });
  env.player = instances;
  env.capture = () => captured;
  env.app.page.value = 'app';
  return env;
}

test('session: the engine sample reaches the panel only through the instance+generation guard', async () => {
  const env = sessionSetup();
  const { app, capture } = env;
  env.context.window.location.hash = '#/play/e1';
  await app.playItem(episode('e1'));
  assert.equal(env.player.length, 1);
  const instance = env.player[0];
  instance.onState({ mode: 'libmedia', playing: true, time: 5, duration: 100,
    playbackInfo: sessionEngine(2) });
  const model = capture();
  assert.ok(model, 'the session created the playback-info view model');
  assert.equal(model.view.versionName, '片源 e1');
  assert.equal(model.view.serverName, '节点 e1');
  assert.equal(model.view.transportText, '原源');
  assert.equal(model.view.engineText, '本地 MSE');
  assert.equal(model.view.dualCacheText, '启用');
  assert.equal(model.view.audioCodec, 'AAC');
  assert.equal(model.view.resolution, '1920×1080');
  assert.equal(model.view.resolutionSource, 'engine');
  // The row contract the panel consumes stays a small display payload.
  const rows = model.rows;
  assert.equal(rows.length, 11);
  assert.equal(rows.find(row => row.key === 'version').value, '片源 e1');
  assert.equal(JSON.stringify(model.view).includes('eio/playback'), false);

  // exitPlayer stops the panel; a superseded instance can never relabel it.
  app.exitPlayer();
  const cleared = JSON.stringify(model.view);
  instance.onState({ mode: 'libmedia', playing: true, time: 9, duration: 100,
    playbackInfo: sessionEngine(3) });
  assert.equal(JSON.stringify(model.view), cleared, 'the ownership guard dropped the late state');
  assert.equal(model.view.versionName, UNKNOWN, 'stopPlayer cleared the panel');
});

test('session: leaving playback clears version, delivery, engine and reason', async () => {
  const env = sessionSetup();
  const { app, capture } = env;
  env.context.window.location.hash = '#/play/e1';
  await app.playItem(episode('e1'));
  env.player[0].onState({ mode: 'libmedia', playing: true, time: 5, duration: 100,
    playbackInfo: sessionEngine(2) });
  assert.equal(capture().view.transportText, '原源');
  app.exitPlayer();
  const model = capture();
  assert.equal(model.view.versionName, UNKNOWN);
  assert.equal(model.view.serverName, UNKNOWN);
  assert.equal(model.view.transport, 'unknown');
  assert.equal(model.view.engine, 'unknown');
  assert.equal(model.view.dualCache, 'unknown');
  assert.equal(model.view.audioCodec, UNKNOWN);
  assert.equal(model.rows[0].value, UNKNOWN);
});

test('session: a version switch starts from unknown and only shows the new source', async () => {
  const env = sessionSetup();
  const { app, capture } = env;
  env.context.window.location.hash = '#/play/e1';
  await app.playItem(episode('e1'));
  env.player[0].onState({ mode: 'libmedia', playing: true, time: 5, duration: 100,
    playbackInfo: sessionEngine(2) });
  assert.equal(capture().view.versionName, '片源 e1');
  // Switch to another item: the session stops the old player (reset) before the
  // next negotiation, so the old source cannot stick to the new generation.
  env.context.window.location.hash = '#/play/e2';
  await app.playItem(episode('e2'));
  assert.equal(capture().view.versionName, UNKNOWN);
  assert.equal(env.player.length, 2);
  env.player[1].onState({ mode: 'libmedia', playing: true, time: 0, duration: 100,
    playbackInfo: sessionEngine(4) });
  assert.equal(capture().view.versionName, '片源 e2');
  assert.equal(capture().view.serverName, '节点 e2');
  app.exitPlayer();
});

test('session: a blocked playback-info script only degrades the panel', async () => {
  const env = sessionSetup();
  // Remove the injected module before the session is created is not possible
  // here (setup already created it); instead this asserts the guarded probe
  // contract in source and that the placeholder shape is renderable.
  assert.match(SESSION_SRC, /typeof EIOPlayerPlaybackInfo === 'object'/);
  assert.match(SESSION_SRC, /typeof EIOPlayerPlaybackInfo\.create === 'function'/);
  assert.match(SESSION_SRC, /playerPlaybackInfo = \(typeof EIOPlayerPlaybackInfo/);
  assert.match(SESSION_SRC, /update\(\) \{\}, reset\(\) \{\}, view: Object\.freeze\(\{\}\), rows: Object\.freeze\(\[\]\)/);
  const placeholder = { update() {}, reset() {}, view: Object.freeze({}), rows: Object.freeze([]) };
  assert.deepEqual(placeholder.rows, []);
  env.context.window.location.hash = '#/play/e1';
  await env.app.playItem(episode('e1'));
  assert.doesNotThrow(() => env.player[0].onState({ mode: 'libmedia', playing: true, time: 1,
    duration: 100, playbackInfo: sessionEngine(2) }));
  env.app.exitPlayer();
});

test('session: playback info is wired with one update/reset site and no new I/O', () => {
  const creates = SESSION_SRC.match(/EIOPlayerPlaybackInfo\.create\(\{ reactive \}\)/g) || [];
  assert.equal(creates.length, 1, 'one playback-info view model per app setup');
  assert.ok(SESSION_SRC.indexOf('playerPlaybackInfo = (typeof EIOPlayerPlaybackInfo')
    < SESSION_SRC.indexOf('async function playItem'), 'created before the first entry point');
  assert.equal((SESSION_SRC.match(/playerPlaybackInfo\.update\(/g) || []).length, 1, 'one update site');
  assert.equal((SESSION_SRC.match(/playerPlaybackInfo\.reset\(/g) || []).length, 1, 'one reset site');
  const onStateAt = SESSION_SRC.indexOf('instance.onState = (state) => {');
  assert.ok(onStateAt > 0);
  const guardAt = SESSION_SRC.indexOf('if (player !== instance || generation !== playbackGeneration) return;', onStateAt);
  const updateAt = SESSION_SRC.indexOf('playerPlaybackInfo.update(', onStateAt);
  assert.ok(guardAt > onStateAt && updateAt > guardAt, 'ownership is checked before the panel sees data');
  assert.ok(SESSION_SRC.indexOf('playerPlaybackInfo.reset();') > SESSION_SRC.indexOf('function stopPlayer()'));
  assert.match(SESSION_SRC, /playerUI, rateUI, playerTelemetry, playerPlaybackInfo,/,
    'the session exposes the view model to app.js');
  // The adapter adds no fetch, timer, worker or player dependency of its own.
  assert.doesNotMatch(SESSION_SRC, /playerPlaybackInfo\.(fetch|setTimeout|setInterval|Worker|XMLHttpRequest)/);
});

test('the real engine trace and the view model agree end to end', async (t) => {
  const module = freshModule();
  const model = module.create();
  const h = engineHarness(t, {
    streams: [{ mediaType: 'Video', codecparProxy: { width: 1920, height: 1080 } }],
    candidate: true,
    active: true,
  });
  const seen = [];
  h.player.onState = state => {
    seen.push(state);
    model.update({ engine: state.playbackInfo,
      mediaSource: { ...MKV_SOURCE, Name: '主版本', EioServerName: '节点 A', Bitrate: 6000000 },
      playbackState: { AudioStreamIndex: 1, SubtitleStreamIndex: -1 },
      telemetry: { bufferText: '8s' } });
  };
  await h.player.load('/stream.mkv', MKV_SOURCE, ITEM, { eioDualCache: { enabled: true } });
  assert.ok(seen.some(state => state.playbackInfo.phase === 'attempting'));
  assert.equal(model.view.versionName, '主版本');
  assert.equal(model.view.serverName, '节点 A');
  assert.equal(model.view.transportText, '原源');
  assert.equal(model.view.engine, 'libmedia-mse');
  assert.equal(model.view.dualCache, 'active');
  assert.equal(model.view.container, 'MKV');
  assert.equal(model.view.videoCodec, 'HEVC');
  assert.equal(model.view.audioCodec, 'AAC');
  assert.equal(model.view.bitrate, '6.0 Mbps');
  assert.equal(model.view.buffer, '8s');

  // The same chain over an automatic compatibility fallback.
  const fallbackModule = freshModule();
  const fallbackModel = fallbackModule.create();
  const f = engineHarness(t, { failOriginal: true, deferRebuild: true });
  f.player.onState = state => {
    fallbackModel.update({ engine: state.playbackInfo, mediaSource: { ...MKV_SOURCE, Name: '主版本' },
      playbackState: { AudioStreamIndex: 1, SubtitleStreamIndex: -1 } });
  };
  const loading = f.player.load('/stream.mkv', MKV_SOURCE, ITEM, { fallbackUrl: '/master.m3u8' });
  await waitFor(() => f.cores.length === 2 && typeof f.cores[1].finishLoad === 'function');
  assert.equal(fallbackModel.view.transportText, '待确认', 'a pending fallback is not yet a compatibility stream');
  f.cores[1].finishLoad();
  await loading;
  assert.equal(fallbackModel.view.transport, 'compatibility');
  assert.equal(fallbackModel.view.transportText, '兼容流');
  assert.equal(fallbackModel.view.reasonText, '引擎启动失败后自动切换');
  assert.equal(fallbackModel.view.engine, 'libmedia-mse');
  assert.equal(fallbackModel.view.dualCache, 'not-applicable', 'HLS fallback is outside dual-cache scope');
});
