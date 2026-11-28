'use strict';
/* Execution ticket I1/I2 — genuine router + playback-session integration.
 *
 * The controller suite (web-watch-room.test.cjs) drives watch-room.js with a
 * route-generation adapter. This file closes the other half: it boots the real
 * public/web scripts through the shared VM harness (same load order as
 * web.html), loads watch-room.js/watch-room-ui.js where the page loads them, and
 * lets app.js create the real watchRoom controller over the real
 * playback-session.js. Room playback therefore travels the production entry:
 *
 *   watchRoom.createRoom -> playback.playItem -> location.hash
 *   -> app.js hashchange router -> startPlayerFromRoute -> strict PlaybackInfo
 *   -> engine load/pause -> awaitPlaybackStart result -> POST Ready.
 *
 * Covered:
 *  - I1: Ready is submitted only after the real router generation confirmed the
 *    engine (no snapshot read after the navigation promise), and the attempt id
 *    is the negotiated strict attempt;
 *  - I1: a delayed engine start keeps Ready pending until the engine confirms;
 *  - I1: a room at position 0 asks the engine for 0 and performs no resume seek;
 *  - I2: ordinary local controls (play/pause, seek, episode stepping, rate) are
 *    locked while the room is active, the host's room command channel still
 *    works, and leaving the room restores ordinary playback controls.
 *
 * Not covered (reported, never claimed): two real browsers, real media, autoplay
 * policy, real upstream/CDN traffic, network jitter and touch gestures.
 */
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { harness, makeStorage } = require('./web-ui-harness.cjs');
const { playbackInfo: strictPlaybackInfo, isSessionEvent } = require('./web-playback-fixture.cjs');

const WEB_DIR = path.join(__dirname, '..', 'public', 'web');
const ROOM_SRC = fs.readFileSync(path.join(WEB_DIR, 'watch-room.js'), 'utf8');
const ROOM_UI_SRC = fs.readFileSync(path.join(WEB_DIR, 'watch-room-ui.js'), 'utf8');
const TICKS = 10000000;
const PREFIX = '/eio/watch/v1';

function roomItem() {
  return {
    Id: 'virt-item',
    Name: 'Movie',
    Type: 'Movie',
    RunTimeTicks: 3600 * TICKS,
    MediaSources: [roomMediaSource()]
  };
}

function roomMediaSource() {
  return {
    Id: 'virt-src',
    Name: '1080p',
    Container: 'mp4',
    DirectStreamUrl: '/Videos/virt-item/stream.mp4?MediaSourceId=virt-src',
    MediaStreams: [
      { Type: 'Audio', Index: 1, DisplayTitle: 'AAC', IsDefault: true },
      { Type: 'Subtitle', Index: 2, DisplayTitle: '中文', IsDefault: true }
    ]
  };
}

function roomSnapshot(overrides) {
  return Object.assign({
    roomId: 'room-1',
    bootId: 'boot-1',
    revision: 1,
    sourceEpoch: 1,
    eventSeq: 1,
    phase: 'waiting',
    ownerMemberId: 'm-1',
    item: { itemId: 'virt-item', mediaSourceId: 'virt-src' },
    timeline: { positionTicks: 0, rate: 1, playing: false, serverTimeMs: Date.now() },
    pendingTransition: null,
    members: [{ memberId: 'm-1', name: 'alice', owner: true, ready: false, online: true }],
    runtimeTicks: 3600 * TICKS,
    itemName: 'Movie',
    mediaSourceName: '1080p'
  }, overrides || {});
}

function makePlayerClass(options) {
  options = options || {};
  const instances = [];
  class FakePlayer {
    constructor() {
      this.sessionId = 'ps-' + (instances.length + 1);
      this.mediaSource = null;
      this.item = null;
      this.positionTicks = 0;
      this.duration = 0;
      this.playing = false;
      this.subtitleIndex = -1;
      this.volume = 1;
      this._rate = 1;
      this.instanceNumber = instances.length + 1;
      this.loadCalls = [];
      this.pauseCalls = 0;
      this.playCalls = 0;
      this.seekCalls = [];
      this.loadResolve = null;
      instances.push(this);
    }
    get playbackRate() { return this._rate; }
    async setPlaybackRate(rate) { this._rate = rate; return rate; }
    load(url, mediaSource, item, opts) {
      this.loadCalls.push({ url: url, mediaSource: mediaSource, item: item, opts: opts || {} });
      this.mediaSource = mediaSource;
      this.item = item;
      this.duration = (item && item.RunTimeTicks ? item.RunTimeTicks : 3600 * TICKS) / TICKS;
      const confirm = () => {
        this.playing = true;
        this.onState && this.onState({
          mode: 'mse', playing: true, loading: false, time: this.positionTicks / TICKS,
          duration: this.duration, playbackRate: this._rate
        });
      };
      if (options.gateInstance === this.instanceNumber) {
        // Delayed engine start: the navigation/PlaybackInfo leg is already
        // complete, only the engine confirmation is withheld until loadResolve.
        return new Promise(resolve => {
          this.loadResolve = () => { confirm(); resolve(); };
        });
      }
      confirm();
      return Promise.resolve();
    }
    async seek(seconds) {
      this.seekCalls.push(seconds);
      this.positionTicks = Math.round(seconds * TICKS);
      this.onState && this.onState({
        mode: 'mse', playing: this.playing, loading: false, time: seconds,
        duration: this.duration, playbackRate: this._rate
      });
    }
    async pause() {
      this.pauseCalls += 1;
      this.playing = false;
      this.onState && this.onState({
        mode: 'mse', playing: false, loading: false, time: this.positionTicks / TICKS,
        duration: this.duration, playbackRate: this._rate
      });
    }
    async play() {
      this.playCalls += 1;
      this.playing = true;
      this.onState && this.onState({
        mode: 'mse', playing: true, loading: false, time: this.positionTicks / TICKS,
        duration: this.duration, playbackRate: this._rate
      });
    }
    setVolume(value) { this.volume = value; }
    async selectAudio() { return true; }
    async selectSubtitle() { return true; }
    destroy() { this.destroyed = true; return Promise.resolve(); }
  }
  return { FakePlayer: FakePlayer, instances: instances };
}

function streamResponse() {
  return {
    ok: true,
    status: 200,
    headers: { get: function () { return null; } },
    body: {
      getReader() {
        return {
          read() { return new Promise(function () {}); },
          cancel() {}
        };
      }
    }
  };
}

// makeReply answers the production endpoints the room entry touches: the watch
// API, strict PlaybackInfo, item detail and session events. Every call is
// recorded so the tests assert on the real request, not on internal state.
function makeReply(state, options) {
  const reply = function (url, opts) {
    const p = url.pathname;
    const method = (opts && opts.method) || 'GET';
    if (p === '/System/PlaybackFeatures') return { watchParty: true, dualCache: false };
    if (p === '/Users/user') return { Id: 'user', Policy: {} };
    if (p === PREFIX + '/Clock') return { serverTimeMs: Date.now(), bootId: 'boot-1' };
    if (p === PREFIX + '/Rooms' && method === 'POST') {
      state.createCalls.push(JSON.parse((opts && opts.body) || '{}'));
      return {
        roomId: 'room-1', bootId: 'boot-1', memberId: 'm-1', invite: 'invite-1',
        inviteExpiresAtMs: Date.now() + 600000, snapshot: roomSnapshot()
      };
    }
    if (/\/Rooms\/room-1$/.test(p) && method === 'GET') return { snapshot: roomSnapshot() };
    if (/\/Rooms\/room-1\/Ready$/.test(p)) {
      const body = JSON.parse((opts && opts.body) || '{}');
      state.readyCalls.push({ body: body, opts: opts });
      return {
        snapshot: roomSnapshot({
          revision: 2,
          members: [{ memberId: 'm-1', name: 'alice', owner: true, ready: !!body.ready, online: true }]
        })
      };
    }
    if (/\/Rooms\/room-1\/Commands$/.test(p)) {
      state.commandCalls.push(JSON.parse((opts && opts.body) || '{}'));
      return { snapshot: roomSnapshot({ revision: 3 }) };
    }
    if (/\/Rooms\/room-1\/Leave$/.test(p)) return {};
    if (/\/PlaybackInfo$/.test(p)) {
      const response = strictPlaybackInfo([roomMediaSource()], 'sess');
      state.negotiatedAttempt = response.MediaSources[0].EioAttemptId;
      state.playbackInfoCalls += 1;
      return response;
    }
    if (/\/Items\/virt-item$/.test(p)) return roomItem();
    if (/\/Episodes$/.test(p) || /\/NextUp$/.test(p)) return { Items: [] };
    if (isSessionEvent(p)) return {};
    return { Items: [] };
  };
  reply.state = state;
  return reply;
}

function makeEnv(options) {
  options = options || {};
  const state = {
    createCalls: [], readyCalls: [], commandCalls: [],
    negotiatedAttempt: '', playbackInfoCalls: 0, apiCalls: []
  };
  const players = makePlayerClass(options.player);
  const reply = makeReply(state);
  let env = null;
  env = harness({
    storage: makeStorage({ eio_token: 'token', eio_user_id: 'user' }),
    reply: reply,
    beforeApp: context => {
      // Load the room modules exactly where web.html loads them: after
      // playback-session.js, before app.js. app.js then constructs the real
      // watchRoom controller over the real session.
      vm.runInContext(ROOM_SRC, context);
      vm.runInContext(ROOM_UI_SRC, context);
      context.EIOPlayer = players.FakePlayer;
      const baseFetch = context.fetch;
      context.fetch = async function (url, fetchOptions) {
        const parsed = new URL(url, 'http://localhost');
        state.apiCalls.push({ path: parsed.pathname, options: fetchOptions || {} });
        if (/\/Events$/.test(parsed.pathname)) return streamResponse();
        return baseFetch(url, fetchOptions);
      };
      if (options.beforeApp) options.beforeApp(context);
    }
  });
  env.state = state;
  env.players = players;
  return env;
}

async function settle(rounds) {
  for (let i = 0; i < (rounds || 60); i++) await Promise.resolve();
}

async function waitFor(predicate, rounds) {
  for (let i = 0; i < (rounds || 400); i++) {
    if (predicate()) return true;
    await Promise.resolve();
  }
  return predicate();
}

function fireHashChange(env) {
  const handlers = ((env.listeners.window || {}).hashchange || []).slice();
  for (const handler of handlers) handler();
}

async function cleanup(env) {
  if (!env) return;
  try { env.app.watchRoom && env.app.watchRoom.dispose(); } catch (e) {}
  try { env.app.exitPlayer(); } catch (e) {}
  try { env.app.playerUI.dispose(); } catch (e) {}
  try { env.app.rateUI.dispose(); } catch (e) {}
}

// bootRoom creates the room and lets the production router start the player.
// It returns once the room has submitted its Ready request.
async function bootRoom(env, options) {
  options = options || {};
  await env.mountedHooks[0]();
  await settle();
  env.app.watchRoom.openCreate(roomItem(), 'virt-src');
  const creating = env.app.watchRoom.createRoom();
  const navigated = await waitFor(() => env.context.window.location.hash === '#/play/virt-item');
  assert.ok(navigated, 'playItem navigates to the player route');
  if (options.onNavigated) await options.onNavigated(env);
  fireHashChange(env);
  const ready = await waitFor(() => env.state.readyCalls.length === 1);
  assert.ok(ready, 'the room submits Ready after the route generation confirmed');
  await creating;
  await settle();
  return ready;
}

test('I1 real router: Ready carries the negotiated attempt after engine load/pause', async () => {
  const env = makeEnv();
  try {
    assert.equal(env.state.readyCalls.length, 0);
    await bootRoom(env);
    assert.equal(env.players.instances.length, 1, 'the router created exactly one player');
    const player = env.players.instances[0];
    assert.equal(player.pauseCalls, 1, 'the room starts the engine paused');
    assert.equal(player.loadCalls.length, 1);
    assert.ok(player.loadCalls[0].url, 'the engine received a strict resource URL');
    const ready = env.state.readyCalls[0].body;
    assert.equal(ready.ready, true);
    assert.equal(ready.sourceEpoch, 1);
    assert.equal(ready.attemptId, env.state.negotiatedAttempt,
      'Ready transports the negotiated strict attempt, not a snapshot guess');
    assert.equal(env.app.watchRoom.room.ready, true);
    assert.equal(env.state.playbackInfoCalls, 1);
  } finally {
    await cleanup(env);
  }
});

test('I1 delayed engine start: Ready stays pending until the real engine confirms', async () => {
  const env = makeEnv({ player: { gateInstance: 2 } });
  try {
    // The first room boots normally; the second player instance withholds its
    // engine confirmation until the test releases it.
    await bootRoom(env);
    await env.app.watchRoom.leaveRoom();
    await settle(120);
    assert.equal(env.app.roomTransportLocked.value, false);

    env.app.watchRoom.openCreate(roomItem(), 'virt-src');
    const second = env.app.watchRoom.createRoom();
    await waitFor(() => env.context.window.location.hash === '#/play/virt-item');
    fireHashChange(env);
    const engineStarted = await waitFor(() => env.players.instances.length === 2
      && env.players.instances[1].loadCalls.length === 1);
    assert.ok(engineStarted, 'the second route generation reached the engine');
    await settle(40);
    assert.equal(env.state.readyCalls.length, 1, 'no second Ready while the engine has not confirmed');

    env.players.instances[1].loadResolve();
    const ready = await waitFor(() => env.state.readyCalls.length === 2);
    assert.ok(ready, 'Ready is submitted once the engine confirms load/pause');
    await second;
    await settle();
    assert.equal(env.state.readyCalls[1].body.attemptId, env.state.negotiatedAttempt);
    assert.equal(env.players.instances[1].pauseCalls, 1);
    assert.equal(env.app.watchRoom.room.ready, true);
  } finally {
    await cleanup(env);
  }
});

test('I1 zero start: the room asks for position 0 and performs no resume seek', async () => {
  const env = makeEnv();
  try {
    await bootRoom(env);
    const player = env.players.instances[0];
    assert.deepEqual(Array.from(player.seekCalls), [], 'a 0-position room start has no resume seek');
    assert.equal(env.app.watchRoom.room.positionTicks, 0);
    assert.equal(env.state.createCalls[0].positionTicks, 0);
    assert.equal(env.app.watchRoom.room.ready, true);
  } finally {
    await cleanup(env);
  }
});

test('I2 room lock: ordinary local controls cannot move the engine, host commands still can', async () => {
  const env = makeEnv();
  try {
    await bootRoom(env);
    const player = env.players.instances[0];
    assert.equal(env.app.roomTransportLocked.value, true, 'the active room locks the local transport');

    // Ordinary controls must not reach the local engine instance.
    env.app.wasmTogglePause();
    env.app.onWasmSeek('100');
    env.app.previewSeek(50);
    const rateResult = await env.app.selectPlaybackRate(2);
    const adjacentResult = await env.app.playAdjacent({ Id: 'virt-item', Name: 'Movie', Type: 'Movie' });
    assert.equal(rateResult, false, 'the ordinary rate control is rejected');
    assert.equal(adjacentResult, false, 'episode stepping is rejected');
    assert.equal(player.pauseCalls, 1, 'only the room startup pause touched the engine');
    assert.equal(player.playCalls, 0);
    assert.deepEqual(Array.from(player.seekCalls), []);
    assert.equal(env.context.window.location.hash, '#/play/virt-item', 'the source was not replaced');

    // The room command channel is the only way to move the authoritative room.
    await env.app.watchRoom.play();
    await waitFor(() => env.state.commandCalls.length === 1);
    assert.equal(env.state.commandCalls[0].action, 'play');
    assert.equal(typeof env.state.commandCalls[0].expectedRevision, 'number');

    // Leaving the room unlocks the ordinary controls again.
    await env.app.watchRoom.leaveRoom();
    await settle(120);
    assert.equal(env.app.roomTransportLocked.value, false, 'leaving the room restores the controls');
  } finally {
    await cleanup(env);
  }
});

test('I2 non-room playback stays unchanged and the controls work after leaving a room', async () => {
  const env = makeEnv();
  try {
    await bootRoom(env);
    await env.app.watchRoom.leaveRoom();
    await settle(120);
    assert.equal(env.app.roomTransportLocked.value, false);

    // Ordinary playback takes the same entry point with no room lock: the
    // engine plays, and play/pause + seeking act on the local instance again.
    env.app.playItem(roomItem());
    const navigated = await waitFor(() => env.context.window.location.hash === '#/play/virt-item');
    assert.ok(navigated);
    fireHashChange(env);
    const started = await waitFor(() => env.players.instances.length === 2 && env.players.instances[1].loadCalls.length === 1);
    assert.ok(started);
    await settle(120);
    const player = env.players.instances[1];
    assert.equal(player.playing, true, 'ordinary playback is not forced paused');
    env.app.wasmTogglePause();
    assert.equal(player.pauseCalls, 1, 'ordinary play/pause reaches the engine outside a room');
    assert.equal(await env.app.selectPlaybackRate(2), true, 'ordinary rate control reaches rateUI');
    assert.equal(player.playbackRate, 2);
  } finally {
    await cleanup(env);
  }
});
