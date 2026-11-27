'use strict';
/* Plan §A2 (40-51): external playback handoff controller + Web wiring.
 *
 * Covered here, with no browser and no real upstream:
 *  - the frozen UMD surface of public/web/playback-handoff.js and its
 *    create({api, ref, platform, location, clipboard, open, now, ...}) shape;
 *  - the request state machine: exact POST path/body, delayed responses,
 *    superseded (version change) and closed/account-change generations, error
 *    mapping without leaking upstream text, and expired-ticket refresh;
 *  - `new URL(MediaPath, origin)` validation (origin, media prefix, single
 *    api_key, no fragment/userinfo/encoded dot segments, version echo);
 *  - single-encoding of `iina://open?url=...`, platform gating and the frozen
 *    scheme allow-table;
 *  - copy success, clipboard-unavailable fallback and the selectable link;
 *  - app.js wiring for both entries (detail item/version, series guidance,
 *    player snapshot/error retry context) and the markup/binding contract in
 *    web.html (panel states, Esc, both entries, script order).
 *
 * Not covered here (reported separately, never claimed by this file): a real
 * macOS IINA launch, real clipboard permissions, real server tickets (A1) and
 * real media playback in an external player.
 */
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { harness, makeStorage } = require('./web-ui-harness.cjs');

const WEB_DIR = path.join(__dirname, '..', 'public', 'web');
const MODULE_PATH = path.join(WEB_DIR, 'playback-handoff.js');
const HTML_PATH = path.join(WEB_DIR, 'web.html');
const APP_PATH = path.join(WEB_DIR, 'app.js');
const UI_CSS_PATH = path.join(WEB_DIR, 'ui.css');
const MODULE_SRC = fs.readFileSync(MODULE_PATH, 'utf8');
const HTML_SRC = fs.readFileSync(HTML_PATH, 'utf8');
const APP_SRC = fs.readFileSync(APP_PATH, 'utf8');
const UI_CSS_SRC = fs.readFileSync(UI_CSS_PATH, 'utf8');

const ORIGIN = 'https://web.example.test';
const NOW = Date.parse('2026-11-27T12:00:00Z');
const ISSUE_PREFIX = '/eio/handoff/v1/Items/';
const MEDIA_PREFIX = '/eio/handoff/v1/Media/';
const IINA_PREFIX = 'iina://open?url=';

function freshModule() {
  delete require.cache[require.resolve(MODULE_PATH)];
  return require(MODULE_PATH);
}

function refStub(value) { return { value }; }

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

// A contract-shaped A1 issue response: same-origin relative MediaPath, echoed
// virtual source id and a pending-activation deadline two minutes ahead.
function payload(overrides = {}) {
  return Object.assign({
    MediaPath: MEDIA_PREFIX + 'media-1/video.mp4?api_key=ticket-1',
    MediaSourceId: 'src-a',
    OpenBefore: new Date(NOW + 120000).toISOString(),
  }, overrides);
}

function setup(options = {}) {
  const mod = freshModule();
  const calls = [];
  const state = {
    now: options.now === undefined ? NOW : options.now,
    account: options.account === undefined ? 'user-1' : options.account,
    opened: [],
  };
  const clipboardCalls = [];
  let clipboard = options.clipboard;
  if (clipboard === undefined) {
    clipboard = { writeText: value => { clipboardCalls.push(value); return Promise.resolve(); } };
  }
  const respond = options.respond || (() => payload());
  const handoff = mod.create({
    api: (requestPath, requestOptions) => {
      calls.push({ path: requestPath, options: requestOptions });
      return respond(requestPath, requestOptions, calls.length);
    },
    ref: refStub,
    platform: options.platform || 'macos',
    location: { origin: options.origin || ORIGIN },
    clipboard,
    open: url => state.opened.push(url),
    now: () => state.now,
    getAccountKey: () => state.account,
  });
  return {
    mod, handoff, calls, state, clipboardCalls,
    setNow: value => { state.now = value; },
  };
}

/* ------------------------------------------------------------ UMD shape */

test('module is a single-factory UMD export with a frozen allow-table', () => {
  const api = freshModule();
  assert.equal(typeof api.create, 'function');
  assert.ok(Object.isFrozen(api), 'the export surface is frozen');
  assert.equal(globalThis.EIOPlaybackHandoff, api, 'the CommonJS/global export is set');
  assert.equal((MODULE_SRC.match(/function create\s*\(/g) || []).length, 1, 'exactly one factory');
  assert.ok(Object.isFrozen(api.STATUS));
  assert.ok(Object.isFrozen(api.PLATFORM));
  assert.ok(Object.isFrozen(api.SCHEMES));
  assert.ok(Object.isFrozen(api.SCHEMES.iina));
  assert.deepEqual(Object.keys(api.SCHEMES), ['iina'], 'the first version allows IINA only');
  assert.equal(api.issueMethod, 'POST');
  assert.equal(api.mediaMethod, 'GET');
  assert.equal(api.mediaPrefix, MEDIA_PREFIX);
  assert.equal(api.detectPlatform({ userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)' }), 'macos');
  assert.equal(api.detectPlatform({ platform: 'Win32' }), 'windows');
  assert.equal(api.detectPlatform({ platform: 'Linux x86_64' }), 'linux');
  assert.equal(api.detectPlatform({}), 'other');
});

test('a window-rooted page exports on window even when it differs from globalThis', () => {
  const windowObject = {};
  const context = vm.createContext({ console, window: windowObject });
  vm.runInContext(MODULE_SRC, context);
  const globalObject = vm.runInContext('globalThis', context);
  assert.equal(typeof windowObject.EIOPlaybackHandoff.create, 'function');
  assert.equal(globalObject.EIOPlaybackHandoff, undefined, 'the export stays on window');
});

test('a controller reports the idle shape before any request', () => {
  const { handoff } = setup();
  assert.equal(handoff.status, 'idle');
  assert.equal(handoff.panel, null);
  assert.equal(handoff.link, '');
  assert.equal(handoff.error, '');
  assert.equal(handoff.guidance, '');
  assert.equal(handoff.copyLabel, '复制链接');
  assert.ok(Object.isFrozen(handoff), 'the controller instance is frozen');
  for (const method of ['open', 'refresh', 'close', 'copyLink', 'openWith', 'dispose', 'buildOpenUrl']) {
    assert.equal(typeof handoff[method], 'function', method);
  }
});

/* ------------------------------------------------------- issue request */

test('issuing a ticket is a POST to the fixed path with the virtual version id', async () => {
  const { handoff, calls } = setup();
  await handoff.open({ panel: 'detail', itemId: 'item 1', mediaSourceId: 'src-a' });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].path, ISSUE_PREFIX + 'item%201');
  assert.equal(calls[0].options.method, 'POST');
  assert.deepEqual(JSON.parse(calls[0].options.body), { MediaSourceId: 'src-a' });
  assert.ok(calls[0].options.signal, 'the request carries an abort signal');
  assert.equal(handoff.status, 'ready');
  assert.equal(handoff.panel, 'detail');
  assert.equal(handoff.itemId, 'item 1');
  assert.equal(handoff.mediaSourceId, 'src-a');
  assert.equal(handoff.link, ORIGIN + MEDIA_PREFIX + 'media-1/video.mp4?api_key=ticket-1');
  assert.equal(handoff.mediaMethod, 'GET');
  assert.match(handoff.expiryText, /^链接有效期至 \d{2}:\d{2}:\d{2}/);
  assert.ok(!calls.some(call => call.path.indexOf('/Media/') !== -1), 'the media address is never fetched');
});

test('the MediaSourceId field is omitted when no version is requested', async () => {
  const { handoff, calls } = setup({ respond: () => payload({ MediaSourceId: 'src-chosen' }) });
  await handoff.open({ panel: 'player', itemId: 'episode-1' });
  assert.deepEqual(JSON.parse(calls[0].options.body), {}, 'an empty body is still valid JSON');
  assert.equal(handoff.status, 'ready');
  assert.equal(handoff.mediaSourceId, 'src-chosen', 'the server-chosen version is reported back');
});

test('a delayed response stays loading until it arrives, then becomes ready', async () => {
  const pending = deferred();
  const { handoff } = setup({ respond: () => pending.promise });
  const opening = handoff.open({ panel: 'player', itemId: 'episode-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.status, 'loading');
  assert.equal(handoff.link, '');
  pending.resolve(payload());
  await opening;
  assert.equal(handoff.status, 'ready');
  assert.match(handoff.link, /api_key=ticket-1$/);
});

test('a superseded version request aborts and its late response is discarded', async () => {
  const first = deferred();
  const second = deferred();
  let serial = 0;
  const { handoff, calls } = setup({ respond: () => (++serial === 1 ? first.promise : second.promise) });
  const firstOpen = handoff.open({ panel: 'detail', itemId: 'item-a', mediaSourceId: 'src-a' });
  const secondOpen = handoff.open({ panel: 'detail', itemId: 'item-b', mediaSourceId: 'src-b' });
  assert.equal(calls.length, 2);
  assert.equal(calls[0].options.signal.aborted, true, 'the old request was cancelled');
  first.resolve(payload({ MediaSourceId: 'src-a', MediaPath: MEDIA_PREFIX + 'a/video.mp4?api_key=t-a' }));
  await firstOpen;
  assert.equal(handoff.status, 'loading', 'the late first response cannot overwrite the newer request');
  assert.equal(handoff.link, '');
  assert.equal(handoff.itemId, 'item-b');
  second.resolve(payload({ MediaSourceId: 'src-b', MediaPath: MEDIA_PREFIX + 'b/video.mp4?api_key=t-b' }));
  await secondOpen;
  assert.equal(handoff.status, 'ready');
  assert.match(handoff.link, /\/Media\/b\/video\.mp4/);
  assert.equal(handoff.mediaSourceId, 'src-b');
});

test('closing while a response is in flight leaves no URL behind', async () => {
  const pending = deferred();
  const { handoff, calls } = setup({ respond: () => pending.promise });
  const opening = handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  handoff.close();
  pending.resolve(payload());
  await opening;
  assert.equal(calls[0].options.signal.aborted, true);
  assert.equal(handoff.status, 'idle');
  assert.equal(handoff.panel, null);
  assert.equal(handoff.link, '');
  assert.equal(handoff.error, '');
});

test('an account change mid-flight rejects the old account ticket', async () => {
  const pending = deferred();
  const { handoff, state } = setup({ respond: () => pending.promise });
  const opening = handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  state.account = 'user-2';
  pending.resolve(payload());
  await opening;
  assert.equal(handoff.status, 'error');
  assert.match(handoff.error, /账号/);
  assert.equal(handoff.link, '');
});

test('server failures map to safe messages that never echo upstream text', async () => {
  const busy = setup({ respond: () => Promise.reject(Object.assign(new Error('boom'), { status: 429 })) });
  await busy.handoff.open({ panel: 'detail', itemId: 'item-1' });
  assert.equal(busy.handoff.status, 'error');
  assert.match(busy.handoff.error, /占用已满/);

  const expiredSession = setup({ respond: () => Promise.reject(Object.assign(new Error('401'), { status: 401 })) });
  await expiredSession.handoff.open({ panel: 'detail', itemId: 'item-1' });
  assert.match(expiredSession.handoff.error, /登录状态已失效/);

  const leaky = setup({
    respond: () => Promise.reject(Object.assign(
      new Error('500: https://upstream.example/stream?api_key=secret'), { status: 500 })),
  });
  await leaky.handoff.open({ panel: 'detail', itemId: 'item-1' });
  assert.equal(leaky.handoff.status, 'error');
  assert.doesNotMatch(leaky.handoff.error, /https?:|api_key|secret|upstream/i);
});

/* ---------------------------------------------------- URL validation */

test('invalid MediaPath responses are rejected instead of exposed', async () => {
  const cases = [
    ['absolute URL', 'https://evil.example' + MEDIA_PREFIX + 'm/video.mp4?api_key=x'],
    ['protocol relative', '//evil.example' + MEDIA_PREFIX + 'm/video.mp4?api_key=x'],
    ['relative without slash', 'eio/handoff/v1/Media/m/video.mp4?api_key=x'],
    ['wrong prefix', '/other/path/video.mp4?api_key=x'],
    ['missing api_key', MEDIA_PREFIX + 'm/video.mp4'],
    ['duplicate api_key', MEDIA_PREFIX + 'm/video.mp4?api_key=x&api_key=y'],
    ['empty api_key', MEDIA_PREFIX + 'm/video.mp4?api_key='],
    ['fragment', MEDIA_PREFIX + 'm/video.mp4?api_key=x#frag'],
    ['encoded dot segments', MEDIA_PREFIX + 'm/%2e%2e/video.mp4?api_key=x'],
    ['backslash', MEDIA_PREFIX + 'm\\video.mp4?api_key=x'],
  ];
  for (const [label, badPath] of cases) {
    const { handoff } = setup({ respond: () => payload({ MediaPath: badPath }) });
    await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
    assert.equal(handoff.status, 'error', label);
    assert.equal(handoff.link, '', label + ': no URL is exposed');
    assert.ok(handoff.error, label + ': a safe error message is shown');
    assert.equal(handoff.panel, 'detail', label + ': the panel stays open for a retry');
  }
});

test('a version echo that contradicts the request is rejected', async () => {
  const { handoff } = setup({ respond: () => payload({ MediaSourceId: 'src-other' }) });
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.status, 'error');
  assert.match(handoff.error, /版本/);
  assert.equal(handoff.link, '');
});

test('a response without OpenBefore stays usable but has no expiry text', async () => {
  const body = payload();
  delete body.OpenBefore;
  const { handoff } = setup({ respond: () => body });
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.status, 'ready');
  assert.equal(handoff.openBefore, null);
  assert.equal(handoff.expired, false);
  assert.equal(handoff.expiryText, '');
});

/* ------------------------------------------- scheme table and encoding */

test('the launch URL encodes the absolute address exactly once', async () => {
  const mediaPath = MEDIA_PREFIX + 'media-1/video%20x.mp4?api_key=a%2Bb';
  const { handoff } = setup({ respond: () => payload({ MediaPath: mediaPath }) });
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.link, ORIGIN + mediaPath);
  const built = handoff.buildOpenUrl('iina');
  assert.ok(built.startsWith(IINA_PREFIX));
  const encoded = built.slice(IINA_PREFIX.length);
  assert.equal(decodeURIComponent(encoded), handoff.link, 'one decode restores the absolute address');
  assert.equal(encoded, encodeURIComponent(handoff.link), 'one encode only');
  assert.notEqual(encoded, encodeURIComponent(encodeURIComponent(handoff.link)), 'not double encoded');
  assert.equal(encoded.indexOf('&'), -1, 'query separators are encoded');
  assert.equal(encoded.indexOf('?'), -1, 'the inner query is encoded');
  assert.ok(encoded.indexOf('ticket') === -1 && encoded.indexOf('a%252Bb') !== -1);
});

test('IINA is only offered on macOS and unknown schemes are refused', async () => {
  const mac = setup({ platform: 'macos' });
  await mac.handoff.open({ panel: 'player', itemId: 'episode-1', mediaSourceId: 'src-a' });
  assert.equal(mac.handoff.platform, 'macos');
  assert.deepEqual(mac.handoff.schemes, [{ id: 'iina', label: 'IINA' }]);
  assert.equal(mac.handoff.openWith('vlc'), false, 'a scheme outside the allow-table is refused');
  assert.equal(mac.state.opened.length, 0);
  assert.equal(mac.handoff.openWith('iina'), true);
  assert.deepEqual(mac.state.opened, [mac.handoff.buildOpenUrl('iina')]);
  assert.equal(mac.calls.length, 1, 'launching does not issue another request');

  for (const platform of ['windows', 'linux', 'other']) {
    const other = setup({ platform });
    await other.handoff.open({ panel: 'player', itemId: 'episode-1', mediaSourceId: 'src-a' });
    assert.equal(other.handoff.platform, platform);
    assert.deepEqual(other.handoff.schemes, [], platform + ': no launch entry');
    assert.equal(other.handoff.buildOpenUrl('iina'), '', platform + ': no URL is built');
    assert.equal(other.handoff.openWith('iina'), false, platform + ': nothing is launched');
    assert.equal(other.state.opened.length, 0);
  }
});

test('launching is impossible before a ticket is ready', async () => {
  const { handoff, state } = setup();
  assert.equal(handoff.openWith('iina'), false);
  assert.equal(handoff.buildOpenUrl('iina'), '');
  assert.equal(state.opened.length, 0);
});

/* ------------------------------------------------------------- expiry */

test('an expired link is never reused and refresh issues a new ticket', async () => {
  let respondWith = () => payload({ OpenBefore: new Date(NOW + 60000).toISOString() });
  const { handoff, calls, setNow } = setup({ respond: () => respondWith() });
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.expired, false);
  setNow(NOW + 120000);
  assert.equal(handoff.expired, true);
  assert.equal(handoff.buildOpenUrl('iina'), '', 'an expired ticket builds no launch URL');
  assert.equal(handoff.openWith('iina'), false);
  assert.equal(await handoff.copyLink(), 'expired');
  assert.equal(handoff.copyState, '', 'an expired link is never copied');
  assert.match(handoff.notice, /过期/);

  respondWith = () => payload({
    OpenBefore: new Date(NOW + 240000).toISOString(),
    MediaPath: MEDIA_PREFIX + 'media-1/video.mp4?api_key=fresh-ticket',
  });
  await handoff.refresh();
  assert.equal(calls.length, 2, 'refresh requests a new ticket');
  assert.equal(handoff.status, 'ready');
  assert.match(handoff.link, /fresh-ticket$/);
  assert.equal(handoff.expired, false);
  assert.equal(await handoff.copyLink(), 'copied');
});

test('retry after an error reissues the same context', async () => {
  let respondWith = () => Promise.reject(Object.assign(new Error('503'), { status: 503 }));
  const { handoff, calls } = setup({ respond: () => respondWith() });
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.status, 'error');
  respondWith = () => payload();
  await handoff.refresh();
  assert.equal(calls.length, 2);
  assert.equal(handoff.status, 'ready');
  assert.match(calls[1].path, /item-1$/);
});

/* ------------------------------------------------------------- copy */

test('copy uses the clipboard when it is available', async () => {
  const { handoff, clipboardCalls } = setup();
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(await handoff.copyLink(), 'copied');
  assert.deepEqual(clipboardCalls, [handoff.link]);
  assert.equal(handoff.copyLabel, '已复制');
  assert.match(handoff.notice, /已复制/);
});

test('without a clipboard the link stays selectable and copy reports the fallback', async () => {
  const unavailable = setup({ clipboard: null });
  await unavailable.handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(await unavailable.handoff.copyLink(), 'unavailable');
  assert.equal(unavailable.handoff.copyLabel, '请手动复制');
  assert.ok(unavailable.handoff.link, 'the selectable short-lived link remains available');
  assert.match(unavailable.handoff.notice, /手动/);

  const denied = setup({ clipboard: { writeText: () => Promise.reject(new Error('denied')) } });
  await denied.handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(await denied.handoff.copyLink(), 'unavailable');
  assert.match(denied.handoff.notice, /手动/);
});

test('copy before a ticket exists does nothing', async () => {
  const { handoff, clipboardCalls } = setup();
  assert.equal(await handoff.copyLink(), 'idle');
  assert.equal(clipboardCalls.length, 0);
});

/* ---------------------------------------------------- guidance/cleanup */

test('a context without an explicit item only shows guidance and issues nothing', async () => {
  const { handoff, calls } = setup();
  await handoff.open({ panel: 'detail', itemId: '', guidance: '请先在剧集列表中选择要播放的具体集' });
  assert.equal(calls.length, 0);
  assert.equal(handoff.status, 'idle');
  assert.equal(handoff.panel, 'detail');
  assert.match(handoff.guidance, /选择/);
  assert.equal(handoff.link, '');
  // A player panel with neither a playing item nor a retry context is guided too.
  await handoff.open({ panel: 'player', itemId: '' });
  assert.equal(calls.length, 0);
  assert.equal(handoff.panel, 'player');
  assert.match(handoff.guidance, /没有可用/);
});

test('close clears the panel, URL and pending context for a fresh open', async () => {
  const { handoff, calls } = setup();
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.ok(handoff.link);
  handoff.close();
  assert.equal(handoff.panel, null);
  assert.equal(handoff.status, 'idle');
  assert.equal(handoff.link, '');
  assert.equal(handoff.itemId, null);
  await handoff.open({ panel: 'detail', itemId: 'item-2', mediaSourceId: 'src-a' });
  assert.equal(calls.length, 2);
  assert.match(calls[1].path, /item-2$/);
  assert.match(handoff.link, /api_key=ticket-1$/);
});

/* ------------------------------------------------ browser-side constraints */

test('the module never touches client storage, routing, telemetry or logs', () => {
  assert.doesNotMatch(MODULE_SRC, /localStorage|sessionStorage/);
  assert.doesNotMatch(MODULE_SRC, /location\s*\.\s*(hash|href|replace)|history\s*\./);
  assert.doesNotMatch(MODULE_SRC, /console\s*\./);
  assert.doesNotMatch(MODULE_SRC, /\bfetch\s*\(/);
  assert.doesNotMatch(MODULE_SRC, /playerTelemetry|EIOPlaybackReporting|reportPlaybackEvent|stopPlayer/);
  assert.doesNotMatch(MODULE_SRC, /Sessions\//);
  // Only the issue endpoint is ever requested by this module.
  assert.match(MODULE_SRC, /ISSUE_PREFIX/);
});

/* -------------------------------------------------- web.html contract */

test('web.html loads the module before app.js with a matching cache buster', () => {
  // The single-link revoke changes this module, so only its cache buster moves;
  // the release version itself is untouched by this work package.
  const scriptTag = /<script src="\/web\/web\/playback-handoff\.js\?v=v1\.4\.4-rc6-handoff1"><\/script>/;
  assert.match(HTML_SRC, scriptTag);
  const handoffIndex = HTML_SRC.search(/playback-handoff\.js/);
  const appIndex = HTML_SRC.search(/\/web\/web\/app\.js/);
  assert.ok(handoffIndex > 0 && appIndex > handoffIndex, 'the module loads before app.js');
  assert.doesNotMatch(HTML_SRC, /v1\.4\.4-rc7|v1\.4\.4-rc8|v1\.5\./i, 'no version bump in this work package');
});

test('web.html has both external-player entries and one shared panel per surface', () => {
  // Detail page entry next to the play action.
  assert.match(HTML_SRC, /@click="openDetailHandoff\(\)"/);
  assert.match(HTML_SRC, /aria-controls="eio-handoff-detail-panel"/);
  assert.match(HTML_SRC, /id="eio-handoff-detail-panel"/);
  assert.match(HTML_SRC, /ref="detailHandoffPanel"/);
  // Player control area and player error tools each expose an entry.
  assert.equal((HTML_SRC.match(/@click="openPlayerHandoff\(\)"/g) || []).length, 2,
    'player control bar and error tools both open the panel');
  assert.match(HTML_SRC, /aria-controls="eio-handoff-player-panel"/);
  assert.match(HTML_SRC, /id="eio-handoff-player-panel"/);
  assert.match(HTML_SRC, /class="eio-menu eio-handoff-panel"/);
  // Both panels are keyboard-operable dialogs/regions that close on Esc.
  assert.equal((HTML_SRC.match(/@keydown\.esc\.stop="closeHandoff\(\)"/g) || []).length, 2);
  assert.equal((HTML_SRC.match(/role="region" aria-label="外部播放器"/g) || []).length, 2);
});

test('the panels request first and only offer IINA/copy once the link is ready', () => {
  // The four states are rendered from the controller state machine.
  assert.equal((HTML_SRC.match(/handoff\.status==='loading'/g) || []).length, 2);
  assert.equal((HTML_SRC.match(/handoff\.status==='error'/g) || []).length, 2);
  assert.equal((HTML_SRC.match(/handoff\.status==='ready'/g) || []).length, 2);
  assert.equal((HTML_SRC.match(/handoff\.guidance/g) || []).length >= 2, true);
  // Launch/copy actions live inside the ready branch and are per-scheme only.
  assert.equal((HTML_SRC.match(/@click="openHandoffWith\(s\.id\)"/g) || []).length, 2);
  assert.equal((HTML_SRC.match(/v-for="s in handoff\.schemes"/g) || []).length, 2);
  assert.equal((HTML_SRC.match(/@click="copyHandoffLink\(\)"/g) || []).length, 2);
  assert.equal((HTML_SRC.match(/@click="refreshHandoff\(\)"/g) || []).length >= 2, true);
  // The selectable short-lived link is the clipboard fallback.
  assert.equal((HTML_SRC.match(/:value="handoff\.link"/g) || []).length, 2);
  // Other panels (the watch-party invite box) also select their input on
  // focus, so this only asserts the two handoff link fields are selectable.
  assert.equal((HTML_SRC.match(/@focus="\$event\.target\.select\(\)"/g) || []).length >= 2, true);
  // A platform without a launch adapter says so instead of showing IINA.
  assert.equal((HTML_SRC.match(/!handoff\.schemes\.length/g) || []).length, 2);
});

test('the player panel reuses the existing menu slot so it stays mutually exclusive', () => {
  assert.match(HTML_SRC, /:aria-expanded="playerUI\.openMenu==='handoff'/);
  assert.match(HTML_SRC, /v-if="playerUI\.openMenu==='handoff'"/);
  // No automatic launch on open: the scheme URL is only built by a click.
  assert.doesNotMatch(HTML_SRC, /openHandoffWith\([^)]*\)[^>]*v-if="handoff\.status==='loading'"/);
});

test('only the minimal handoff layout rules are appended to ui.css', () => {
  assert.match(UI_CSS_SRC, /\.eio-handoff-actions\s*\{/);
  assert.match(UI_CSS_SRC, /\.eio-menu\.eio-handoff-panel\s*\{/);
  assert.match(UI_CSS_SRC, /\.eio-handoff-panel-head\s*\{/);
  assert.match(UI_CSS_SRC, /\.eio-player \.eio-handoff-panel \.eio-hint\s*\{/);
});

/* --------------------------------------------------- app.js wiring */

function handoffApp(replyOverrides = {}) {
  const issued = [];
  const h = harness({
    storage: makeStorage({ eio_token: 'token', eio_user_id: 'user-1' }),
    beforeApp: context => { context.EIOPlaybackHandoff = freshModule(); },
    reply: (url, options) => {
      const pathname = url.pathname;
      if (pathname.startsWith(ISSUE_PREFIX)) {
        const body = options && typeof options.body === 'string' ? JSON.parse(options.body) : {};
        issued.push({ path: pathname, method: options && options.method, body });
        if (replyOverrides[pathname]) return replyOverrides[pathname](body);
        return payload({ MediaSourceId: body.MediaSourceId || 'src-auto' });
      }
      if (replyOverrides[pathname]) return replyOverrides[pathname](null);
      return { Items: [] };
    },
  });
  return { h, issued };
}

function flush() {
  return new Promise(resolve => setImmediate(resolve));
}

test('app.js detail entry issues the ticket for itemDetail.Id + the selected version', async () => {
  const { h, issued } = handoffApp();
  h.app.itemDetail.value = { Id: 'movie-1', Type: 'Movie', MediaSources: [{ Id: 'src-a' }, { Id: 'src-b' }] };
  h.app.currentMediaSourceId.value = 'src-b';
  h.app.openDetailHandoff();
  assert.equal(h.app.handoff.panel, 'detail');
  assert.equal(h.app.handoff.status, 'loading');
  await flush();
  await flush();
  assert.equal(issued.length, 1);
  assert.equal(issued[0].path, ISSUE_PREFIX + 'movie-1');
  assert.equal(issued[0].method, 'POST');
  assert.deepEqual(issued[0].body, { MediaSourceId: 'src-b' });
  assert.equal(h.app.handoff.status, 'ready');
  assert.equal(h.app.handoff.link, 'http://localhost' + MEDIA_PREFIX + 'media-1/video.mp4?api_key=ticket-1');
  // Issuing a ticket is not a playback event.
  assert.ok(!h.calls.some(url => /\/Sessions|\/PlayingItems|\/Progress/.test(url.pathname)),
    'no Sessions/progress traffic is generated');
});

test('app.js guides a series container to pick an episode instead of issuing a ticket', async () => {
  const { h, issued } = handoffApp();
  h.app.itemDetail.value = { Id: 'series-1', Type: 'Series', MediaSources: [] };
  h.app.currentMediaSourceId.value = null;
  h.app.openDetailHandoff();
  await flush();
  assert.equal(issued.length, 0, 'a container never requests a ticket');
  assert.equal(h.app.handoff.panel, 'detail');
  assert.equal(h.app.handoff.status, 'idle');
  assert.match(h.app.handoff.guidance, /选择/);
});

test('app.js player entry follows playingItem + playMediaSourceId', async () => {
  const { h, issued } = handoffApp();
  h.app.playingItem.value = { Id: 'episode-1', MediaSources: [{ Id: 'src-p' }] };
  h.app.playMediaSourceId.value = 'src-p';
  h.app.openPlayerHandoff();
  await flush();
  await flush();
  assert.equal(issued.length, 1);
  assert.equal(issued[0].path, ISSUE_PREFIX + 'episode-1');
  assert.deepEqual(issued[0].body, { MediaSourceId: 'src-p' });
  assert.equal(h.app.handoff.panel, 'player');
  assert.equal(h.app.handoff.status, 'ready');
  assert.equal(h.app.playerUI.isMenuOpen('handoff'), true, 'the player menu slot stays in sync');
});

test('app.js error state reuses playerUI.error.retryContext item/source', async () => {
  const { h, issued } = handoffApp();
  h.app.playerUI.fail('failed', '无法加载播放内容', { item: { Id: 'episode-fail' }, mediaSourceId: 'src-fail' });
  h.app.openPlayerHandoff();
  await flush();
  await flush();
  assert.equal(issued.length, 1);
  assert.equal(issued[0].path, ISSUE_PREFIX + 'episode-fail');
  assert.deepEqual(issued[0].body, { MediaSourceId: 'src-fail' });
  assert.equal(h.app.handoff.status, 'ready');
});

test('app.js close clears the panel, the URL and the shared menu slot', async () => {
  const { h } = handoffApp();
  h.app.playingItem.value = { Id: 'episode-1' };
  h.app.playMediaSourceId.value = 'src-p';
  h.app.openPlayerHandoff();
  await flush();
  await flush();
  assert.ok(h.app.handoff.link);
  h.app.closeHandoff();
  assert.equal(h.app.handoff.panel, null);
  assert.equal(h.app.handoff.link, '');
  assert.equal(h.app.playerUI.isMenuOpen('handoff'), false);
});

test('app.js routes the panel through the controller generation on context changes', () => {
  // The wiring watches the detail item/version and the player item/version and
  // re-issues through the controller instead of editing a stale link.
  assert.match(APP_SRC, /watch\(\[\(\) => itemDetail\.value\?\.Id, currentMediaSourceId\]/);
  assert.match(APP_SRC, /watch\(\[\(\) => playingItem\.value\?\.Id, playMediaSourceId\]/);
  assert.match(APP_SRC, /handoff\.panel === 'player' && open !== 'handoff'/);
  // Clearing on page switch/account exit and unmount, not on a playback event.
  assert.match(APP_SRC, /if \(handoff\) handoff\.close\(\);/);
  assert.match(APP_SRC, /if \(handoff\) handoff\.dispose\(\);/);
  const block = APP_SRC.slice(
    APP_SRC.indexOf('/* ---- external playback handoff'),
    APP_SRC.indexOf('/* ---- lifecycle ----'));
  assert.ok(block.length > 0);
  assert.doesNotMatch(block, /stopPlayer\(|playerUI\.fail\(|reportPlaybackEvent|Sessions\//,
    'the handoff flow never starts/stops playback or reports events');
  assert.doesNotMatch(block, /localStorage\.setItem/);
});

/* ----------------------------------------- single-link revoke (plan F) */

// The backend returns the revocation handle as 16 random bytes of lowercase
// hex; the controller only accepts that frozen shape.
const LINK_ID_A = 'a1b2c3d4e5f60718293a4b5c6d7e8f90';
const LINK_ID_B = '0f1e2d3c4b5a69788796a5b4c3d2e1f0';
const LINK_PREFIX = '/eio/handoff/v1/Links/';

test('a server without LinkId keeps open/copy and offers no revoke action', async () => {
  const { handoff, calls } = setup();
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.status, 'ready');
  assert.equal(handoff.linkId, '', 'the older DTO has no validated handle');
  assert.equal(handoff.revocable, false);
  assert.equal(handoff.revokeState, '');
  assert.equal(await handoff.revoke(), 'unavailable');
  assert.equal(calls.length, 1, 'no DELETE is attempted for an older server');
  assert.equal(await handoff.copyLink(), 'copied');
  assert.equal(handoff.openWith('iina'), true);
});

test('revoke retires the validated LinkId and blocks further open/copy', async () => {
  const { handoff, calls } = setup({ respond: () => payload({ LinkId: LINK_ID_A }) });
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.revocable, true);
  assert.equal(handoff.revokeLabel, '撤销链接');

  const revoking = handoff.revoke();
  assert.equal(handoff.revokeState, 'pending');
  assert.equal(handoff.revokePending, true);
  assert.equal(calls.at(-1).path, LINK_PREFIX + LINK_ID_A);
  assert.equal(calls.at(-1).options.method, 'DELETE');
  await revoking;
  assert.equal(handoff.revokeState, 'success');
  assert.equal(handoff.revoked, true);
  assert.equal(handoff.revokeLabel, '已撤销');
  assert.match(handoff.notice, /撤销/);
  assert.doesNotMatch(handoff.notice, new RegExp(LINK_ID_A));
  assert.equal(await handoff.copyLink(), 'revoked');
  assert.equal(handoff.openWith('iina'), false);
  assert.equal(handoff.buildOpenUrl('iina'), '');
  assert.equal(handoff.link, ORIGIN + MEDIA_PREFIX + 'media-1/video.mp4?api_key=ticket-1',
    'the address is untouched; it simply stops working');
});

test('an invalid LinkId is not a revocation handle', async () => {
  for (const linkId of [LINK_ID_A.toUpperCase(), 'unavailable', '1234']) {
    const { handoff, calls } = setup({ respond: () => payload({ LinkId: linkId }) });
    await handoff.open({ panel: 'detail', itemId: 'item-1' });
    assert.equal(handoff.status, 'ready');
    assert.equal(handoff.linkId, '', linkId + ' is not shown as reachable');
    assert.equal(handoff.revocable, false);
    assert.equal(await handoff.revoke(), 'unavailable');
    assert.equal(calls.length, 1);
  }
});

test('a revoke response racing a source switch cannot mark the new link', async () => {
  const pendingDelete = deferred();
  let issuedCount = 0;
  const { handoff } = setup({
    respond: requestPath => {
      if (String(requestPath).startsWith(LINK_PREFIX)) return pendingDelete.promise;
      issuedCount += 1;
      return payload({
        MediaSourceId: issuedCount === 1 ? 'src-a' : 'src-b',
        MediaPath: MEDIA_PREFIX + 'media-' + issuedCount + '/video.mp4?api_key=ticket-' + issuedCount,
        LinkId: issuedCount === 1 ? LINK_ID_A : LINK_ID_B,
      });
    },
  });
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  const revoking = handoff.revoke();
  assert.equal(handoff.revokeState, 'pending');
  // The user switches version while the DELETE is in flight: the new ticket is
  // a different link and must never inherit the old revoke result.
  await handoff.open({ panel: 'detail', itemId: 'item-2', mediaSourceId: 'src-b' });
  pendingDelete.resolve({});
  assert.equal(await revoking, 'discarded');
  assert.equal(handoff.revoked, false);
  assert.equal(handoff.revokeState, '');
  assert.equal(handoff.linkId, LINK_ID_B);
  assert.equal(handoff.revocable, true);
});

test('closing the panel drops a pending revoke binding', async () => {
  const pendingDelete = deferred();
  const { handoff } = setup({
    respond: requestPath => (String(requestPath).startsWith(LINK_PREFIX)
      ? pendingDelete.promise
      : payload({ LinkId: LINK_ID_A })),
  });
  await handoff.open({ panel: 'detail', itemId: 'item-1' });
  const revoking = handoff.revoke();
  handoff.close();
  pendingDelete.resolve({});
  assert.equal(await revoking, 'discarded');
  assert.equal(handoff.panel, null);
  assert.equal(handoff.linkId, '');
  assert.equal(handoff.revokeState, '');
  await handoff.open({ panel: 'detail', itemId: 'item-2' });
  assert.equal(handoff.revocable, true, 'a fresh link is revocable again');
});

test('an expired link is never revoked and asks for a refresh', async () => {
  const { handoff, calls, setNow } = setup({
    respond: () => payload({ LinkId: LINK_ID_A, OpenBefore: new Date(NOW + 60000).toISOString() }),
  });
  await handoff.open({ panel: 'detail', itemId: 'item-1' });
  setNow(NOW + 120000);
  assert.equal(handoff.revocable, false);
  assert.equal(await handoff.revoke(), 'expired');
  assert.equal(calls.length, 1, 'nothing is sent for an expired link');
  assert.match(handoff.notice, /过期/);
});

test('a failed revoke can be retried without losing the link', async () => {
  let deletes = 0;
  const { handoff } = setup({
    respond: requestPath => {
      if (!String(requestPath).startsWith(LINK_PREFIX)) return payload({ LinkId: LINK_ID_A });
      deletes += 1;
      if (deletes === 1) return Promise.reject(Object.assign(new Error('503'), { status: 503 }));
      return {};
    },
  });
  await handoff.open({ panel: 'detail', itemId: 'item-1' });
  assert.equal(await handoff.revoke(), 'error');
  assert.equal(handoff.revokeState, 'error');
  assert.match(handoff.revokeError, /暂时无法撤销/);
  assert.equal(handoff.revokeLabel, '重试撤销');
  // The link stays visible and usable between attempts: the failed revoke did
  // not change the server-side state.
  assert.equal(handoff.revoked, false);
  assert.equal(await handoff.copyLink(), 'copied');
  assert.equal(await handoff.revoke(), 'success');
  assert.equal(deletes, 2);
  assert.equal(handoff.revoked, true);
  assert.equal(handoff.revokeError, '');
});

test('a 404 revoke means the link is already beyond this session', async () => {
  const { handoff } = setup({
    respond: requestPath => (String(requestPath).startsWith(LINK_PREFIX)
      ? Promise.reject(Object.assign(new Error('404'), { status: 404 }))
      : payload({ LinkId: LINK_ID_A })),
  });
  await handoff.open({ panel: 'detail', itemId: 'item-1' });
  assert.equal(await handoff.revoke(), 'success');
  assert.equal(handoff.revoked, true);
  assert.match(handoff.notice, /失效/);
});

test('both handoff panels render the revoke action only when it is available', () => {
  assert.equal((HTML_SRC.match(/@click="revokeHandoff\(\)"/g) || []).length, 4,
    'detail and player panels each offer revoke plus retry-revoke');
  assert.equal((HTML_SRC.match(/v-if="handoff\.revocable"/g) || []).length, 4,
    'the button and its explanation are hidden for an older server / revoked link');
  assert.equal((HTML_SRC.match(/handoff\.revoked/g) || []).length, 2,
    'both panels render the revoked state');
  assert.match(APP_SRC, /function revokeHandoff\(\)/);
  assert.match(APP_SRC, /handoff \? handoff\.revoke\(\)/);
  // A revoked link hides open/copy rather than offering actions that would fail.
  assert.match(HTML_SRC, /下一次取流请求起生效/);
  assert.match(MODULE_SRC, /LINK_PREFIX = '\/eio\/handoff\/v1\/Links\/'/);
});
