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
 *  - single-link revoke (plan F): LinkId validation, DELETE path/method, the
 *    server-terminal convergence after OpenBefore passed (404 included), the
 *    next-Range/HEAD rejection contract, old-DTO hiding, and the
 *    source-switch/close/late-response races;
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
  assert.match(handoff.expiryText, /^首次打开期限 \d{2}:\d{2}:\d{2}/);
  assert.match(handoff.expiryText, /未打开/, 'the deadline is presented as the first-open window only');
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

// 未打开的票据超过首次打开期限后不再分发（复制/唤起提示刷新）：这是
// isExpired() 保留的用途，与撤销无关；撤销必须按服务端终态收敛，见下方 plan F。
test('an expired unopened link is never reused and refresh issues a new ticket', async () => {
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
  // The single-link revoke and the OpenBefore/revoke convergence (review F) both
  // change this module, so only its cache buster moves; the release version
  // itself is untouched by this work package.
  const scriptTag = /<script src="\/web\/web\/playback-handoff\.js\?v=v1\.4\.4-rc6-handoff2"><\/script>/;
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

// 最小化的 A1 服务端契约模型（仅组件测试用）。它只表达本模块依赖的两种期限：
// 201 的 OpenBefore 是 pending TTL（未打开链接的首次打开期限）；一次成功的
// Range GET 会把票据激活进服务端活跃窗口，之后不再受 OpenBefore 约束；DELETE 由
// 签发会话按 LinkId 退休票据，退休/未知票据在随后的 Range/HEAD 上返回 401
// （后端 "invalid or has ended" 映射）。用它断言「撤销成功 => 下一次取流失败」
// 的真实契约，同时避免测试真的发出 HTTP 请求。
function fakeHandoffBackend(options = {}) {
  const pendingMs = options.pendingMs === undefined ? 120000 : options.pendingMs;
  const activeIdleMs = options.activeIdleMs === undefined ? 60 * 60000 : options.activeIdleMs;
  return {
    linkId: options.linkId || LINK_ID_A,
    ownerSession: options.ownerSession || 'session-1',
    createdAt: options.createdAt === undefined ? NOW : options.createdAt,
    state: 'pending', // pending | active | retired
    lastMediaAt: null,
    issue() {
      return payload({
        LinkId: this.linkId,
        OpenBefore: new Date(this.createdAt + pendingMs).toISOString(),
      });
    },
    revoke(linkId, session) {
      // 未知、他用户和同一用户的其他登录会话在服务端合并为同一个 404，
      // 撤销路由不能用来探测或取消其他会话的链接。
      if (linkId !== this.linkId || session !== this.ownerSession) {
        return Promise.reject(Object.assign(new Error('not found'), { status: 404 }));
      }
      this.state = 'retired';
      return Promise.resolve({});
    },
    media(method, at) {
      if (this.state === 'retired') return { status: 401, kind: 'handoff-ticket-invalid' };
      if (this.state === 'pending' && at >= this.createdAt + pendingMs) {
        return { status: 410, kind: 'handoff-ticket-expired' };
      }
      if (this.state === 'active' && at >= this.lastMediaAt + activeIdleMs) {
        return { status: 410, kind: 'handoff-ticket-expired' };
      }
      if (method === 'GET') {
        this.state = 'active';
        this.lastMediaAt = at;
        return { status: 206, kind: 'handoff-media-range' };
      }
      return { status: 200, kind: 'handoff-media-probe' };
    },
  };
}

// 把控制器的 api() 接到假后端：POST 出票、DELETE 撤销；媒体请求由测试显式调用，
// 因为本模块从不访问 MediaPath。
function backendSetup(backend, session = 'session-1') {
  return setup({
    respond: requestPath => {
      const target = String(requestPath);
      if (target.startsWith(LINK_PREFIX)) {
        return backend.revoke(target.slice(LINK_PREFIX.length), session);
      }
      return backend.issue();
    },
  });
}

test('a server without LinkId keeps open/copy and offers no revoke action', async () => {
  const { handoff, calls, setNow } = setup();
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.status, 'ready');
  assert.equal(handoff.linkId, '', 'the older DTO has no validated handle');
  assert.equal(handoff.revocable, false);
  assert.equal(handoff.revokeState, '');
  assert.equal(await handoff.revoke(), 'unavailable');
  assert.equal(calls.length, 1, 'no DELETE is attempted for an older server');
  assert.equal(await handoff.copyLink(), 'copied');
  assert.equal(handoff.openWith('iina'), true);
  // 旧 DTO 没有 LinkId：即使过了首次打开期限也不会发出 DELETE，撤销操作保持隐藏。
  setNow(NOW + 600000);
  assert.equal(handoff.revocable, false);
  assert.equal(await handoff.revoke(), 'unavailable');
  assert.equal(calls.length, 1, 'an older server never sees a DELETE, even after OpenBefore');
});

test('before the first open the panel describes the first-open deadline, not a final expiry', async () => {
  const { handoff } = setup({ respond: () => payload({ LinkId: LINK_ID_A }) });
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  // OpenBefore 只是 pending TTL：文案必须说清它只约束未打开链接，不能写成
  // 「链接有效期至」，否则会把首次打开期限误当成最终到期时间（审查 F）。
  assert.match(handoff.expiryText, /^首次打开期限 \d{2}:\d{2}:\d{2}/);
  assert.match(handoff.expiryText, /未打开/);
  assert.match(handoff.expiryText, /活跃窗口/, 'an activated link renews on the server-side active window');
  assert.equal(handoff.expired, false);
  assert.equal(handoff.revocable, true, 'a validated LinkId is revocable before any media request');
  assert.equal(handoff.revokeLabel, '撤销链接');
  assert.equal(await handoff.copyLink(), 'copied', 'inside the window an unopened link can still be copied');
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

test('an activated link past OpenBefore is still revoked and its next Range/HEAD fail', async () => {
  const backend = fakeHandoffBackend();
  const { handoff, calls, setNow } = backendSetup(backend);
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  assert.equal(handoff.revocable, true);
  // 外部播放器在 pending 期限内完成首次 Range 请求，票据进入服务端活跃窗口。
  assert.equal(backend.media('GET', NOW + 1000).status, 206);
  assert.equal(backend.media('HEAD', NOW + 1000).status, 200);
  // 首次打开期限（NOW + 120s）已过，但链接仍在活跃窗口内有效：撤销必须可用，
  // 否则已激活的外放链接就永远停不下来（审查 F）。
  setNow(NOW + 180000);
  assert.equal(handoff.expired, true, 'the page knows only that the pending deadline passed');
  assert.equal(handoff.revocable, true, 'revocation does not consult OpenBefore');
  assert.equal(handoff.revokeLabel, '撤销链接');

  const revoking = handoff.revoke();
  assert.equal(handoff.revokeState, 'pending');
  assert.equal(calls.at(-1).path, LINK_PREFIX + LINK_ID_A);
  assert.equal(calls.at(-1).options.method, 'DELETE');
  assert.equal(await revoking, 'success');
  assert.equal(backend.state, 'retired');
  assert.equal(handoff.revoked, true);

  // 契约：撤销从外部播放器的下一次取流请求起生效，Range 与 HEAD 都被服务端以
  // 终态 401（invalid or has ended）拒绝；本页从不自己访问媒体地址。
  assert.deepEqual(backend.media('GET', NOW + 190000), { status: 401, kind: 'handoff-ticket-invalid' });
  assert.deepEqual(backend.media('HEAD', NOW + 190000), { status: 401, kind: 'handoff-ticket-invalid' });
  assert.ok(!calls.some(call => String(call.path).indexOf('/Media/') !== -1));
  assert.equal(await handoff.copyLink(), 'revoked');
  assert.equal(handoff.openWith('iina'), false);
});

test('an unopened link past OpenBefore keeps the refresh hint and is still retired terminally', async () => {
  const backend = fakeHandoffBackend();
  const { handoff, setNow } = backendSetup(backend);
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  setNow(NOW + 600000);
  // 未激活的 pending 票据在服务端已经过期（410）：页面据此不再分发链接。
  assert.deepEqual(backend.media('GET', NOW + 600000), { status: 410, kind: 'handoff-ticket-expired' });
  assert.equal(handoff.expired, true);
  assert.match(handoff.expiryText, /^首次打开期限/);
  assert.equal(handoff.buildOpenUrl('iina'), '');
  assert.equal(handoff.openWith('iina'), false);
  assert.match(handoff.notice, /首次打开期限/);
  assert.equal(await handoff.copyLink(), 'expired');
  // 但撤销不因 OpenBefore 过期而拒绝：链接在墓碑期内仍可被本会话识别，DELETE
  // 按服务端终态收敛为成功。
  assert.equal(handoff.revocable, true);
  assert.equal(await handoff.revoke(), 'success');
  assert.equal(backend.state, 'retired');
  assert.deepEqual(backend.media('HEAD', NOW + 600000), { status: 401, kind: 'handoff-ticket-invalid' });
});

test('a 404 (other session or cleaned-up link) after OpenBefore is terminal, not retryable', async () => {
  const backend = fakeHandoffBackend();
  // LinkId 签发给 session-1，这次 DELETE 从另一个登录会话发出：服务端对未知、
  // 他用户和其他会话统一返回 404，前端按终态处理，不提供无意义的重复重试。
  const { handoff, calls, setNow } = backendSetup(backend, 'session-2');
  await handoff.open({ panel: 'detail', itemId: 'item-1', mediaSourceId: 'src-a' });
  setNow(NOW + 180000);
  assert.equal(handoff.revocable, true, 'a validated LinkId keeps the action visible');
  assert.equal(await handoff.revoke(), 'success');
  assert.equal(handoff.revoked, true);
  assert.equal(handoff.revokeError, '');
  assert.match(handoff.notice, /失效/);
  assert.equal(handoff.revocable, false, 'the terminal state hides the action');
  const deletes = calls.filter(call => call.options.method === 'DELETE').length;
  assert.equal(deletes, 1, 'exactly one DELETE was sent');
  assert.equal(await handoff.revoke(), 'revoked');
  assert.equal(calls.filter(call => call.options.method === 'DELETE').length, deletes,
    'a terminal 404 is never retried');
  assert.equal(backend.state, 'pending', 'the front-end never invents server state');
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
