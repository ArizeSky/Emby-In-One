'use strict';
/* Plan §F1: the Web-side fault number (X-Eio-Trace-Id).
 *
 * Covered here with no browser and no real upstream:
 *  - the frozen UMD surface of public/web/request-trace.js and its narrow
 *    extraction rules: only 24 lowercase hex is a fault number, while a missing
 *    header, `unavailable`, a wrong length/case, a throwing header getter and a
 *    non-Response object all normalize to '';
 *  - app.js `api()` attaches the validated number to the thrown error and
 *    playback-session.js hands it to player-ui.js `fail()` for the current
 *    generation only; the error card renders it as plain text and copies it;
 *  - the strict playback identity readErrorDetail() keeps the same field on a
 *    protocol rejection and on a transient event failure;
 *  - a retry clears the number, a late failure of a superseded generation and an
 *    actively aborted request never paint the card, and a native media error
 *    (no HTTP response) keeps the generic message with no number;
 *  - web.html loads the module in script order and renders the trace row plus
 *    the copy action inside the existing error card.
 *
 * Not covered here (reported separately, never claimed by this file): a real
 * browser clipboard permission prompt and matching a number in a real server log.
 */
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { harness, makeStorage, delay } = require('./web-ui-harness.cjs');
const { playbackInfo: strictPlaybackInfo } = require('./web-playback-fixture.cjs');

const WEB_DIR = path.join(__dirname, '..', 'public', 'web');
const TRACE_PATH = path.join(WEB_DIR, 'request-trace.js');
const HTML_PATH = path.join(WEB_DIR, 'web.html');
const APP_PATH = path.join(WEB_DIR, 'app.js');
const PLAYER_UI_PATH = path.join(WEB_DIR, 'player-ui.js');
const PLAYBACK_IDENTITY_PATH = path.join(WEB_DIR, 'playback-identity.js');
const HANDOFF_PATH = path.join(WEB_DIR, 'playback-handoff.js');
const TRACE_SRC = fs.readFileSync(TRACE_PATH, 'utf8');
const HTML_SRC = fs.readFileSync(HTML_PATH, 'utf8');
const APP_SRC = fs.readFileSync(APP_PATH, 'utf8');
const PLAYER_UI_SRC = fs.readFileSync(PLAYER_UI_PATH, 'utf8');
const PLAYBACK_IDENTITY_SRC = fs.readFileSync(PLAYBACK_IDENTITY_PATH, 'utf8');

// Frozen server format: 12 random bytes printed as 24 lowercase hex characters.
const TRACE_ID = '0123456789abcdef01234567';
const LATE_TRACE_ID = 'fedcba987654321001234567';
const HEADER = 'X-Eio-Trace-Id';
const ORIGIN = 'https://web.example.test';

function freshTraceModule() {
  delete require.cache[require.resolve(TRACE_PATH)];
  return require(TRACE_PATH);
}

function freshHandoffModule() {
  delete require.cache[require.resolve(HANDOFF_PATH)];
  return require(HANDOFF_PATH);
}

function handoffController(response) {
  return freshHandoffModule().create({
    api: () => (typeof response === 'function' ? response() : response),
    ref: value => ({ value }),
    platform: 'linux',
    location: { origin: ORIGIN },
    getAccountKey: () => 'user-1',
  });
}

function responseWith(headers) {
  return {
    headers: {
      get(name) { return Object.prototype.hasOwnProperty.call(headers, name) ? headers[name] : null; },
    },
  };
}

/* ------------------------------------------------------------ module shape */

test('request-trace is a single-factory UMD export with the frozen header', () => {
  const api = freshTraceModule();
  assert.equal(typeof api.extract, 'function');
  assert.equal(typeof api.normalize, 'function');
  assert.ok(Object.isFrozen(api), 'the export surface is frozen');
  assert.equal(api.HEADER, HEADER);
  assert.equal(globalThis.EIORequestTrace, api, 'the CommonJS/global export is set');
  assert.equal((TRACE_SRC.match(/function extract\s*\(/g) || []).length, 1, 'exactly one extractor');
});

test('a window-rooted page exports on window even when it differs from globalThis', () => {
  const windowObject = {};
  const context = vm.createContext({ window: windowObject });
  vm.runInContext(TRACE_SRC, context);
  const globalObject = vm.runInContext('globalThis', context);
  assert.equal(typeof windowObject.EIORequestTrace.extract, 'function');
  assert.equal(globalObject.EIORequestTrace, undefined, 'the export stays on window');
});

/* ------------------------------------------------------- extraction rules */

test('only the frozen 24 lowercase hex format becomes a fault number', () => {
  const api = freshTraceModule();
  assert.equal(api.normalize(TRACE_ID), TRACE_ID);
  for (const invalid of [
    TRACE_ID.toUpperCase(),
    TRACE_ID.slice(0, 23),
    TRACE_ID + '0',
    'unavailable',           // the server's own random-source failure sentinel
    'z'.repeat(24),
    ' ' + TRACE_ID,
    '',
    null,
    undefined,
    1234567890123456,
  ]) {
    assert.equal(api.normalize(invalid), '', 'normalize(' + String(invalid) + ')');
  }
});

test('a Response-like object without a usable header extracts as empty', () => {
  const api = freshTraceModule();
  assert.equal(api.extract(null), '');
  assert.equal(api.extract(undefined), '');
  assert.equal(api.extract({}), '');
  assert.equal(api.extract({ headers: null }), '');
  assert.equal(api.extract({ headers: {} }), '', 'headers.get is required');
  assert.equal(api.extract(responseWith({})), '', 'missing header');
  assert.equal(api.extract(responseWith({ [HEADER]: 'unavailable' })), '', 'server random-source failure');
  assert.equal(api.extract(responseWith({ [HEADER]: TRACE_ID.toUpperCase() })), '', 'uppercase is not the frozen format');
  assert.equal(api.extract({
    headers: { get() { throw new Error('header access denied'); } },
  }), '', 'a throwing getter never breaks the error card');
  assert.equal(api.extract(responseWith({ [HEADER]: TRACE_ID })), TRACE_ID);
});

/* --------------------------------------------------- player error card */

function mediaSource(overrides = {}) {
  return {
    Id: 'ms1',
    Container: 'mp4',
    DirectStreamUrl: '/Videos/e1/stream.mp4?Static=true&MediaSourceId=ms1',
    MediaStreams: [],
    ...overrides,
  };
}

const episode = (id, extra = {}) => ({ Id: id, Name: id, Type: 'Episode', SeriesId: 's1', ...extra });

// The engine surface the strict session drives. The trace tests never decode
// media: a load that reports playing is enough to establish the current
// generation.
function makePlayerClass() {
  const instances = [];
  class FakePlayer {
    constructor() {
      this.positionTicks = 0;
      this.duration = 3600;
      this.playing = false;
      this.volume = 1;
      instances.push(this);
    }
    async load(url, mediaSource) {
      this.mediaSource = mediaSource;
      this.url = url;
      this.playing = true;
      this.onState?.({ playing: true, loading: false, time: 0, duration: this.duration, mode: 'mse' });
    }
    async seek(seconds) { this.positionTicks = Math.round(seconds * 10000000); }
    async pause() { this.playing = false; }
    async play() { this.playing = true; }
    setVolume() {}
    destroy() { return Promise.resolve(); }
    selectSubtitle() { return true; }
    selectAudio() { return true; }
  }
  return { FakePlayer, instances };
}

function failureReply(options = {}) {
  return () => ({
    __status: options.status || 502,
    __body: options.body || '{"message":"上游暂时不可用"}',
    __headers: options.headers === undefined ? { [HEADER]: TRACE_ID } : options.headers,
  });
}

function traceApp(options = {}) {
  const player = makePlayerClass();
  const calls = { playbackInfo: [], events: [] };
  const env = harness({
    storage: makeStorage({ eio_token: 'token', eio_user_id: 'user-1' }),
    navigator: options.navigator,
    reply: (url, opts) => {
      let body = null;
      if (typeof opts?.body === 'string') {
        try { body = JSON.parse(opts.body); } catch (error) { body = null; }
      }
      if (url.pathname.endsWith('/PlaybackInfo')) {
        calls.playbackInfo.push({ path: url.pathname, body, opts });
        const reply = options.playbackInfo || (() => strictPlaybackInfo([mediaSource()], 'sess'));
        return reply(body, calls.playbackInfo.length, opts);
      }
      if (/\/Sessions\/Playing/.test(url.pathname)) {
        calls.events.push(url.pathname);
        return {};
      }
      if (url.pathname.endsWith('/Episodes')) return { Items: [] };
      // The session resolves a play item without MediaSources through the
      // item endpoint; answer with the same episode so PlaybackInfo carries the
      // real id (the assertions below match /e1/PlaybackInfo).
      const detail = url.pathname.match(/\/Items\/([^/]+)$/);
      if (detail) return episode(decodeURIComponent(detail[1]));
      if (url.pathname.startsWith('/Users/')) return { Policy: {} };
      return { Items: [] };
    },
  });
  env.context.EIOPlayer = player.FakePlayer;
  env.player = player;
  env.replyCalls = calls;
  env.app.page.value = 'app';
  return env;
}

async function playEpisode(env, id) {
  env.context.window.location.hash = '#/play/' + id;
  await env.app.playItem(episode(id));
}

test('a failed request hands its fault number to the current error card', async () => {
  const env = traceApp({ playbackInfo: failureReply() });
  await playEpisode(env, 'e1');
  assert.equal(env.app.playerUI.status.value, 'error');
  const error = env.app.playerUI.error.value;
  assert.equal(error.traceId, TRACE_ID);
  assert.match(error.message, /上游暂时不可用/);
  assert.equal(error.kind, 'failed');
  assert.equal(error.retryContext?.item?.Id, 'e1', 'the retry context is preserved next to the number');
  assert.equal(env.player.instances.length, 0, 'nothing was started');
});

test('an invalid, unavailable or missing header shows the generic message only', async () => {
  const cases = [
    ['unavailable', { [HEADER]: 'unavailable' }],
    ['uppercase', { [HEADER]: TRACE_ID.toUpperCase() }],
    ['missing', {}],
    ['truncated', { [HEADER]: TRACE_ID.slice(0, 23) }],
  ];
  for (const [label, headers] of cases) {
    const env = traceApp({ playbackInfo: failureReply({ headers }) });
    await playEpisode(env, 'e1');
    assert.equal(env.app.playerUI.status.value, 'error', label);
    assert.equal(env.app.playerUI.error.value.traceId, '', label + ': no unsafe number is shown');
    assert.match(env.app.playerUI.error.value.message, /上游暂时不可用/, label + ': the message still renders');
    assert.equal(await env.app.copyPlayerTraceId(), 'idle', label + ': nothing to copy');
  }
});

test('the error card copies the validated number and falls back without a clipboard', async () => {
  const written = [];
  const env = traceApp({
    playbackInfo: failureReply(),
    navigator: { clipboard: { writeText(value) { written.push(value); return Promise.resolve(); } } },
  });
  await playEpisode(env, 'e1');
  assert.equal(env.app.playerTraceCopyLabel.value, '复制编号');
  assert.equal(await env.app.copyPlayerTraceId(), 'copied');
  assert.deepEqual(written, [TRACE_ID]);
  assert.equal(env.app.playerTraceCopyLabel.value, '已复制');

  // No clipboard API (insecure origin / old browser): the number stays as
  // selectable text and the label asks for a manual copy.
  const fallback = traceApp({ playbackInfo: failureReply() });
  await playEpisode(fallback, 'e1');
  assert.equal(await fallback.app.copyPlayerTraceId(), 'unavailable');
  assert.equal(fallback.app.playerTraceCopyLabel.value, '请手动选择复制');
});

test('a retry clears the fault number and re-negotiates the retry context', async () => {
  let fail = true;
  const env = traceApp({
    playbackInfo: body => (fail
      ? { __status: 502, __body: '{"message":"上游暂时不可用"}', __headers: { [HEADER]: TRACE_ID } }
      : strictPlaybackInfo([mediaSource()], 'sess')),
  });
  await playEpisode(env, 'e1');
  assert.equal(env.app.playerUI.error.value.traceId, TRACE_ID);

  fail = false;
  env.app.retryPlayback();
  await delay(40);
  assert.equal(env.app.playerUI.error.value, null, 'the card and its number are gone');
  assert.equal(env.app.playerUI.status.value, 'playing');
  const retried = env.replyCalls.playbackInfo.at(-1);
  assert.match(retried.path, /\/e1\/PlaybackInfo$/);
  assert.equal(env.player.instances.length, 1);
});

test('a late failure of a superseded generation never overwrites the new card', async () => {
  let settleFirst;
  const first = new Promise(resolve => { settleFirst = resolve; });
  const env = traceApp({
    playbackInfo: (body, index) => (index === 1
      ? first
      : strictPlaybackInfo([mediaSource()], 'sess')),
  });
  const firstPlay = (() => {
    env.context.window.location.hash = '#/play/e1';
    return env.app.playItem(episode('e1'));
  })();
  await delay(5);
  await playEpisode(env, 'e2');
  assert.equal(env.app.playerUI.status.value, 'playing');

  // The old request answers after the new generation started; its number and
  // message belong to a request the page already abandoned.
  settleFirst({ __status: 502, __body: '{"message":"late"}', __headers: { [HEADER]: LATE_TRACE_ID } });
  await firstPlay;
  await delay(10);
  assert.equal(env.app.playerUI.status.value, 'playing');
  assert.equal(env.app.playerUI.error.value, null, 'the late failure did not paint the card');
});

test('an actively aborted request never paints a fault number', async () => {
  const env = traceApp({
    playbackInfo: (body, index, opts) => {
      if (opts?.signal?.aborted) return Promise.reject(new DOMException('aborted', 'AbortError'));
      return new Promise((resolve, reject) => {
        opts?.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')));
      });
    },
  });
  env.context.window.location.hash = '#/play/e1';
  const pending = env.app.playItem(episode('e1'));
  await delay(10);
  env.app.exitPlayer();
  await pending;
  await delay(10);
  assert.equal(env.app.playerUI.status.value, 'idle');
  assert.equal(env.app.playerUI.error.value, null, 'a deliberate cancel is not an error');
});

test('a native media error has no header and keeps the generic message', async () => {
  const env = traceApp();
  await playEpisode(env, 'e1');
  assert.equal(env.app.playerUI.status.value, 'playing');
  env.player.instances[0].onError('decoder failed');
  await delay(10);
  assert.equal(env.app.playerUI.status.value, 'error');
  const error = env.app.playerUI.error.value;
  assert.equal(error.traceId, '', 'no response header means no number');
  assert.match(error.message, /无法加载播放内容/);
});

/* --------------------------------------- strict identity keeps the field */

test('strict playback identity reports keep the response fault number', async () => {
  const env = harness({
    storage: makeStorage({ eio_token: 'token', eio_user_id: 'user-1' }),
  });
  const identity = env.context.EIOPlaybackIdentity;
  const attempt = {
    attemptId: 'fixture-attempt-1',
    token: 'eio_play_v1_' + 'a'.repeat(48),
    playSessionId: 'sess-1',
  };
  const rejecting = {
    attempt,
    event: 'Progress',
    fetch: async () => ({
      ok: false,
      status: 400,
      headers: { get: name => (name === HEADER ? TRACE_ID : null) },
      text: async () => '{"kind":"playback-forbidden","message":"不允许","retryable":false}',
    }),
  };
  await assert.rejects(identity.postSessionEvent(rejecting), error => {
    assert.equal(error.kind, 'playback-forbidden');
    assert.equal(error.traceId, TRACE_ID, 'readErrorDetail keeps the fault number');
    return true;
  });

  // A transient failure carries the same field on its result instead of
  // throwing, so a caller can still surface it if the attempt fails later.
  const transient = await identity.postSessionEvent({
    attempt,
    event: 'Progress',
    fetch: async () => ({
      ok: false,
      status: 503,
      headers: { get: name => (name === HEADER ? TRACE_ID : null) },
      text: async () => '',
    }),
  });
  assert.equal(transient.transient, true);
  assert.equal(transient.traceId, TRACE_ID);
  assert.match(PLAYBACK_IDENTITY_SRC, /readErrorDetail/);
});

/* ------------------------------------- handoff controller keeps the field */

test('the handoff controller preserves the injected request fault number', async () => {
  freshTraceModule(); // the controller reads the shared normalizer from the page scope
  const failing = handoffController(() => Promise.reject(
    Object.assign(new Error('502'), { status: 502, traceId: TRACE_ID })));
  await failing.open({ panel: 'detail', itemId: 'item-1' });
  assert.equal(failing.status, 'error');
  assert.equal(failing.error, '暂时无法准备外部播放，请稍后重试');
  assert.equal(failing.traceId, TRACE_ID, 'the validated field survives the controller error path');

  // An older/unsafe value is dropped rather than forwarded.
  const unsafe = handoffController(() => Promise.reject(
    Object.assign(new Error('500'), { status: 500, traceId: 'unavailable' })));
  await unsafe.open({ panel: 'detail', itemId: 'item-1' });
  assert.equal(unsafe.status, 'error');
  assert.equal(unsafe.traceId, '');

  // A successful issue never carries the previous error's number.
  const healthy = handoffController({
    MediaPath: '/eio/handoff/v1/Media/media-1/video.mp4?api_key=ticket-1',
    MediaSourceId: 'src-a',
    OpenBefore: new Date(Date.now() + 120000).toISOString(),
  });
  await healthy.open({ panel: 'detail', itemId: 'item-1' });
  assert.equal(healthy.status, 'ready');
  assert.equal(healthy.traceId, '');
});

/* ------------------------------------------------------ web.html contract */

test('web.html loads request-trace before app.js and renders the trace contract', () => {
  assert.match(HTML_SRC, /<script src="\/web\/web\/request-trace\.js\?v=v1\.4\.4-rc6"><\/script>/);
  const traceIndex = HTML_SRC.search(/request-trace\.js/);
  const identityIndex = HTML_SRC.search(/playback-identity\.js/);
  const appIndex = HTML_SRC.search(/\/web\/web\/app\.js/);
  assert.ok(traceIndex > 0 && identityIndex > traceIndex && appIndex > identityIndex,
    'the trace module loads before the modules that read it');
  assert.match(HTML_SRC, /data-eio-trace/);
  assert.match(HTML_SRC, /\{\{ playerUI\.error\.traceId \}\}/, 'plain text rendering, never v-html');
  assert.doesNotMatch(HTML_SRC, /v-html[^>]*traceId/);
  assert.match(HTML_SRC, /@click="copyPlayerTraceId\(\)"/);
  assert.match(HTML_SRC, /\{\{ playerTraceCopyLabel \}\}/);
});

test('the error card keeps the retry context and the copy action together', () => {
  assert.match(HTML_SRC, /@click="retryPlayback\(\)"/);
  assert.match(HTML_SRC, /@click="retryPlayback\(true\)"/);
  assert.match(APP_SRC, /function copyPlayerTraceId\(\)/);
  assert.match(APP_SRC, /playerTraceCopyLabel/);
  // api() is the one place that extracts the header; playback-session only
  // forwards the already validated field to player-ui.fail.
  assert.match(APP_SRC, /const trace = typeof window !== 'undefined' \? window\.EIORequestTrace : null;/);
  assert.match(PLAYER_UI_SRC, /traceId: typeof traceId === 'string'/);
});
