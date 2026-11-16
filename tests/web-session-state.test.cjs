'use strict';
/* Session/route state recovery for the /web player (review P2: W-1..W-4).
 *
 * These drive the production scripts through the shared harness (same load
 * order as web.html) and assert observable page state instead of source text:
 *  - W-1: a login must not depend on a hashchange event, and a transient
 *    startup failure must not leave the post-login fragment in the address
 *    bar (which would make the next login a silent no-op);
 *  - W-2: a subtitle switch still in flight cannot leave the player menu busy
 *    after the playback generation changed;
 *  - W-3: a 401 while browsing ends the session once and still rejects to the
 *    caller, while a non-401 failure stays on the page;
 *  - W-4: #/play without an item id (or without a token) renders the existing
 *    player error card instead of an empty stage.
 */
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { harness, makeStorage, delay } = require('./web-ui-harness.cjs');
const { playbackInfo: strictPlaybackInfo, isSessionEvent } = require('./web-playback-fixture.cjs');

const USER = { Id: 'user', Name: 'user', Policy: { IsAdministrator: false } };

const episode = id => ({ Id: id, Name: id, Type: 'Episode', SeriesId: 's1' });

function mediaSource() {
  return {
    Id: 'ms1',
    Container: 'mp4',
    DirectStreamUrl: '/Videos/e1/stream.mp4?Static=true&MediaSourceId=ms1',
    MediaStreams: [
      { Type: 'Audio', Index: 1, DisplayTitle: 'AAC' },
      { Type: 'Subtitle', Index: 2, DisplayTitle: '中文' },
    ],
  };
}

// One table covering every endpoint these tests touch; overrides key off the
// exact pathname so a single reply can model a 401 only for one request.
function makeReply(overrides = {}) {
  return (url, opts) => {
    const pathname = url.pathname;
    if (overrides[pathname]) return overrides[pathname](url, opts);
    if (pathname === '/Users/AuthenticateByName') return { AccessToken: 'fresh-token', User: USER };
    if (pathname === '/Users/user') return USER;
    if (pathname.endsWith('/PlaybackInfo')) return strictPlaybackInfo([mediaSource()], 'sess');
    if (isSessionEvent(pathname)) return {};
    const detail = pathname.match(/\/Items\/([^/]+)$/);
    if (detail) return episode(decodeURIComponent(detail[1]));
    return { Items: [] };
  };
}

// Minimal strict-protocol engine stub: load() reports a playing state so the
// session reaches the control layer, and selectSubtitle() is supplied by the
// test that needs it.
function makePlayerClass(selectSubtitle) {
  const instances = [];
  class FakePlayer {
    constructor() {
      this.sessionId = 'ps-' + (instances.length + 1);
      this.positionTicks = 0;
      this.duration = 1800;
      this.playing = true;
      this.subtitleIndex = -1;
      this.volume = 1;
      instances.push(this);
    }

    async load(url, source) {
      this.mediaSource = source;
      this.playing = true;
      this.onState?.({ playing: true, loading: false, time: 0, duration: this.duration, mode: 'mse' });
    }

    async seek(seconds) { this.positionTicks = Math.round(seconds * 10000000); }
    async pause() { this.playing = false; }
    async play() { this.playing = true; }
    setVolume(value) { this.volume = value; }
    destroy() { return Promise.resolve(); }
    selectSubtitle(index) { return selectSubtitle ? selectSubtitle(index, this) : true; }
    selectAudio() { return true; }
  }
  return { FakePlayer, instances };
}

function toastMessages(app) {
  const items = app.toasts && app.toasts.items;
  const list = items && 'value' in items ? items.value : items;
  return Array.from(list || []).map(item => (typeof item === 'string' ? item : item.message));
}

async function runMounted(h) {
  assert.ok(h.mountedHooks.length >= 1, 'onMounted hook was not registered');
  await h.mountedHooks[0]();
}

/* ------------------------------------------------------------ W-1 ---- */

test('W-1 a login from an address bar that already reads #/home still enters the app', async () => {
  const h = harness({ storage: makeStorage({}), reply: makeReply() });
  // Reloading the home page leaves the fragment at #/home; the startup check
  // failed with a 502, so the login form is shown while the fragment stays.
  h.context.location.hash = '#/home';
  h.app.page.value = 'login';
  h.app.loginForm.value = { user: 'user', pass: 'pw' };

  await h.app.doLogin();
  await delay(10);

  assert.equal(h.storage.getItem('eio_token'), 'fresh-token', 'the login stored the new token');
  assert.equal(h.app.page.value, 'app', 'the login page was left without a hashchange event');
  assert.equal(h.app.navPage.value, 'home', 'the home page state was applied explicitly');
  assert.equal(h.context.location.hash, '#/home', 'the fragment matches the applied page');
  assert.ok(h.calls.some(url => url.pathname === '/Users/user/Views'), 'the home page actually loaded its data');
});

test('W-1 a transient startup failure lets the next login change the fragment', async () => {
  let startup = 'transient';
  const h = harness({
    reply: (url, opts) => {
      if (url.pathname === '/Users/user' && startup === 'transient') {
        return { __status: 502, __body: 'bad gateway' };
      }
      return makeReply()(url, opts);
    },
  });
  h.context.location.hash = '#/home';

  await runMounted(h);
  assert.equal(h.app.page.value, 'login', 'a transient failure keeps the login form');
  assert.equal(h.storage.getItem('eio_token'), 'token', 'the token survives a transient failure');
  assert.notEqual(h.context.location.hash, '#/home',
    'the startup failure must not leave the post-login fragment in place');

  startup = 'ok';
  h.app.loginForm.value = { user: 'user', pass: 'pw' };
  await h.app.doLogin();
  await delay(10);

  assert.equal(h.app.page.value, 'app', 'the retried login is not blocked by a same-fragment no-op');
  assert.equal(h.app.navPage.value, 'home');
  assert.equal(h.context.location.hash, '#/home');
});

/* ------------------------------------------------------------ W-2 ---- */

test('W-2 an in-flight subtitle switch cannot keep the player menu busy after a restart', async () => {
  let releaseFirst = null;
  let selections = 0;
  const player = makePlayerClass(() => {
    selections += 1;
    // The first selection never settles before the playback generation
    // changes, exactly like a slow engine call during a stop/replay.
    if (selections === 1) return new Promise(resolve => { releaseFirst = resolve; });
    return true;
  });
  const h = harness({
    reply: makeReply(),
    beforeApp: context => { context.EIOPlayer = player.FakePlayer; },
  });
  h.app.page.value = 'app';
  h.context.location.hash = '#/play/e1';
  await h.app.playItem(episode('e1'));
  assert.equal(h.app.playerUI.status.value, 'playing');

  const inFlight = h.app.selectSubtitle(2);
  await delay(0);
  assert.equal(h.app.subtitleBusy.value, true, 'the switch is in flight');

  // A restart of the same item is the same teardown path as a version/audio
  // switch or a retry: stopPlayer() bumps the playback generation.
  await h.app.playItem(episode('e1'));
  assert.equal(h.app.playerUI.status.value, 'playing', 'the restart started a new playback');
  assert.equal(h.app.subtitleBusy.value, false, 'the stopped generation released the subtitle menu');
  assert.equal(h.app.trackBusy.value, false, 'the stopped generation released the track menus');

  releaseFirst(true);
  await inFlight;
  assert.equal(h.app.subtitleBusy.value, false, 'a late completion must not revive the busy flag');

  // The new playback must not inherit the previous generation's disabled UI.
  await h.app.selectSubtitle(2);
  assert.equal(h.app.wasmSubTrack.value, 2, 'the subtitle menu is usable again');
  assert.equal(h.app.subtitleBusy.value, false);
});

/* ------------------------------------------------------------ W-3 ---- */

test('W-3 a 401 while browsing returns to the login form and still fails the caller', async () => {
  const h = harness({
    reply: makeReply({
      '/Users/user/FavoriteItems/e1': () => ({
        __status: 401, __body: '{"message":"Authentication required"}',
      }),
    }),
  });
  h.app.page.value = 'app';
  h.app.navPage.value = 'item';
  h.context.location.hash = '#/item/e1';

  await h.app.toggleFavorite({ Id: 'e1', UserData: { IsFavorite: false } });

  assert.equal(h.app.page.value, 'login', 'a rejected token returns to the login form');
  assert.equal(h.storage.getItem('eio_token'), null, 'the rejected token is cleared');
  assert.equal(h.storage.getItem('eio_user_id'), null, 'the user id is cleared');
  assert.ok(h.app.loginError.value.includes('登录'), 'the login form states why it reappeared');
  assert.notEqual(h.context.location.hash, '#/home',
    'the fragment is not left on the post-login target');
  assert.ok(toastMessages(h.app).some(message => message.includes('401')),
    'the request error still reached its caller');

  // The login form is immediately usable again: the expiry reset the fragment,
  // so this login is a real transition and cannot deadlock (W-1/W-3).
  h.app.loginForm.value = { user: 'user', pass: 'pw' };
  await h.app.doLogin();
  await delay(10);
  assert.equal(h.app.page.value, 'app', 'the session can be re-established');
  assert.equal(h.app.navPage.value, 'home');
  assert.equal(h.storage.getItem('eio_token'), 'fresh-token');
});

test('W-3 a 401 for a token that is no longer current cannot end the newer session', async () => {
  const h = harness({
    reply: makeReply({
      '/Users/user/FavoriteItems/e1': () => ({ __status: 401, __body: '{"message":"stale"}' }),
    }),
  });
  h.app.page.value = 'app';
  h.app.navPage.value = 'item';

  const pending = h.app.toggleFavorite({ Id: 'e1', UserData: { IsFavorite: false } });
  // The account changed while that request was in flight, so the 401 belongs
  // to the previous token and must not log the new one out.
  h.storage.setItem('eio_token', 'new-token');
  await pending;

  assert.equal(h.app.page.value, 'app', 'a stale 401 must not end the newer session');
  assert.equal(h.storage.getItem('eio_token'), 'new-token', 'the current token survives');
  assert.equal(h.app.loginError.value, '');
  assert.ok(toastMessages(h.app).some(message => message.includes('401')),
    'the stale error still reached its caller');
});

test('W-3 a non-401 failure stays on the page and is reported by the caller', async () => {
  const h = harness({
    reply: makeReply({
      '/Users/user/Items/Resume': () => ({ __status: 500, __body: 'upstream boom' }),
    }),
  });
  h.app.page.value = 'app';
  h.app.navPage.value = 'resume';

  await h.app.loadCollection('resume');

  assert.equal(h.app.page.value, 'app', 'only a 401 ends the session');
  assert.equal(h.storage.getItem('eio_token'), 'token', 'a 500 must not clear a valid token');
  assert.equal(h.app.loginError.value, '', 'no login prompt for a non-401 failure');
  assert.ok(h.app.collectionError.value.includes('500'),
    'the caller still renders the failure: ' + h.app.collectionError.value);
});

/* ------------------------------------------------------------ W-4 ---- */

test('W-4 #/play without an item id renders the player error card', async () => {
  const player = makePlayerClass();
  const h = harness({
    reply: makeReply(),
    beforeApp: context => { context.EIOPlayer = player.FakePlayer; },
  });
  // The real route entry: mount on a reloaded player URL that lost its id.
  h.context.location.hash = '#/play';
  await runMounted(h);
  await delay(10);

  assert.equal(h.app.navPage.value, 'player', 'the player route stays the current page');
  assert.equal(h.app.playerUI.status.value, 'error', 'the empty player page shows the error card');
  const error = h.app.playerUI.error.value;
  assert.ok(error && typeof error.message === 'string' && error.message.length > 0,
    'the error card carries a visible message');
  assert.match(error.message, /ID/, 'the message explains the missing item id');
  assert.equal(player.instances.length, 0, 'no engine was created for a route without an item');
});

test('W-4 a player route without a token renders the error card instead of a blank stage', async () => {
  const player = makePlayerClass();
  const h = harness({
    storage: makeStorage({}),
    reply: makeReply(),
    beforeApp: context => { context.EIOPlayer = player.FakePlayer; },
  });
  h.app.page.value = 'app';
  h.app.navPage.value = 'player';
  h.context.location.hash = '#/play/e1';

  // Playing again on the player page with the token already gone (revoked in
  // another tab) must not silently leave the stage blank.
  await h.app.playItem(episode('e1'));
  await delay(10);

  assert.equal(h.app.playerUI.status.value, 'error', 'a missing token is an explicit player error');
  const error = h.app.playerUI.error.value;
  assert.ok(error && typeof error.message === 'string' && error.message.length > 0);
  assert.match(error.message, /登录/, 'the message explains the missing login');
  assert.equal(player.instances.length, 0);
});
