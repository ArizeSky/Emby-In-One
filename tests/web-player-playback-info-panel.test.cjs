'use strict';
/* Plan C2: playback information panel (template + wiring + display contract).
 *
 * These tests cover what can be verified without a browser and without real
 * media: the panel markup contract in web.html (one accessible trigger in the
 * shared player menu slot, normalized rows, no raw source fields), the app.js
 * wiring (view model destructured from the session and rendered through the
 * existing menu state machine, no request/timer of its own), the
 * player-progress.css surface (existing `.eio-menu` shell, two-column label /
 * value grid, mobile fallback, no theme-package redefinition) and the
 * state-to-row mapping of the normalized view model for the paths the panel
 * must display (original source, compatibility fallback, unknown/reset).
 *
 * Not covered here (reported separately, never claimed by this file): real
 * browser layout, real engine execution, real libmedia MSE/decoder runs,
 * theme-package rendering and mobile devices.
 */

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const WEB_DIR = path.join(__dirname, '..', 'public', 'web');
const HTML_SRC = fs.readFileSync(path.join(WEB_DIR, 'web.html'), 'utf8');
const APP_SRC = fs.readFileSync(path.join(WEB_DIR, 'app.js'), 'utf8');
const CSS_SRC = fs.readFileSync(path.join(WEB_DIR, 'player-progress.css'), 'utf8');
const INFO_PATH = path.join(WEB_DIR, 'player-playback-info.js');

const DASH = '\u2014';

// The panel and its trigger are one block in the player top bar; slice it out so
// "the panel does not render raw fields" is asserted on the real subtree only.
function panelRegion() {
  const marker = '<!-- Playback information (plan C2)';
  const start = HTML_SRC.indexOf(marker);
  assert.notEqual(start, -1, 'the panel block marker exists in web.html');
  const end = HTML_SRC.indexOf("\n        </div>\n\n        <div v-if=\"playerUI.status==='loading'\"", start);
  assert.notEqual(end, -1, 'the panel block ends before the loading overlay');
  return HTML_SRC.slice(start, end);
}

function appBlock(startMarker, endMarker) {
  const start = APP_SRC.indexOf(startMarker);
  const end = APP_SRC.indexOf(endMarker, start);
  assert.notEqual(start, -1, `${startMarker} exists in app.js`);
  assert.notEqual(end, -1, `${endMarker} follows it`);
  return APP_SRC.slice(start, end);
}

function freshInfo() {
  delete require.cache[require.resolve(INFO_PATH)];
  return require(INFO_PATH);
}

// Row contract the template consumes: frozen display rows with a stable key,
// a Chinese label and an already-formatted value. `source` is the provenance
// marker the template turns into a badge.
function rowMap(model) {
  const map = {};
  for (const row of model.rows) {
    assert.equal(typeof row.key, 'string');
    assert.ok(row.key.length > 0);
    assert.equal(typeof row.label, 'string');
    assert.ok(row.label.length > 0);
    assert.equal(typeof row.value, 'string');
    assert.ok(row.value.length > 0);
    assert.ok(
      row.source === null || row.source === 'source' || row.source === 'engine' || row.source === 'unknown',
      `row ${row.key} carries a known provenance marker, got ${row.source}`,
    );
    map[row.key] = row;
  }
  return map;
}

function confirmed(overrides) {
  return {
    generation: 7,
    phase: 'confirmed',
    branch: 'original',
    engineKind: 'native',
    mse: false,
    hls: false,
    width: 1920,
    height: 1080,
    dualCache: null,
    reason: 'unknown',
    ...overrides,
  };
}

function selectedVersion() {
  return {
    Id: 'src-a',
    Name: '4K 版本',
    EioServerName: '节点一',
    Container: 'mkv',
    Bitrate: 8000000,
    MediaStreams: [
      { Type: 'Video', Index: 0, Codec: 'hevc', Width: 1920, Height: 1080, VideoRange: 'HDR10' },
      { Type: 'Audio', Index: 2, Codec: 'eac3', Channels: 6, DisplayTitle: '国语 5.1' },
    ],
    DirectStreamUrl: '/Videos/123/stream.mkv?api_key=should-never-render',
  };
}

/* ------------------------------------------------------------ web.html ---- */

test('the zero-build script list loads the view model before the player session', () => {
  const infoIndex = HTML_SRC.indexOf('<script src="/web/web/player-playback-info.js?v=v1.4.4-rc6"></script>');
  const libmediaIndex = HTML_SRC.indexOf('<script src="/web/web/player-libmedia.js?v=v1.4.4-rc6"></script>');
  const sessionIndex = HTML_SRC.indexOf('<script src="/web/web/playback-session.js?');
  const appIndex = HTML_SRC.indexOf('<script src="/web/web/app.js?');
  assert.ok(infoIndex > 0, 'the module has a script tag');
  assert.ok(infoIndex < libmediaIndex, 'the module loads before the engine');
  assert.ok(infoIndex < sessionIndex, 'the module loads before the session that samples it');
  assert.ok(infoIndex < appIndex, 'the module loads before the app');
});

test('one accessible trigger opens the panel through the shared menu slot', () => {
  const region = panelRegion();
  assert.match(region, /aria-label="播放信息"/);
  assert.match(region, /aria-haspopup="dialog"/);
  assert.match(region, /aria-controls="eio-playback-info-panel"/);
  assert.match(region, /:aria-expanded="playerUI\.openMenu==='playback-info' \? 'true' : 'false'"/);
  assert.match(region, /@click="togglePlaybackInfo\(\)"/);
  assert.match(region, /id="eio-playback-info-panel"/);
  assert.match(region, /role="region" aria-label="播放信息"/);
  // The panel inherits closing from the shared menu state, including Esc.
  assert.match(region, /v-if="playerUI\.openMenu==='playback-info'"/);
  assert.match(region, /@keydown\.esc\.stop="closePlaybackInfo\(\)"/);
  assert.match(region, /aria-label="关闭播放信息面板"/);
});

test('the panel renders only the normalized display rows', () => {
  const region = panelRegion();
  assert.match(region, /v-for="row in playerPlaybackInfo\.rows" :key="row\.key"/);
  assert.match(region, /\{\{ row\.label \}\}/);
  assert.match(region, /\{\{ row\.value \}\}/);
  // Provenance is a badge, never a second copy of the raw value.
  assert.match(region, /row\.source==='source' \|\| row\.source==='engine'/);
  assert.match(region, /来源/);
  assert.match(region, /引擎/);
  // Unknown values keep the em dash from the view model.
  assert.match(region, /\u2014/);
  // No raw playback identifiers, URLs, headers or telemetry internals reach the
  // panel: it consumes the view model only.
  for (const forbidden of ['playSrc', 'playerTelemetry', 'api_key', 'DirectStreamUrl', 'Bearer', ':src=', 'href=']) {
    assert.equal(region.includes(forbidden), false, `panel must not render ${forbidden}`);
  }
});

/* -------------------------------------------------------------- app.js ---- */

test('app.js destructures the view model from the session and exposes it', () => {
  const destructure = appBlock('playerContainer, playerUI, playerTelemetry,', '} = EIOPlaybackSession.create({');
  assert.match(destructure, /playerPlaybackInfo/, 'the session view model is destructured');
  const returned = appBlock('handoff, detailHandoffPanel, openDetailHandoff,', '};\n    },\n  });');
  assert.match(returned, /playerPlaybackInfo, togglePlaybackInfo, closePlaybackInfo/);
});

test('the panel toggle uses the existing menu state machine, not a second menu', () => {
  const wiring = appBlock('/* ---- playback information panel (plan C2) ---- */', '/* ---- lifecycle ---- */');
  assert.match(wiring, /function togglePlaybackInfo\(\)/);
  assert.match(wiring, /function closePlaybackInfo\(\)/);
  assert.match(wiring, /playerUI\.toggleMenu\('playback-info'\)/);
  assert.match(wiring, /playerUIValue\('openMenu'\) === 'playback-info'/);
  assert.match(wiring, /playerUI\.closeMenu\(\)/);
  // No request, timer or storage of its own: the session owns the sampling.
  for (const forbidden of ['fetch(', 'setInterval', 'setTimeout', 'localStorage']) {
    assert.equal(wiring.includes(forbidden), false, `panel wiring must not use ${forbidden}`);
  }
});

/* ---------------------------------------------------------------- CSS ----- */

test('the panel reuses the player menu surface and keeps the theme contract', () => {
  assert.match(CSS_SRC, /\.eio-menu\.eio-playback-info-panel \{/);
  const panelRule = CSS_SRC.slice(
    CSS_SRC.indexOf('.eio-menu.eio-playback-info-panel {'),
    CSS_SRC.indexOf('}', CSS_SRC.indexOf('.eio-menu.eio-playback-info-panel {')),
  );
  assert.match(panelRule, /top: calc\(100% \+ 8px\)/, 'the panel opens downward from the top bar');
  assert.match(panelRule, /width: min\(340px, calc\(100vw - 32px\)\)/, 'the panel stays inside the viewport');
  assert.match(CSS_SRC, /\.eio-playback-info-list \{\n  display: grid;\n  grid-template-columns: auto minmax\(0, 1fr\);/);
  assert.match(CSS_SRC, /\.eio-playback-info-list dd \{/);
  assert.match(CSS_SRC, /\.eio-playback-info-badge \{/);
  assert.match(CSS_SRC, /\.eio-playback-info-hint \{/);
  // The panel must not redefine the theme-package control variables.
  const panelSection = CSS_SRC.slice(CSS_SRC.indexOf('/* ---- playback information panel (plan C2)'));
  assert.equal(panelSection.includes('--eio-progress-'), false);
  assert.equal(panelSection.includes('--ac:'), false);
  // Mobile: one column so a long codec name cannot squeeze the label.
  assert.match(panelSection, /@media \(max-width: 640px\) \{\n  \.eio-playback-info-list \{ grid-template-columns: minmax\(0, 1fr\)/);
});

/* ------------------------------------------------- normalized state map --- */

test('an original-source native play maps to the expected rows', () => {
  const info = freshInfo();
  const model = info.create({});
  model.update({
    engine: confirmed(),
    mediaSource: selectedVersion(),
    playbackState: { AudioStreamIndex: 2, SubtitleStreamIndex: -1 },
    telemetry: { bufferText: '12.4s' },
  });
  const rows = rowMap(model);
  assert.deepEqual(Object.keys(rows), [
    'version', 'server', 'transport', 'engine', 'reason', 'container',
    'videoCodec', 'audioCodec', 'bitrate', 'buffer', 'dualCache',
  ]);
  assert.equal(rows.version.value, '4K 版本');
  assert.equal(rows.server.value, '节点一');
  assert.equal(rows.transport.value, '原源');
  assert.equal(rows.engine.value, '原生视频');
  assert.equal(rows.reason.value, DASH, 'a non-compat source has no fallback reason');
  assert.equal(rows.container.value, 'MKV');
  assert.equal(rows.videoCodec.value, 'HEVC');
  assert.equal(rows.videoCodec.source, 'source');
  assert.equal(rows.audioCodec.value, 'EAC3');
  assert.equal(rows.bitrate.value, '8.0 Mbps');
  assert.equal(rows.buffer.value, '12.4s');
  assert.equal(rows.dualCache.value, '不适用', 'a native path is not an MSE dual-cache candidate');
  // The raw selected version never leaves the projector: no URL, no credential.
  const serialized = JSON.stringify(model.view);
  assert.equal(serialized.includes('should-never-render'), false);
  assert.equal(serialized.includes('api_key'), false);
  assert.equal(serialized.includes('/Videos/'), false);
});

test('a confirmed compatibility fallback shows the engine and the finite reason', () => {
  const info = freshInfo();
  const model = info.create({});
  model.update({
    engine: confirmed({
      branch: 'compatibility',
      engineKind: 'libmedia',
      mse: true,
      hls: false,
      width: 1280,
      height: 720,
      reason: 'engine-start-failed',
      dualCache: { requested: true, api: 'available', candidate: true, active: true },
    }),
    mediaSource: selectedVersion(),
    playbackState: { AudioStreamIndex: 2, SubtitleStreamIndex: -1 },
    telemetry: { bufferText: '4.0s' },
  });
  const rows = rowMap(model);
  assert.equal(rows.transport.value, '兼容流');
  assert.equal(rows.engine.value, '本地 MSE');
  assert.equal(rows.reason.value, '引擎启动失败后自动切换');
  assert.equal(rows.dualCache.value, '启用');
  // Confirmed engine resolution is marked as engine-confirmed, not source data.
  assert.equal(model.view.resolution, '1280\u00d7720');
  assert.equal(model.view.resolutionSource, 'engine');
});

test('an unconfirmed attempt shows pending transport and dashes, never the previous source', () => {
  const info = freshInfo();
  const model = info.create({});
  model.update({
    engine: confirmed(),
    mediaSource: selectedVersion(),
    playbackState: { AudioStreamIndex: 2, SubtitleStreamIndex: -1 },
  });
  model.update({
    engine: {
      generation: 8, phase: 'attempting', branch: 'original', engineKind: 'unknown',
      mse: null, hls: null, width: null, height: null, dualCache: null, reason: 'unknown',
    },
    mediaSource: selectedVersion(),
    playbackState: { AudioStreamIndex: 2, SubtitleStreamIndex: -1 },
  });
  const rows = rowMap(model);
  assert.equal(rows.transport.value, '待确认');
  assert.equal(rows.engine.value, '待确认');
  assert.equal(rows.reason.value, DASH);
  assert.equal(rows.dualCache.value, DASH, 'an unconfirmed engine cannot claim dual-cache state');
});

test('a reset player returns every panel row to unknown instead of stale values', () => {
  const info = freshInfo();
  const model = info.create({});
  model.update({
    engine: confirmed(),
    mediaSource: selectedVersion(),
    playbackState: { AudioStreamIndex: 2, SubtitleStreamIndex: -1 },
    telemetry: { bufferText: '9.0s' },
  });
  model.reset();
  const rows = rowMap(model);
  assert.equal(rows.version.value, DASH);
  assert.equal(rows.server.value, DASH);
  assert.equal(rows.container.value, DASH);
  assert.equal(rows.buffer.value, DASH);
  assert.equal(rows.transport.value, '待确认');
  assert.equal(rows.dualCache.value, DASH);
});
