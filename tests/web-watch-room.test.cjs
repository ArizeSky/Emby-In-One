'use strict';
/* Execution ticket I (一起看 MVP) — browser controller tests.
 *
 * No browser and no real server: public/web/watch-room.js is a dependency
 * injected UMD controller, so this file drives it with a fake room API, a fake
 * fetch-stream SSE, a fake clock/timer pair and a fake playback-session adapter.
 * The adapter models the real route-generation seam introduced for I1: playItem
 * only navigates, the router starts a generation in a later task, and
 * awaitPlaybackStart() settles only after the fake engine confirmed
 * load/source/pause. It is not a pre-ready player stub.
 *
 * Covered:
 *  - UMD surface and the window-rooted export;
 *  - create/join flow: clock calibration (lowest RTT), exact virtual source,
 *    paused start, Ready bound to the confirmed route generation;
 *  - I1 first entry, zero start, delayed start, startup failure, source switch
 *    (old generation cancelled) and exit cancellation;
 *  - late generation: a delayed create response cannot replace a newer join;
 *  - clock calibration: EMA 0.4 and authoritative position from the anchor;
 *  - host command idempotency: the same commandId is retried after a network
 *    failure and kept across a stale-revision conflict;
 *  - reconnect: clock re-calibration, snapshot, Last-Event-ID replay order and
 *    duplicate/out-of-order events;
 *  - drift sampling: 0.75s threshold + cooldown, and no correction while the
 *    engine is still buffering;
 *  - autoplay rejection keeps Ready false instead of faking success;
 *  - web.html/app.js/playback-session wiring (script order, cache buster,
 *    entry points, room seams and the local-control lock).
 *
 * The genuine browser↔router integration (real app.js + playback-session.js)
 * lives in tests/web-watch-room-route.test.cjs. Not covered anywhere here
 * (reported, never claimed): two real browsers, real media, autoplay policy,
 * network jitter and touch gestures.
 */
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const WEB_DIR = path.join(__dirname, '..', 'public', 'web');
const MODULE_PATH = path.join(WEB_DIR, 'watch-room.js');
const UI_PATH = path.join(WEB_DIR, 'watch-room-ui.js');
const SESSION_PATH = path.join(WEB_DIR, 'playback-session.js');
const SEAM_PATH = path.join(WEB_DIR, 'playback-room-seam.js');
const HTML_PATH = path.join(WEB_DIR, 'web.html');
const APP_PATH = path.join(WEB_DIR, 'app.js');
const MODULE_SRC = fs.readFileSync(MODULE_PATH, 'utf8');
const UI_SRC = fs.readFileSync(UI_PATH, 'utf8');
const SESSION_SRC = fs.readFileSync(SESSION_PATH, 'utf8');
const SEAM_SRC = fs.readFileSync(SEAM_PATH, 'utf8');
const HTML_SRC = fs.readFileSync(HTML_PATH, 'utf8');
const APP_SRC = fs.readFileSync(APP_PATH, 'utf8');

const NOW = Date.parse('2026-11-27T12:00:00Z');
const PREFIX = '/eio/watch/v1';
const TICKS = 10000000;

function freshModule() {
  delete require.cache[require.resolve(MODULE_PATH)];
  return require(MODULE_PATH);
}

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

function encoder() { return new TextEncoder(); }

function snapshot(overrides) {
  const value = {
    roomId: 'room-1',
    bootId: 'boot-1',
    revision: 3,
    sourceEpoch: 1,
    eventSeq: 2,
    phase: 'waiting',
    ownerMemberId: 'm-host',
    item: { itemId: 'virt-item', mediaSourceId: 'virt-src' },
    timeline: { positionTicks: 5 * TICKS, rate: 1, playing: false, serverTimeMs: NOW },
    pendingTransition: null,
    members: [
      { memberId: 'm-host', name: 'alice', owner: true, ready: false, online: true },
      { memberId: 'm-guest', name: 'bob', owner: false, ready: false, online: true }
    ],
    runtimeTicks: 3600 * TICKS,
    itemName: 'Movie',
    mediaSourceName: '1080p',
    serverTimeMs: NOW
  };
  return Object.assign(value, overrides || {});
}

function sseFrame(type, seq, payload) {
  const body = Object.assign({ type: type, eventSeq: seq, roomId: 'room-1', serverTimeMs: NOW }, payload || {});
  return 'id: ' + seq + '\nevent: ' + type + '\ndata: ' + JSON.stringify(body) + '\n\n';
}

function streamResponse(chunks, options) {
  options = options || {};
  const text = chunks || [];
  let index = 0;
  return {
    ok: true,
    status: 200,
    body: {
      getReader() {
        return {
          read() {
            if (index < text.length) {
              const value = encoder().encode(text[index]);
              index += 1;
              return Promise.resolve({ done: false, value: value });
            }
            if (options.stayOpen) return new Promise(function () {});
            return Promise.resolve({ done: true, value: undefined });
          },
          cancel() { index = text.length; }
        };
      }
    }
  };
}

function fakeTimers(state) {
  const pending = new Map();
  let nextId = 0;
  return {
    setTimeout(fn, ms) {
      nextId += 1;
      pending.set(nextId, { fn: fn, at: state.time + Math.max(0, ms || 0) });
      return nextId;
    },
    clearTimeout(handle) { pending.delete(handle); },
    async advance(ms) {
      state.time += Math.max(0, ms || 0);
      for (let guard = 0; guard < 100; guard++) {
        let due = null;
        for (const [id, entry] of pending) {
          if (entry.at <= state.time && (due === null || entry.at < due.entry.at)) due = { id: id, entry: entry };
        }
        if (!due) break;
        pending.delete(due.id);
        due.entry.fn();
        await settle();
      }
    },
    count() { return pending.size; }
  };
}

async function settle(rounds) {
  // The controller chains several API awaits (clock calibration, snapshot, SSE,
  // route startup) before it submits Ready, so one "settle" drains a generous
  // number of microtasks rather than the previous 40.
  for (let i = 0; i < (rounds || 120); i++) {
    await Promise.resolve();
  }
}

// playbackStub models the real playback-session route handoff rather than an
// already-ready player: playItem only navigates, the route generation starts in
// a later task, and awaitPlaybackStart() settles only once the fake engine
// confirmed load/source/pause. Until then playbackSnapshot() is null, which is
// exactly the state the old room code mis-read as "version mismatch".
function playbackStub(options) {
  options = options || {};
  const calls = {
    playItem: [], externalPlay: 0, externalPause: 0, externalSeek: [], stopPlayer: [],
    awaitStartup: 0
  };
  const local = Object.assign({
    generation: 1,
    itemId: 'virt-item',
    mediaSourceId: 'virt-src',
    attemptId: 'attempt-1',
    started: false,
    buffering: true,
    playing: false,
    positionTicks: 5 * TICKS,
    durationTicks: 3600 * TICKS,
    rate: 1
  }, options.local || {});
  const sessionEndListeners = new Set();
  let started = false;
  let startup = null;
  let lastStartup = null;
  let startupSerial = 0;
  let pendingConfirm = null;
  let nextStartupError = options.startupError || null;
  const waiters = new Set();

  function confirmedResult() {
    return {
      generation: local.generation,
      itemId: local.itemId,
      mediaSourceId: local.mediaSourceId,
      attemptId: local.attemptId,
      started: true,
      buffering: false,
      paused: !local.playing,
      playing: !!local.playing,
      positionTicks: local.positionTicks,
      durationTicks: local.durationTicks,
      rate: local.rate
    };
  }

  function cancelledError() {
    const error = new Error('播放启动已取消');
    error.name = 'PlaybackStartupError';
    error.reason = 'cancelled';
    return error;
  }

  function supersededError() {
    const error = new Error('播放启动已被更新的一代取代');
    error.name = 'PlaybackStartupError';
    error.reason = 'superseded';
    return error;
  }

  // beginRoute is the router's startPlayerFromRoute: a new generation begins and
  // its engine confirmation is deliberately asynchronous. An in-flight previous
  // generation is rejected as superseded, like playback-session.js does.
  function beginRoute() {
    if (startup && !startup.settled) {
      const previous = startup;
      startup = null;
      previous.fail(supersededError());
    }
    pendingConfirm = null;
    started = false;
    const serial = ++startupSerial;
    let resolve;
    let reject;
    const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
    const record = {
      serial: serial,
      settled: false,
      promise: promise,
      succeed(value) {
        if (record.settled) return;
        record.settled = true;
        if (record.serial === startupSerial) {
          started = true;
          local.started = true;
          local.buffering = false;
        }
        const result = value || confirmedResult();
        lastStartup = { ok: true, result: result };
        resolve(result);
      },
      fail(error) {
        if (record.settled) return;
        record.settled = true;
        lastStartup = { ok: false, error: error };
        reject(error);
      }
    };
    startup = record;
    for (const waiter of Array.from(waiters)) {
      waiters.delete(waiter);
      record.promise.then(waiter.resolve, waiter.reject);
    }
    if (nextStartupError) {
      const error = nextStartupError;
      nextStartupError = null;
      Promise.resolve().then(() => record.fail(error));
      return record;
    }
    if (options.delayStartup) {
      pendingConfirm = () => record.succeed(options.startupResult);
      return record;
    }
    // The engine confirmation is a later task than the navigation promise: the
    // room's awaitPlaybackStart() must wait for it instead of reading snapshot.
    Promise.resolve().then(() => record.succeed(options.startupResult));
    return record;
  }

  const stub = {
    calls: calls,
    local: local,
    playItem(item, mediaSourceId, playOptions) {
      calls.playItem.push({ item: item, mediaSourceId: mediaSourceId, options: playOptions });
      if (options.playItemError) return Promise.reject(options.playItemError);
      if (options.route === 'manual') return Promise.resolve();
      if (options.syncRoute) {
        // Same-route entry: playItem awaits startPlayerFromRoute, which settles
        // the generation's startup result before playItem resolves.
        const record = beginRoute();
        return record.promise.then(function () { return undefined; }, function () { return undefined; });
      }
      // A real playItem resolves right after changing the hash; the router
      // creates the player generation afterwards (microtask here).
      Promise.resolve().then(beginRoute);
      return Promise.resolve();
    },
    awaitPlaybackStart() {
      calls.awaitStartup += 1;
      if (startup) return startup.promise;
      if (lastStartup) {
        return lastStartup.ok ? Promise.resolve(lastStartup.result) : Promise.reject(lastStartup.error);
      }
      return new Promise((resolve, reject) => { waiters.add({ resolve: resolve, reject: reject }); });
    },
    playbackSnapshot() {
      if (!started) return null;
      return Object.assign({}, local);
    },
    externalPlay() {
      calls.externalPlay += 1;
      if (options.playError) return Promise.reject(options.playError);
      local.playing = true;
      return Promise.resolve({ playing: true, positionTicks: local.positionTicks, generation: local.generation });
    },
    externalPause() {
      calls.externalPause += 1;
      local.playing = false;
      return Promise.resolve({ playing: false, positionTicks: local.positionTicks, generation: local.generation });
    },
    externalSeek(seconds) {
      calls.externalSeek.push(seconds);
      if (options.seekError) return Promise.reject(options.seekError);
      local.positionTicks = Math.round(seconds * TICKS);
      return Promise.resolve({ positionTicks: local.positionTicks, generation: local.generation });
    },
    stopPlayer(reason) {
      calls.stopPlayer.push(reason);
      started = false;
      pendingConfirm = null;
      if (startup) {
        const record = startup;
        startup = null;
        record.fail(cancelledError());
      }
      const leaving = reason === 'exit' || String(reason || '').indexOf('watch-room-') === 0;
      if (leaving) {
        for (const waiter of Array.from(waiters)) {
          waiters.delete(waiter);
          waiter.reject(cancelledError());
        }
      }
      for (const listener of Array.from(sessionEndListeners)) {
        listener({
          reason: reason,
          generation: local.generation,
          itemId: local.itemId,
          mediaSourceId: local.mediaSourceId,
          attemptId: local.attemptId
        });
      }
    },
    exitPlayer() {},
    onSessionEnd(listener) {
      sessionEndListeners.add(listener);
      return function () { sessionEndListeners.delete(listener); };
    },
    // Test controls for the route generation: start it manually when
    // `route: 'manual'`, fail the next start, and confirm a delayed start.
    startRoute() { return beginRoute(); },
    failNextStartup(error) { nextStartupError = error || new Error('engine start failed'); },
    releaseStartup() {
      const confirm = pendingConfirm;
      pendingConfirm = null;
      if (!confirm) return false;
      confirm();
      return true;
    },
    failStartup(error) {
      if (!startup) return false;
      const record = startup;
      pendingConfirm = null;
      record.fail(error || new Error('engine start failed'));
      return true;
    }
  };
  return stub;
}

// makeApi answers the watch routes the controller uses. options can override any
// route with a function; the default returns a successful create/join flow.
function makeApi(options) {
  options = options || {};
  const calls = [];
  function route(pathname, requestOptions) {
    calls.push({ path: pathname, options: requestOptions || {} });
    return null;
  }
  const api = async function (pathname, requestOptions) {
    route(pathname, requestOptions);
    const overrides = options.overrides || {};
    for (const key of Object.keys(overrides)) {
      if (pathname === key || pathname.indexOf(key) === 0) {
        // A prefix override may claim only some methods/paths of its subtree; an
        // explicit undefined result means "use the default route below".
        const value = overrides[key](pathname, requestOptions, calls);
        if (value !== undefined) return value;
        break;
      }
    }
    if (pathname === PREFIX + '/Clock') {
      if (options.clock) return options.clock(pathname, requestOptions, calls);
      return { serverTimeMs: NOW, bootId: 'boot-1' };
    }
    if (pathname === PREFIX + '/Rooms' && requestOptions && requestOptions.method === 'POST') {
      return {
        roomId: 'room-1',
        memberId: 'm-host',
        invite: 'invite-1',
        inviteExpiresAtMs: NOW + 600000,
        snapshot: snapshot()
      };
    }
    if (/\/Join$/.test(pathname)) {
      return {
        roomId: 'room-1',
        memberId: 'm-guest',
        snapshot: snapshot({ ownerMemberId: 'm-host' })
      };
    }
    if (/\/Ready$/.test(pathname)) {
      return { snapshot: snapshot() };
    }
    if (/\/Commands$/.test(pathname)) {
      return { snapshot: snapshot({ revision: 4 }) };
    }
    if (pathname === PREFIX + '/Rooms/room-1') {
      return { snapshot: snapshot() };
    }
    if (/\/Leave$/.test(pathname)) return {};
    if (pathname === PREFIX + '/Rooms/room-1' && requestOptions && requestOptions.method === 'DELETE') return {};
    return {};
  };
  api.calls = calls;
  return api;
}

// readyCalls returns the Ready requests the controller actually sent; the
// startup tests assert on that count rather than on internal flags.
function readyCalls(env) {
  return env.api.calls.filter(call => /\/Ready$/.test(call.path) && call.options && call.options.method === 'POST');
}

// snapshotAt freezes the room timeline at one position, so the start position a
// room asks the player for is observable.
function snapshotAt(positionTicks) {
  return snapshot({ timeline: { positionTicks: positionTicks, rate: 1, playing: false, serverTimeMs: NOW } });
}

// apiWithRoomSnapshot answers every room read with the given snapshot: it drives
// the create response, the Ready response and the refresh read consistently.
function apiWithRoomSnapshot(roomSnapshot) {
  return makeApi({
    overrides: {
      [PREFIX + '/Rooms/room-1/Ready']: () => ({ snapshot: roomSnapshot }),
      [PREFIX + '/Rooms/room-1']: pathname => (pathname === PREFIX + '/Rooms/room-1'
        ? { snapshot: roomSnapshot } : undefined),
      [PREFIX + '/Rooms']: (pathname, requestOptions) => (pathname === PREFIX + '/Rooms'
        && requestOptions && requestOptions.method === 'POST'
        ? { roomId: 'room-1', memberId: 'm-host', invite: 'invite-1', inviteExpiresAtMs: NOW + 600000, snapshot: roomSnapshot }
        : undefined)
    }
  });
}

// waitFor yields microtasks until the predicate holds (bounded): the controller
// chains several API awaits before it reaches the route generation.
async function waitFor(predicate, rounds) {
  for (let i = 0; i < (rounds || 200); i++) {
    if (predicate()) return true;
    await Promise.resolve();
  }
  return predicate();
}

// playingApi keeps every room read on a playing timeline, so member-side
// drift/clock behaviour can be driven deterministically.
function playingApi() {
  const playingSnapshot = () => snapshot({
    phase: 'playing',
    timeline: { positionTicks: 5 * TICKS, rate: 1, playing: true, serverTimeMs: NOW }
  });
  const base = makeApi();
  const api = async function (pathname, requestOptions) {
    if (pathname === PREFIX + '/Rooms' && requestOptions && requestOptions.method === 'POST') {
      api.calls.push({ path: pathname, options: requestOptions });
      return { roomId: 'room-1', memberId: 'm-host', invite: 'invite-1', snapshot: playingSnapshot() };
    }
    if (/\/Ready$/.test(pathname)) {
      api.calls.push({ path: pathname, options: requestOptions });
      return { snapshot: playingSnapshot() };
    }
    if (pathname === PREFIX + '/Rooms/room-1') {
      api.calls.push({ path: pathname, options: requestOptions });
      return { snapshot: playingSnapshot() };
    }
    return base(pathname, requestOptions);
  };
  api.calls = [];
  return api;
}

function makeFetch(options) {
  options = options || {};
  const calls = [];
  const responses = (options.responses || []).slice();
  const fetchImpl = function (url, requestOptions) {
    calls.push({ url: url, options: requestOptions || {} });
    if (responses.length) return Promise.resolve(responses.shift());
    return Promise.resolve(streamResponse([], { stayOpen: true }));
  };
  fetchImpl.calls = calls;
  return fetchImpl;
}

async function makeController(options) {
  options = options || {};
  const mod = freshModule();
  const clockState = { time: options.startTime === undefined ? NOW : options.startTime };
  const timers = fakeTimers(clockState);
  const api = options.api || makeApi();
  const fetchImpl = options.fetch || makeFetch();
  const playback = options.playback || playbackStub();
  const states = [];
  const controller = mod.create({
    api: api,
    fetch: fetchImpl,
    now: function () { return clockState.time; },
    timers: timers,
    getToken: function () { return 'local-token'; },
    playback: playback,
    location: { origin: 'https://eio.example', pathname: '/web/', search: '', hash: '#/home' },
    onCorrection: options.onCorrection
  });
  controller.subscribe(function (state) { states.push(state); });
  return {
    mod: mod, controller: controller, api: api, fetch: fetchImpl, playback: playback,
    timers: timers, clockState: clockState, states: states,
    latest: function () { return states.length ? states[states.length - 1] : controller.getState(); }
  };
}

/* ------------------------------------------------------------ UMD shape */

test('watch-room.js is a single-factory UMD export with frozen constants', () => {
  const mod = freshModule();
  assert.equal(typeof mod.create, 'function');
  assert.ok(Object.isFrozen(mod));
  assert.equal(globalThis.EIOWatchRoom, mod);
  assert.equal((MODULE_SRC.match(/function create\s*\(/g) || []).length, 1);
  assert.equal(mod.API_PREFIX, PREFIX);
  assert.equal(mod.CLOCK_EMA, 0.4);
  assert.equal(mod.DRIFT_THRESHOLD_TICKS, Math.round(0.75 * TICKS));
  assert.equal(mod.SAMPLE_INTERVAL_MS, 2000);
  assert.deepEqual(Object.keys(mod.STATUS).sort(), ['ACTIVE', 'CLOSED', 'CREATING', 'ERROR', 'IDLE', 'JOINING']);
  assert.deepEqual(mod.COMMANDS.slice(), ['play', 'pause', 'seek']);
});

test('a window-rooted page exports on window even when it differs from globalThis', () => {
  const windowObject = {};
  const context = vm.createContext({ console: console, window: windowObject });
  vm.runInContext(MODULE_SRC, context);
  const globalObject = vm.runInContext('globalThis', context);
  assert.equal(typeof windowObject.EIOWatchRoom.create, 'function');
  assert.equal(globalObject.EIOWatchRoom, undefined);
});

test('create() refuses to run without the injected api and fetch seams', () => {
  const mod = freshModule();
  assert.throws(() => mod.create({ fetch: () => {} }), /api\(path, options\) is required/);
  // The module falls back to the page's global fetch, so the "no fetch at all"
  // contract has to be exercised in a realm that has none (Node has fetch since
  // v18, which is also why the main-realm call above does not throw).
  const sandbox = { window: {} };
  vm.runInContext(MODULE_SRC, vm.createContext(sandbox));
  assert.throws(() => sandbox.window.EIOWatchRoom.create({ api: () => {} }), /fetch is required/);
});

/* --------------------------------------------------------- create / join */

test('a host creates a room, calibrates the clock and starts the exact source paused', async () => {
  const env = await makeController();
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  assert.equal(env.latest().status, 'active');
  assert.equal(env.latest().roomId, 'room-1');
  assert.equal(env.latest().isOwner, true);
  assert.equal(env.latest().clock.samples >= 1, true, 'clock calibrated');
  // Exact source, paused start, never a fallback to another version.
  assert.equal(env.playback.calls.playItem.length, 1);
  const played = env.playback.calls.playItem[0];
  assert.equal(played.mediaSourceId, 'virt-src');
  assert.equal(played.options.requireExactSource, true);
  assert.equal(played.options.paused, true);
  assert.equal(played.options.startSeconds, 5);
  // Ready carries the reported attempt of the room's source epoch.
  const ready = env.api.calls.filter(call => /\/Ready$/.test(call.path));
  assert.equal(ready.length, 1);
  assert.deepEqual(JSON.parse(ready[0].options.body), { sourceEpoch: 1, attemptId: 'attempt-1', ready: true });
  assert.equal(env.latest().ready, true);
  // The SSE stream is authenticated by the local login header only.
  assert.equal(env.fetch.calls.length >= 1, true);
  assert.equal(env.fetch.calls[0].options.headers['X-Emby-Token'], 'local-token');
});

test('a guest joins with the invite and reports the same exact source', async () => {
  const env = await makeController();
  await env.controller.joinRoom('room-1', 'invite-1');
  await settle();
  assert.equal(env.latest().status, 'active');
  assert.equal(env.latest().memberId, 'm-guest');
  assert.equal(env.latest().isOwner, false);
  const joinCall = env.api.calls.find(call => /\/Join$/.test(call.path));
  assert.deepEqual(JSON.parse(joinCall.options.body), { invite: 'invite-1' });
  assert.equal(env.playback.calls.playItem[0].mediaSourceId, 'virt-src');
});

test('late generation: a delayed create response cannot replace a newer join', async () => {
  const pendingCreate = deferred();
  const api = makeApi({
    overrides: {
      [PREFIX + '/Rooms']: (pathname, requestOptions) => {
        if (pathname === PREFIX + '/Rooms' && requestOptions && requestOptions.method === 'POST') {
          return pendingCreate.promise;
        }
        return undefined;
      },
      [PREFIX + '/Rooms/room-1/Join']: () => ({
        roomId: 'room-1', memberId: 'm-guest', snapshot: snapshot({ revision: 2, ownerMemberId: 'm-host' })
      })
    }
  });
  const env = await makeController({ api: api });
  const creating = env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  assert.equal(env.latest().status, 'creating');
  await env.controller.joinRoom('room-1', 'invite-1');
  await settle();
  assert.equal(env.latest().status, 'active');
  assert.equal(env.latest().memberId, 'm-guest');
  pendingCreate.resolve({
    roomId: 'room-old', memberId: 'm-host', invite: 'old', snapshot: snapshot({ roomId: 'room-old' })
  });
  await creating;
  await settle();
  assert.equal(env.latest().memberId, 'm-guest', 'the late create generation was discarded');
  assert.notEqual(env.latest().roomId, 'room-old');
});

/* ------------------------------------- I1: real route-generation startup */

// The room must never decide readiness from the navigation promise: playItem
// only changes the hash, the real player generation (and its attempt) is created
// by the router later. This is the first-entry timing the review reproduced.
test('I1 first entry: Ready waits for the real route generation, not the navigation promise', async () => {
  const env = await makeController({
    playback: playbackStub({ route: 'manual' }),
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  const creating = env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await waitFor(() => env.playback.calls.playItem.length === 1);
  await settle(10);
  // playItem navigated, but the router has not created a player generation yet:
  // reading this null snapshot is exactly what produced the false version
  // mismatch. The room now waits for the startup result instead.
  assert.equal(env.playback.playbackSnapshot(), null);
  assert.equal(env.playback.calls.awaitStartup, 1, 'the room asks for the route startup result');
  assert.equal(readyCalls(env).length, 0, 'no Ready before the engine generation exists');

  env.playback.startRoute();
  await creating;
  await settle();
  assert.equal(env.latest().status, 'active');
  const ready = readyCalls(env);
  assert.equal(ready.length, 1, 'exactly one Ready is submitted after the engine confirmed');
  assert.deepEqual(JSON.parse(ready[0].options.body), { sourceEpoch: 1, attemptId: 'attempt-1', ready: true });
  assert.equal(env.latest().ready, true);
  assert.equal(env.latest().local.attemptId, 'attempt-1');
});

test('I1 zero start: a room at position 0 asks the engine for 0, not the account resume point', async () => {
  const env = await makeController({
    api: apiWithRoomSnapshot(snapshotAt(0)),
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  const played = env.playback.calls.playItem[0];
  assert.equal(played.options.startSeconds, 0);
  assert.equal(played.options.paused, true);
  assert.equal(played.options.requireExactSource, true);
  assert.deepEqual(JSON.parse(readyCalls(env)[0].options.body),
    { sourceEpoch: 1, attemptId: 'attempt-1', ready: true });
});

test('I1 delayed startup: no Ready until the engine confirms load and pause', async () => {
  const env = await makeController({
    playback: playbackStub({ delayStartup: true }),
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  const creating = env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 5 });
  await waitFor(() => env.playback.calls.awaitStartup === 1);
  await settle(10);
  assert.equal(readyCalls(env).length, 0, 'a pending engine start is not ready');
  assert.equal(env.playback.calls.playItem[0].options.paused, true, 'the room starts the engine paused');

  assert.equal(env.playback.releaseStartup(), true);
  await creating;
  await settle();
  assert.equal(readyCalls(env).length, 1);
  assert.equal(JSON.parse(readyCalls(env)[0].options.body).attemptId, 'attempt-1');
  assert.equal(env.latest().ready, true);
});

test('I1 startup failure: the room surfaces the real error and never reports Ready', async () => {
  const env = await makeController({
    playback: playbackStub({ startupError: new Error('播放信息服务未返回可用媒体源') }),
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  assert.equal(env.latest().ready, false);
  assert.match(env.latest().error, /无法按房间版本启动播放/);
  assert.match(env.latest().error, /播放信息服务未返回可用媒体源/);
  assert.equal(readyCalls(env).length, 0, 'a failed start never claims Ready');
});

test('I1 same-route restart failure: the room reports the error instead of waiting forever', async () => {
  // 重新播放 on the already-open player route: playItem awaits
  // startPlayerFromRoute, whose failure also tears the generation down. The
  // room must still receive that error (a pending-startup failure), not hang.
  const playback = playbackStub({ syncRoute: true });
  const env = await makeController({
    playback: playback,
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  assert.equal(env.latest().ready, true, 'the first start succeeded');

  playback.failNextStartup(new Error('转码会话创建失败'));
  const result = await env.controller.restartPlayback();
  await settle();
  assert.equal(result, false);
  assert.match(env.latest().error, /无法按房间版本启动播放/);
  assert.match(env.latest().error, /转码会话创建失败/);
  assert.equal(env.latest().ready, false);
});

test('I1 source switch: a startup from the previous epoch can never submit Ready for the new one', async () => {
  let currentSnapshot = snapshot();
  const api = makeApi({
    overrides: {
      [PREFIX + '/Rooms/room-1']: pathname => (pathname === PREFIX + '/Rooms/room-1'
        ? { snapshot: currentSnapshot } : undefined)
    }
  });
  const playback = playbackStub({ delayStartup: true });
  const env = await makeController({
    api: api, playback: playback,
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  const creating = env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await waitFor(() => playback.calls.awaitStartup === 1);

  // The room source changes while the old generation is still starting.
  currentSnapshot = snapshot({ sourceEpoch: 2, revision: 9 });
  await env.controller.refresh();
  await settle();
  assert.equal(env.latest().sourceEpoch, 2);
  assert.match(env.latest().notice, /播放源已更新/);

  playback.releaseStartup();
  await creating;
  await settle();
  assert.equal(readyCalls(env).length, 0, 'the superseded startup cannot Ready the new epoch');
  assert.equal(env.latest().ready, false);
  assert.equal(env.latest().local.attemptId, '');
});

test('I1 exit cancels a pending startup: the late confirmation never submits Ready', async () => {
  const playback = playbackStub({ delayStartup: true });
  const env = await makeController({
    playback: playback,
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  const creating = env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await waitFor(() => playback.calls.awaitStartup === 1);

  await env.controller.leaveRoom();
  await creating;
  await settle();
  assert.equal(env.latest().status, 'idle');
  assert.equal(readyCalls(env).length, 0, 'leaving the room cancels the pending Ready');
  assert.equal(playback.calls.stopPlayer.indexOf('watch-room-leave') >= 0, true,
    'the session teardown is told to cancel the route generation');
  assert.equal(env.latest().error, '');
});

/* -------------------------------------------------------------- clock */

test('clock calibration keeps the lowest-RTT sample and smooths later samples with EMA 0.4', async () => {
  const samples = [
    { rtt: 100, serverTime: NOW + 5000 },
    { rtt: 10, serverTime: NOW + 5000 },
    { rtt: 200, serverTime: NOW + 5000 }
  ];
  let index = 0;
  const clockState = { time: NOW };
  const api = makeApi({
    overrides: {
      [PREFIX + '/Clock']: () => {
        const sample = samples[index % samples.length];
        index += 1;
        clockState.time += sample.rtt;
        return { serverTimeMs: sample.serverTime, bootId: 'boot-1' };
      }
    }
  });
  const mod = freshModule();
  const controller = mod.create({
    api: api, fetch: makeFetch(), now: () => clockState.time,
    timers: fakeTimers(clockState), getToken: () => 'token', playback: playbackStub()
  });
  await controller.calibrateClock();
  const first = controller.getState().clock;
  // The 10ms RTT sample wins: offset = serverTime - (start + finish) / 2.
  assert.equal(first.rttMs, 10);
  assert.equal(first.offsetMs, 5000 - 105);
  assert.equal(first.samples, 1);
  assert.equal(first.trusted, true);

  // A second round with a different server offset is smoothed, not replaced.
  samples[0] = { rtt: 8, serverTime: NOW + 5100 };
  samples[1] = { rtt: 9, serverTime: NOW + 5100 };
  samples[2] = { rtt: 8, serverTime: NOW + 5100 };
  index = 0;
  await controller.calibrateClock();
  const second = controller.getState().clock;
  assert.equal(second.samples, 2);
  assert.equal(second.rttMs, 8);
  // The winning 8ms sample started at local NOW+310 and finished at NOW+318:
  // freshOffset = 5100 - 314 = 4786, then EMA 0.4 against the previous 4895.
  const freshOffset = 4786;
  const expected = 0.4 * freshOffset + 0.6 * first.offsetMs;
  assert.ok(Math.abs(second.offsetMs - expected) < 1.01, 'EMA 0.4 applied: ' + second.offsetMs + ' vs ' + expected);
});

test('the authoritative position advances from the anchor at rate 1', async () => {
  const env = await makeController({ api: playingApi() });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  assert.equal(env.latest().positionTicks, 5 * TICKS);
  env.clockState.time += 4000;
  assert.equal(env.controller.currentPositionTicks(), 9 * TICKS);
  // The frozen runtime is a hard clamp for a runaway anchor.
  env.clockState.time += 10 * 60 * 60 * 1000;
  assert.equal(env.controller.currentPositionTicks(), 3600 * TICKS);
});

/* ---------------------------------------------------- command idempotency */

test('a failed host command is retried with the same commandId', async () => {
  const seen = [];
  let failOnce = true;
  const api = makeApi({
    overrides: {
      [PREFIX + '/Rooms/room-1/Commands']: (path, requestOptions) => {
        const body = JSON.parse(requestOptions.body);
        seen.push(body);
        if (failOnce) {
          failOnce = false;
          const error = new Error('network');
          throw error;
        }
        return { snapshot: snapshot({ revision: 4 }) };
      }
    }
  });
  const env = await makeController({ api: api });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  const result = await env.controller.pause();
  await settle();
  assert.equal(result, null);
  const retried = await env.controller.retryCommand();
  await settle();
  assert.ok(retried, 'retry resolved');
  assert.equal(seen.length, 2);
  assert.equal(seen[0].commandId, seen[1].commandId, 'a retry reuses the idempotency key');
  assert.equal(seen[0].action, 'pause');
  assert.equal(seen[0].expectedRevision, 3);
});

test('a stale-revision conflict keeps the same commandId for the next revision', async () => {
  const seen = [];
  let first = true;
  const api = makeApi({
    overrides: {
      [PREFIX + '/Rooms/room-1/Commands']: (path, requestOptions) => {
        const body = JSON.parse(requestOptions.body);
        seen.push(body);
        if (first) {
          first = false;
          const error = new Error('409: stale');
          error.status = 409;
          error.payload = { kind: 'watch-room-stale-revision', message: '房间状态已更新', snapshot: snapshot({ revision: 8 }) };
          throw error;
        }
        return { snapshot: snapshot({ revision: 9 }) };
      }
    }
  });
  const env = await makeController({ api: api });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  await env.controller.play();
  await settle();
  assert.equal(env.latest().revision, 8, 'the conflict snapshot was applied');
  await env.controller.retryCommand();
  await settle();
  assert.equal(seen.length, 2);
  assert.equal(seen[0].commandId, seen[1].commandId);
  assert.equal(seen[1].expectedRevision, 8, 'the retry uses the refreshed revision');
});

test('non-host commands are rejected locally without a request', async () => {
  const env = await makeController();
  await env.controller.joinRoom('room-1', 'invite-1');
  await settle();
  const before = env.api.calls.filter(call => /\/Commands$/.test(call.path)).length;
  await env.controller.pause();
  await settle();
  const after = env.api.calls.filter(call => /\/Commands$/.test(call.path)).length;
  assert.equal(after, before);
  assert.match(env.latest().notice, /只有房主/);
});

/* ----------------------------------------------------------- reconnect */

test('reconnect re-calibrates the clock, refreshes the snapshot and replays with Last-Event-ID', async () => {
  const firstStream = streamResponse([sseFrame('snapshot', 4, { snapshot: snapshot({ eventSeq: 4 }) })]);
  const secondStream = streamResponse([], { stayOpen: true });
  const fetchCalls = [];
  let fetchCount = 0;
  const fetchImpl = (url, requestOptions) => {
    fetchCalls.push({ url: url, options: requestOptions || {} });
    fetchCount += 1;
    if (fetchCount === 1) return Promise.resolve(firstStream);
    return Promise.resolve(secondStream);
  };
  const env = await makeController({ fetch: fetchImpl });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  // The first stream ended: the controller schedules a bounded reconnect.
  assert.equal(env.latest().streamState, 'reconnecting');
  const clockBefore = env.api.calls.filter(call => call.path === PREFIX + '/Clock').length;
  const roomBefore = env.api.calls.filter(call => call.path === PREFIX + '/Rooms/room-1').length;
  await env.timers.advance(600);
  await settle();
  assert.ok(env.api.calls.filter(call => call.path === PREFIX + '/Clock').length > clockBefore, 'clock re-calibrated');
  assert.ok(env.api.calls.filter(call => call.path === PREFIX + '/Rooms/room-1').length > roomBefore, 'snapshot refreshed');
  assert.equal(fetchCalls.length, 2);
  assert.equal(fetchCalls[1].options.headers['Last-Event-ID'], '4', 'reconnect replays after the last event');
  assert.match(fetchCalls[1].url, /lastEventId=4/);
});

test('I2 membership removed by the server re-check ends the reconnect loop', async () => {
  // The SSE re-validation removes a member when the frozen source's visibility
  // tightened. The next snapshot read answers "room not found": the client must
  // end the local session instead of reconnecting forever.
  let removed = false;
  const api = makeApi({
    overrides: {
      [PREFIX + '/Rooms/room-1']: () => {
        if (!removed) return undefined;
        const error = new Error('404: 房间不存在或无权访问');
        error.status = 404;
        error.payload = { kind: 'watch-room-not-found', message: '房间不存在或无权访问' };
        throw error;
      }
    }
  });
  const env = await makeController({
    api: api,
    fetch: () => Promise.resolve(streamResponse([]))
  });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  assert.equal(env.latest().status, 'active');
  assert.equal(env.latest().streamState, 'reconnecting', 'the ended stream scheduled a reconnect');

  removed = true;
  await env.timers.advance(600);
  await settle();
  assert.equal(env.latest().status, 'closed');
  assert.match(env.latest().notice, /房间权限已变更/);
  assert.equal(env.playback.calls.stopPlayer.indexOf('watch-room-removed') >= 0, true,
    'the local player is stopped when the membership is gone');
});

test('duplicate and out-of-order SSE events never move the room backwards', async () => {
  const stream = streamResponse([
    sseFrame('snapshot', 4, { snapshot: snapshot({ eventSeq: 4, revision: 5 }) }),
    sseFrame('member', 3, { snapshot: snapshot({ eventSeq: 3, revision: 9 }) }),
    sseFrame('transition', 6, { snapshot: snapshot({ eventSeq: 6, revision: 6, phase: 'playing' }) })
  ]);
  const env = await makeController({ fetch: () => Promise.resolve(stream) });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle(80);
  assert.equal(env.latest().eventSeq, 6);
  assert.equal(env.latest().revision, 6, 'the out-of-order event was ignored');
  assert.equal(env.latest().phase, 'playing');
});

/* -------------------------------------------------------------- drift */

test('drift sampling seeks only past 0.75s and honours the correction cooldown', async () => {
  const playback = playbackStub();
  const corrections = [];
  const env = await makeController({
    api: playingApi(),
    playback: playback,
    onCorrection: info => corrections.push(info),
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  // Put the room into playing and make the local engine lag by 2s.
  playback.local.playing = true;
  playback.local.positionTicks = 5 * TICKS - 2 * TICKS;
  const seekCallsBefore = playback.calls.externalSeek.length;
  await env.timers.advance(2100);
  await settle();
  assert.ok(playback.calls.externalSeek.length > seekCallsBefore, 'a 2s drift is corrected');
  const firstSeek = playback.calls.externalSeek[0];
  // The sample fires 2100ms after the anchor (5s) and the local engine lagged
  // 2s, so the authoritative target is ~7.1s, not the paused anchor.
  assert.ok(Math.abs(firstSeek - 7.1) < 0.6, 'seek lands on the authoritative position, got ' + firstSeek);
  assert.equal(corrections.length, 1);
  // Inside the cooldown a second large drift is not corrected again.
  playback.local.positionTicks -= 2 * TICKS;
  const seeksAfterFirst = playback.calls.externalSeek.length;
  await env.timers.advance(2100);
  await settle();
  assert.equal(playback.calls.externalSeek.length, seeksAfterFirst, 'correction cooldown holds');
});

test('a buffering member is not seek-corrected before the engine resumes', async () => {
  const playback = playbackStub();
  const env = await makeController({
    api: playingApi(),
    playback: playback,
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  playback.local.buffering = true;
  playback.local.positionTicks = 5 * TICKS - 3 * TICKS;
  await env.timers.advance(2100);
  await settle();
  assert.equal(playback.calls.externalSeek.length, 0, 'buffering recovery is local first');
});

test('autoplay rejection keeps Ready false and shows an actionable notice', async () => {
  const pendingSnapshot = body => snapshot({
    revision: body && body.ready ? 7 : 8,
    pendingTransition: body && body.ready ? {
      kind: 'play',
      atServerTimeMs: NOW + 50,
      targetPositionTicks: 5 * TICKS,
      revision: 8
    } : null
  });
  const api = makeApi({
    overrides: {
      [PREFIX + '/Rooms/room-1']: () => ({ snapshot: pendingSnapshot({ ready: true }) }),
      [PREFIX + '/Rooms/room-1/Ready']: (path, requestOptions) => ({
        snapshot: pendingSnapshot(JSON.parse(requestOptions.body))
      })
    }
  });
  const playback = playbackStub({ playError: new Error('NotAllowedError') });
  const env = await makeController({
    api: api,
    playback: playback,
    fetch: () => Promise.resolve(streamResponse([], { stayOpen: true }))
  });
  await env.controller.createRoom({ itemId: 'virt-item', mediaSourceId: 'virt-src', positionTicks: 0 });
  await settle();
  assert.equal(playback.calls.externalPlay, 0, 'the scheduled play has not fired yet');
  await env.timers.advance(100);
  await settle();
  assert.equal(playback.calls.externalPlay, 1, 'the scheduled transition ran through the confirmed transport');
  assert.equal(env.latest().ready, false, 'a rejected autoplay is never reported as ready');
  assert.match(env.latest().notice, /自动播放/);
  const readyCalls = env.api.calls.filter(call => /\/Ready$/.test(call.path));
  const lastReady = readyCalls[readyCalls.length - 1];
  assert.equal(JSON.parse(lastReady.options.body).ready, false, 'Ready(false) reports the real engine state');
});

/* ------------------------------------------------------- invite fragment */

test('web.html loads the watch room scripts before app.js with the rc6 cache buster', () => {
  const watchIndex = HTML_SRC.indexOf('/web/web/watch-room.js?v=v1.4.4-rc6');
  const uiIndex = HTML_SRC.indexOf('/web/web/watch-room-ui.js?v=v1.4.4-rc6');
  const sessionIndex = HTML_SRC.indexOf('/web/web/playback-session.js?');
  const seamIndex = HTML_SRC.indexOf('/web/web/playback-room-seam.js?');
  const appIndex = HTML_SRC.indexOf('/web/web/app.js?');
  assert.ok(watchIndex > 0, 'watch-room.js script tag exists');
  assert.ok(uiIndex > watchIndex, 'watch-room-ui.js follows watch-room.js');
  assert.ok(seamIndex > 0 && seamIndex < sessionIndex, 'the room seam module loads before the session');
  assert.ok(sessionIndex > 0 && sessionIndex < watchIndex, 'session loads before the room scripts');
  assert.ok(appIndex > uiIndex, 'app.js loads last');
  // The entry lives on the item detail page and the room strip in the player.
  assert.match(HTML_SRC, /watchRoom\.openCreate\(itemDetail, currentMediaSourceId\)/);
  assert.match(HTML_SRC, /watchRoom\.toggleReady\(\)/);
  assert.match(HTML_SRC, /watchRoom\.leaveRoom\(\)/);
  assert.match(HTML_SRC, /eio-watch-room-panel/);
});

test('app.js wires the room controller with the playback-session watch seams', () => {
  assert.match(APP_SRC, /window\.EIOWatchRoomUI/);
  assert.match(APP_SRC, /playbackSnapshot, externalPlay, externalPause, externalSeek, onSessionEnd/);
  // I1/I2 seams: the waitable route startup result and the local-control lock.
  assert.match(APP_SRC, /awaitPlaybackStart, setWatchRoomControl/);
  assert.match(APP_SRC, /roomTransportLocked/);
  assert.match(APP_SRC, /playbackFeatures\.watchParty = data\?\.watchParty === true/);
  assert.match(APP_SRC, /watchRoom\.consumeInviteFragment\(\)/);
  assert.match(APP_SRC, /\bwatchRoom,/);
});

test('playback-session.js keeps the narrow watch party seams plus the I1/I2 ones', () => {
  assert.match(SESSION_SRC, /function playbackSnapshot\(\)/);
  assert.match(SESSION_SRC, /function externalPlay\(\)/);
  assert.match(SESSION_SRC, /function externalPause\(\)/);
  assert.match(SESSION_SRC, /function externalSeek\(seconds\)/);
  assert.match(SESSION_SRC, /function onSessionEnd\(listener\)/);
  // I1: one waitable startup result per real route generation, settled after the
  // engine confirmed load/source/pause and rejected on failure. The registry
  // lives in the extracted seam module; the session owns the settle call sites.
  assert.match(SESSION_SRC, /const startup = roomSeam\.beginStartup\(generation\)/);
  assert.match(SESSION_SRC, /startup\.succeed\(buildStartupResult\(player, generation\)\)/);
  assert.match(SESSION_SRC, /startup\.fail\(e\)/);
  assert.match(SESSION_SRC, /function buildStartupResult\(instance, generation\)/);
  assert.match(SESSION_SRC, /function awaitPlaybackStart\(\)/);
  assert.match(SESSION_SRC, /roomSeam\.awaitPlaybackStart\(playbackGeneration\)/);
  assert.match(SESSION_SRC, /roomSeam\.cancelStartup\(endReason, roomSeam\.leavesPlayerPage\(endReason\)\)/);
  // I2: the room lock gates the ordinary local transport controls.
  assert.match(SESSION_SRC, /roomTransportLocked: roomSeam\.roomTransportLocked/);
  assert.match(SESSION_SRC, /setWatchRoomControl: roomSeam\.setRoomActive/);
  assert.match(SESSION_SRC, /roomSeam\.roomTransportBlocked\(\)/);
  assert.match(SESSION_SRC, /function playAdjacent\(episode\)/);
  // Exact-source entry: only the watch party path forbids the first-source fallback.
  assert.match(SESSION_SRC, /requireExactSource/);
  assert.match(SESSION_SRC, /function stopPlayer\(endReason = 'stop'\)/);
  assert.match(SESSION_SRC, /stopPlayer\('exit'\)/);
  // The settled engine seek, not the enqueue, confirms an external Seek.
  assert.match(SESSION_SRC, /runEngineSeek\(target, settle\)/);
});

test('playback-room-seam.js owns the waitable startup registry and the transport lock', () => {
  // UMD surface: loaded by web.html before playback-session.js.
  assert.match(SEAM_SRC, /root\.EIOPlaybackRoomSeam = api/);
  assert.match(SEAM_SRC, /function create\(deps\)/);
  delete require.cache[require.resolve(SEAM_PATH)];
  const seam = require(SEAM_PATH);
  assert.equal(typeof seam.create, 'function');
  assert.ok(Object.isFrozen(seam));
  assert.equal(globalThis.EIOPlaybackRoomSeam, seam, 'the browser page finds the module on window');
  assert.throws(() => seam.create({}), /ref\/computed are required/);
  // I1: one record per route generation; supersede, success, failure and the
  // remembered failure that outlives a teardown.
  assert.match(SEAM_SRC, /function beginStartup\(generation\)/);
  assert.match(SEAM_SRC, /function awaitPlaybackStart\(currentGeneration\)/);
  assert.match(SEAM_SRC, /startupRecord\.fail\(startupError\('superseded'\)\)/);
  assert.match(SEAM_SRC, /function rememberFailure\(error\)/);
  assert.match(SEAM_SRC, /function buildResult\(generation, facts\)/);
  assert.match(SEAM_SRC, /function leavesPlayerPage\(endReason\)/);
  // I2: the room-active ref/computed and the behavioural guard.
  assert.match(SEAM_SRC, /var roomActive = ref\(false\)/);
  assert.match(SEAM_SRC, /var roomTransportLocked = computed\(/);
  assert.match(SEAM_SRC, /function setRoomActive\(active\)/);
  assert.match(SEAM_SRC, /function roomTransportBlocked\(\)/);
  assert.match(SEAM_SRC, /function notifyRoomLocked\(\)/);
  assert.match(SEAM_SRC, /roomTransportLocked: roomTransportLocked/);
});

test('web.html locks the ordinary player controls while a room is active', () => {
  // The progress slider, play/pause button, episode stepping and rate controls
  // carry the lock; episode buttons call the guarded playAdjacent() wrapper.
  assert.match(HTML_SRC, /:disabled="roomTransportLocked \|\| !playerAlive/);
  assert.match(HTML_SRC, /:disabled="roomTransportLocked" :aria-label="wasmPlaying/);
  assert.match(HTML_SRC, /@click="playAdjacent\(nextEpisode\)"/);
  assert.match(HTML_SRC, /@click="playAdjacent\(previousEpisode\)"/);
  assert.match(HTML_SRC, /:disabled="roomTransportLocked \|\| !playerAlive \|\| ratePending/);
  // The room strip still exposes the host command channel and explains the lock.
  assert.match(HTML_SRC, /watchRoom\.play\(\)/);
  assert.match(HTML_SRC, /watchRoom\.pause\(\)/);
  assert.match(HTML_SRC, /普通播放控件已锁定/);
});

test('watch-room-ui.js pushes the room lock into the playback session', () => {
  assert.match(UI_SRC, /function syncLocalControlLock\(active\)/);
  assert.match(UI_SRC, /playback\.setWatchRoomControl\(active === true\)/);
  assert.match(UI_SRC, /syncLocalControlLock\(state\.status === 'active' && !!state\.roomId\)/);
  // Leaving/teardown restores the ordinary controls.
  assert.match(UI_SRC, /syncLocalControlLock\(false\)/);
});

test('watch-room-ui.js reads the invite fragment once and strips it from the address bar', () => {
  const mod = require(MODULE_PATH);
  const UI = require(UI_PATH);
  const replacements = [];
  const invite = UI.create({
    api: async () => ({ watchParty: true }),
    ref: value => ({ value: value }),
    reactive: value => value,
    computed: fn => ({ get value() { return fn(); } }),
    features: () => ({ watchParty: true }),
    getToken: () => 'token',
    playback: null,
    engineModule: mod,
    location: {
      origin: 'https://eio.example',
      pathname: '/web/',
      search: '',
      hash: '#eio-watch=room-1:invite-abc'
    },
    history: { replaceState: (state, title, url) => replacements.push(url) }
  });
  assert.equal(invite.consumeInviteFragment(), true);
  assert.equal(replacements.length, 1);
  assert.equal(replacements[0], '/web/#/home');
  assert.equal(invite.pendingJoin.value.roomId, 'room-1');
  assert.equal(invite.pendingJoin.value.invite, 'invite-abc');
  assert.equal(invite.panel.value, 'join');
  invite.dispose();
});
