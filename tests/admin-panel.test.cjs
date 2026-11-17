'use strict';
/* Admin panel refresh aborting.
 *
 * Page switches used to leave the previous page's refreshes running: a late
 * response overwrote whatever the new page had loaded, or emptied its lists
 * through the error path. Every refresh now carries an AbortController signal
 * that the page switch aborts.
 */
const test = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { makeStorage } = require('./web-ui-harness.cjs');

function adminHarness(options = {}) {
  const seen = [];
  // Session tests need the user-facing prompts, the scheduled resets (so the
  // test process is not kept alive by the "保存成功" badge) and the raw fetch
  // init (an internal api() option must never reach the network layer).
  const alerts = [];
  const timers = [];
  // A reply marked __deferred stays pending until the test settles it, which is how
  // a late 200 (the response of a request issued before the session ended) is
  // reproduced.
  const deferred = [];
  const reply = options.reply || (() => ({}));
  let appOptions;

  const context = {
    console, Math, JSON, Promise, URL, AbortController, DOMException,
    setTimeout: (fn, ms) => { const id = setTimeout(fn, ms); timers.push(id); return id; },
    clearTimeout, setInterval, clearInterval,
    localStorage: makeStorage({ eio_admin_token: 'admin-token' }),
    lucide: { createIcons() {} },
    alert(message) { alerts.push(String(message)); }, confirm() { return true; },
    navigator: {},
    document: { createElement: () => ({ click() {}, style: {} }) },
    fetch: (url, opts) => new Promise((resolve, reject) => {
      seen.push({ url: String(url), init: opts, signal: opts && opts.signal, method: opts && opts.method, body: opts && opts.body, headers: opts && opts.headers });
      const signal = opts && opts.signal;
      // Mirror the browser: an aborted signal rejects the request with an
      // AbortError, before or after it was issued.
      const onAbort = () => reject(new DOMException('The operation was aborted.', 'AbortError'));
      if (signal) {
        if (signal.aborted) { onAbort(); return; }
        signal.addEventListener('abort', onAbort);
      }
      const result = reply(String(url), opts);
      if (result && result.__networkError) { reject(new TypeError('Failed to fetch')); return; }
      if (result && result.__delay) return; // only an abort settles a delayed reply
      if (result && result.__deferred) {
        deferred.push({
          resolve: (payload = {}) => resolve({
            ok: true,
            status: 200,
            headers: { get: () => null },
            json: async () => payload,
            text: async () => JSON.stringify(payload),
          }),
        });
        return;
      }
      const status = result && result.__status ? result.__status : 200;
      const payload = result && Object.prototype.hasOwnProperty.call(result, '__body') ? result.__body : result;
      const bodyText = typeof payload === 'string' ? payload : JSON.stringify(payload);
      resolve({
        ok: status >= 200 && status < 300,
        status,
        headers: { get: () => null },
        json: async () => JSON.parse(bodyText),
        text: async () => bodyText,
        blob: async () => result && result.__blob,
      });
    }),
    Vue: {
      createApp: opts => ({ mount() { appOptions = opts; } }),
    },
  };
  context.window = context;
  vm.createContext(context);
  // admin.html loads the K4 activity module before admin.js; mirror that order so
  // the harness exercises the same globals the browser gets. T3 adds the theme
  // module to the same pre-app.js slot.
  vm.runInContext(fs.readFileSync(path.join(__dirname, '..', 'public', 'admin-activity.js'), 'utf8'), context);
  vm.runInContext(fs.readFileSync(path.join(__dirname, '..', 'public', 'admin-theme.js'), 'utf8'), context);
  vm.runInContext(fs.readFileSync(path.join(__dirname, '..', 'public', 'admin.js'), 'utf8'), context);

  // Instantiate the options-API component far enough for the refresh flow.
  const vm2 = Object.assign(Object.create(null), appOptions.data());
  for (const [name, fn] of Object.entries(appOptions.methods)) vm2[name] = fn.bind(vm2);
  // Computed properties are getters in Vue; expose them the same way so tests
  // can read the derived activity view directly.
  for (const [name, fn] of Object.entries(appOptions.computed || {})) {
    Object.defineProperty(vm2, name, { get: () => fn.call(vm2), enumerable: true, configurable: true });
  }
  vm2.$nextTick = fn => Promise.resolve().then(() => fn && fn());
  vm2.$refs = {};
  return { vm: vm2, options: appOptions, seen, alerts, timers, deferred, context };
}

test('page switch aborts the in-flight refresh', async () => {
  const h = adminHarness();
  const vm = h.vm;
  vm.currentPage = 'servers';
  vm.refresh();

  const upstreamCall = h.seen.find(c => c.url.includes('/admin/api/upstream'));
  assert.ok(upstreamCall, 'the servers refresh issued its upstream request');
  assert.ok(upstreamCall.signal, 'the refresh request carried an AbortController signal');

  // Switching pages must abort the in-flight refresh immediately.
  h.options.watch.currentPage.call(vm, 'users');
  assert.strictEqual(upstreamCall.signal.aborted, true, 'the in-flight refresh was not aborted on page switch');
  if (vm._refreshTimer) clearTimeout(vm._refreshTimer);
});

test('a second refresh aborts the previous one', async () => {
  const h = adminHarness();
  const vm = h.vm;
  vm.currentPage = 'dashboard';
  vm.refresh();
  const first = h.seen.find(c => c.url.includes('/admin/api/status'));
  assert.ok(first && first.signal, 'the first refresh carried a signal');

  vm.refresh();
  assert.strictEqual(first.signal.aborted, true, 'a new refresh must abort the previous one');
  if (vm._refreshTimer) clearTimeout(vm._refreshTimer);
});

test('an aborted refresh does not empty the page lists', async () => {
  const reply = url => {
    if (url.includes('/admin/api/upstream')) return { __delay: true };
    return {};
  };
  const h = adminHarness({ reply });
  const vm = h.vm;
  vm.upstreamList = [{ id: 'srv-1', name: 'A' }];
  vm.currentPage = 'servers';
  const pending = vm.refreshServers(vm.refreshSignal());
  // Leave the page before the upstream response arrives.
  vm.abortRefresh();
  await pending;
  assert.deepStrictEqual(vm.upstreamList, [{ id: 'srv-1', name: 'A' }], 'an aborted refresh emptied the server list');
});


for (const status of [404, 500]) {
  test(`api reports empty HTTP ${status} responses as errors with status`, async () => {
    const h = adminHarness({ reply: () => ({ __status: status, __body: '' }) });
    await assert.rejects(h.vm.api('/test'), error => {
      assert.strictEqual(error.status, status);
      assert.match(error.message, new RegExp(`HTTP ${status}`));
      return true;
    });
  });
}

test('api preserves a JSON error body and HTTP status', async () => {
  const h = adminHarness({ reply: () => ({ __status: 400, __body: { error: 'invalid setting' } }) });
  await assert.rejects(h.vm.api('/test'), error => {
    assert.strictEqual(error.status, 400);
    assert.strictEqual(error.message, 'invalid setting');
    return true;
  });
});

test('api reports status for JSON null error bodies', async () => {
  const h = adminHarness({ reply: () => ({ __status: 502, __body: null }) });
  await assert.rejects(h.vm.api('/test'), error => error.status === 502 && /HTTP 502/.test(error.message));
});

test('api accepts 204 but rejects an empty non-204 success response', async () => {
  const h = adminHarness({ reply: () => ({ __status: 204, __body: '' }) });
  assert.strictEqual((await h.vm.api('/test')).success, true);

  const empty = adminHarness({ reply: () => ({ __status: 200, __body: '' }) });
  await assert.rejects(empty.vm.api('/test'), error => error.status === 200 && /empty response/.test(error.message));
});

test('first settings load failure blocks saving and retry loads settings', async () => {
  let attempts = 0;
  const h = adminHarness({ reply: url => {
    if (!url.includes('/admin/api/settings')) return {};
    attempts++;
    return attempts === 1
      ? { __status: 500, __body: '' }
      : { serverName: 'Recovered', timeouts: { api: 30000 } };
  } });
  const vm = h.vm;
  await vm.refreshSettings();
  assert.strictEqual(vm.settingsLoadState, 'error');
  assert.strictEqual(vm.settingsLoadedOnce, false);
  await vm.saveSettings();
  assert.ok(!h.seen.some(call => call.method === 'PUT' && call.url.includes('/admin/api/settings')),
    'an initial load failure must not issue a settings save');

  await vm.refreshSettings();
  assert.strictEqual(vm.settingsLoadState, 'loaded');
  assert.strictEqual(vm.settingsError, '');
  assert.strictEqual(vm.settings.serverName, 'Recovered');
});

test('failed settings reload keeps the last successful data until retry succeeds', async () => {
  let attempts = 0;
  const h = adminHarness({ reply: url => {
    if (!url.includes('/admin/api/settings')) return {};
    attempts++;
    if (attempts === 1) return { serverName: 'Known', timeouts: { api: 25000 } };
    if (attempts === 2) return { __status: 500, __body: '' };
    return { serverName: 'Retried', timeouts: { api: 15000 } };
  } });
  const vm = h.vm;
  await vm.refreshSettings();
  await vm.refreshSettings();
  assert.strictEqual(vm.settingsLoadState, 'error');
  assert.strictEqual(vm.settings.serverName, 'Known');
  assert.strictEqual(vm.settings.timeouts.api, 25000);
  await vm.refreshSettings();
  assert.strictEqual(vm.settingsLoadState, 'loaded');
  assert.strictEqual(vm.settings.serverName, 'Retried');
});

test('stale settings responses cannot overwrite the latest request', async () => {
  const h = adminHarness();
  const vm = h.vm;
  const pending = [];
  vm.api = () => new Promise(resolve => pending.push(resolve));
  const oldRequest = vm.refreshSettings();
  const newRequest = vm.refreshSettings();
  assert.strictEqual(vm.settingsLoadState, 'loading');
  pending[1]({ serverName: 'newest', timeouts: { api: 20000 } });
  await newRequest;
  pending[0]({ serverName: 'stale', timeouts: { api: 10000 } });
  await oldRequest;
  assert.strictEqual(vm.settings.serverName, 'newest');
  assert.strictEqual(vm.settingsLoadState, 'loaded');
});

test('failed list refresh preserves known entries and reports the error', async () => {
  const h = adminHarness({ reply: url => {
    if (url.includes('/admin/api/upstream')) return { __status: 500, __body: '' };
    if (url.includes('/admin/api/proxies')) return [];
    if (url.includes('/admin/api/ua')) return { resident: [], servers: [] };
    return {};
  } });
  const vm = h.vm;
  vm.upstreamList = [{ id: 'known', name: 'Known server' }];
  await vm.refreshServers();
  assert.strictEqual(vm.upstreamList[0].id, 'known');
  assert.match(vm.listErrors.upstream, /HTTP 500/);
});
// --- Aggregation switch ---------------------------------------------------

test('aggregation switch sends an explicit desired state', async () => {
  const h = adminHarness({
    reply: url => url.includes('/aggregation') ? { success: true, id: 's1', aggregationEnabled: false } : {},
  });
  const vm = h.vm;
  vm.currentPage = 'logs'; // no post-toggle page refresh
  vm.stats = { upstream: [{ id: 's1', name: 'A', aggregationEnabled: true }] };
  vm.upstreamList = [{ id: 's1', name: 'A', aggregationEnabled: true }];
  await vm.setServerAggregation(vm.upstreamList[0]);
  const call = h.seen.find(c => c.url.includes('/aggregation'));
  assert.ok(call, 'a PATCH was issued');
  assert.strictEqual(call.method, 'PATCH');
  assert.deepStrictEqual(JSON.parse(call.body), { aggregationEnabled: false });
  assert.ok(!String(call.body).includes('password'));
  assert.strictEqual(vm.upstreamList[0].aggregationEnabled, false);
  assert.strictEqual(vm.aggregationPending['s1'], undefined);
});

test('aggregation switch sends true for a disabled row', async () => {
  const h = adminHarness({
    reply: url => url.includes('/aggregation') ? { success: true, id: 's2', aggregationEnabled: true } : {},
  });
  const vm = h.vm;
  vm.currentPage = 'logs';
  vm.stats = { upstream: [{ id: 's2', name: 'B', aggregationEnabled: false }] };
  vm.upstreamList = [{ id: 's2', name: 'B', aggregationEnabled: false }];
  await vm.setServerAggregation(vm.upstreamList[0]);
  const call = h.seen.find(c => c.url.includes('/aggregation'));
  assert.deepStrictEqual(JSON.parse(call.body), { aggregationEnabled: true });
  assert.strictEqual(vm.upstreamList[0].aggregationEnabled, true);
});

test('aggregation switch blocks duplicate clicks while pending', async () => {
  const h = adminHarness({ reply: url => url.includes('/aggregation') ? { __delay: true } : {} });
  const vm = h.vm;
  vm.currentPage = 'logs';
  vm.stats = { upstream: [] };
  vm.upstreamList = [{ id: 's1', name: 'A', aggregationEnabled: true }];
  const first = vm.setServerAggregation(vm.upstreamList[0]); // stays in flight
  await vm.setServerAggregation(vm.upstreamList[0]); // blocked by pending guard
  const patches = h.seen.filter(c => c.url.includes('/aggregation'));
  assert.strictEqual(patches.length, 1, 'the duplicate click issued no request');
  assert.strictEqual(vm.aggregationPending['s1'], true, 'pending stays set while in flight');
  void first;
});

test('aggregation failure preserves the row state', async () => {
  const h = adminHarness({
    reply: url => url.includes('/aggregation') ? { __status: 500, __body: { error: 'nope' } } : {},
  });
  const vm = h.vm;
  vm.currentPage = 'logs';
  vm.stats = { upstream: [{ id: 's1', name: 'A', aggregationEnabled: true }] };
  vm.upstreamList = [{ id: 's1', name: 'A', aggregationEnabled: true }];
  await vm.setServerAggregation(vm.upstreamList[0]);
  assert.strictEqual(vm.upstreamList[0].aggregationEnabled, true, 'row state unchanged after failure');
  assert.strictEqual(vm.aggregationPending['s1'], undefined, 'pending cleared after failure');
});

test('server edit does not submit aggregation state', async () => {
  const h = adminHarness();
  const vm = h.vm;
  vm.editID = 's1';
  vm.editIndex = 0;
  vm.uaResident = [];
  vm.serverForm = {
    name: 'A', url: 'http://x', streamingUrlsText: '', spoofClient: 'passthrough',
    uaProfileId: '', aggregationEnabled: true,
  };
  await vm.saveServer();
  const put = h.seen.find(c => c.method === 'PUT' && c.url.includes('/admin/api/upstream'));
  assert.ok(put, 'the edit issued a PUT');
  assert.ok(!('aggregationEnabled' in JSON.parse(put.body)), 'edit payload must not carry aggregationEnabled');
});

test('aggregation success aborts stale refreshes', async () => {
  const h = adminHarness({
    reply: url => url.includes('/aggregation') ? { success: true, aggregationEnabled: false } : { __delay: true },
  });
  const vm = h.vm;
  vm.currentPage = 'logs';
  vm.stats = { upstream: [{ id: 's1', name: 'A', aggregationEnabled: true }] };
  vm.upstreamList = [{ id: 's1', name: 'A', aggregationEnabled: true }];
  const signal = vm.refreshSignal();
  const pending = vm.refreshServers(signal); // upstream GET stays in flight
  const upstreamCall = h.seen.find(c => c.url.includes('/admin/api/upstream') && !c.url.includes('/aggregation'));
  assert.ok(upstreamCall && upstreamCall.signal && !upstreamCall.signal.aborted);
  await vm.setServerAggregation({ id: 's1', name: 'A', aggregationEnabled: true });
  assert.strictEqual(upstreamCall.signal.aborted, true, 'the stale refresh was aborted');
  await pending.catch(() => {});
  if (vm._refreshTimer) clearTimeout(vm._refreshTimer);
});

// --- UA management --------------------------------------------------------

test('ua save blocks duplicate submits while pending', async () => {
  const h = adminHarness({ reply: url => url.includes('/admin/api/ua/resident') ? { __delay: true } : {} });
  const vm = h.vm;
  vm.uaSaveDialog = { rename: false, recentId: 'r1', name: 'N' };
  const first = vm.saveRecentUA(); // stays in flight
  await vm.saveRecentUA(); // blocked by pending guard
  const posts = h.seen.filter(c => c.method === 'POST' && c.url.includes('/admin/api/ua/resident'));
  assert.strictEqual(posts.length, 1, 'duplicate submit issued no request');
  assert.strictEqual(vm.uaPending.save, true);
  void first;
});

test('ua save failure keeps the dialog and selection', async () => {
  const h = adminHarness({ reply: url => url.includes('/admin/api/ua/resident') ? { __status: 500, __body: { error: 'nope' } } : {} });
  const vm = h.vm;
  vm.uaSaveDialog = { rename: false, recentId: 'r1', name: 'My UA' };
  await vm.saveRecentUA();
  assert.ok(vm.uaSaveDialog, 'the dialog survived the failure');
  assert.strictEqual(vm.uaSaveDialog.name, 'My UA', 'the user selection survived');
  assert.strictEqual(vm.uaPending.save, false, 'pending cleared after failure');
});

test('ua assignments build explicit increments with premises', async () => {
  const h = adminHarness({ reply: () => ({ success: true }) });
  const vm = h.vm;
  vm.uaServers = [
    { id: 's1', name: 'A', spoofClient: 'passthrough', uaProfileId: '' },
    { id: 's2', name: 'B', spoofClient: 'resident', uaProfileId: 'p1' },
  ];
  vm.uaAssignmentDialog = { id: 'p1', name: 'P', revision: 3, rows: [
    { id: 's1', name: 'A', currentSpoof: 'passthrough', currentProfile: '', bound: false, checked: true },
    { id: 's2', name: 'B', currentSpoof: 'resident', currentProfile: 'p1', bound: true, checked: false },
  ] };
  await vm.saveUAAssignments();
  const post = h.seen.find(c => c.method === 'POST' && c.url.includes('/assignments'));
  assert.ok(post, 'the assignment POST was issued');
  const body = JSON.parse(post.body);
  assert.deepStrictEqual(body.assignServerIds, ['s1']);
  assert.deepStrictEqual(body.releaseServerIds, ['s2']);
  assert.strictEqual(body.expectedProfileRevision, 3);
  assert.deepStrictEqual(body.expectedBindings, [
    { serverId: 's1', spoofClient: 'passthrough', uaProfileId: '' },
    { serverId: 's2', spoofClient: 'resident', uaProfileId: 'p1' },
  ]);
  vm.stopUAReconnectPoll();
});

test('ua delete guard blocks a second click while pending', async () => {
  const h = adminHarness({ reply: url => url.includes('/admin/api/ua/resident/') && !url.includes('/replace') && !url.includes('/assignments') ? { __delay: true } : {} });
  const vm = h.vm;
  const first = vm.deleteResidentUA({ id: 'p1', name: 'P', revision: 2 });
  await vm.deleteResidentUA({ id: 'p1', name: 'P', revision: 2 });
  const deletes = h.seen.filter(c => c.method === 'DELETE');
  assert.strictEqual(deletes.length, 1, 'the duplicate delete issued no request');
  void first;
});

test('ua reconnect poll starts and stops', async () => {
  const h = adminHarness({ reply: () => ({}) });
  const vm = h.vm;
  vm.isLoggedIn = true;
  vm.startUAReconnectPoll();
  assert.ok(vm._uaPollTimer, 'the poll timer was created');
  vm.stopUAReconnectPoll();
  assert.strictEqual(vm._uaPollTimer, null);
});

test('aggregation success refreshes the servers page', async () => {
  const h = adminHarness({ reply: url => url.includes('/aggregation')
    ? { success: true, aggregationEnabled: false }
    : (url.includes('/admin/api/upstream') ? [{ id: 's1', name: 'A', aggregationEnabled: false }] : {}) });
  const vm = h.vm;
  vm.currentPage = 'servers';
  vm.stats = { upstream: [{ id: 's1', name: 'A', aggregationEnabled: true }] };
  vm.upstreamList = [{ id: 's1', name: 'A', aggregationEnabled: true }];
  await vm.setServerAggregation(vm.upstreamList[0]);
  assert.strictEqual(vm.upstreamList[0].aggregationEnabled, false);
  assert.ok(h.seen.some(c => c.url.includes('/admin/api/upstream') && !c.url.includes('/aggregation')),
    'the servers page re-fetched the upstream list');
  if (vm._refreshTimer) clearTimeout(vm._refreshTimer);
});

test('editing and saving an existing server preserves separate streaming URLs', async () => {
  const h = adminHarness();
  const vm = h.vm;
  const urls = ['https://stream-a.example', 'https://stream-b.example'];
  vm.editServer({ id: 'srv', streamingUrls: urls, spoofClient: 'passthrough' });
  await vm.saveServer();
  const save = h.seen.find(c => c.url.includes('/admin/api/upstream') && c.method === 'PUT');
  assert.ok(save, 'saving an existing server issued a PUT');
  const body = JSON.parse(save.body);
  assert.deepStrictEqual(Array.from(body.streamingUrls), urls,
    'opening and saving an existing server must preserve its separate streaming URLs');
  if (vm._refreshTimer) clearTimeout(vm._refreshTimer);
});

// --- Upstream viewing activity (K4) ---------------------------------------

function activityDTO(overrides = {}) {
  return Object.assign({
    serverNow: '2025-01-01T00:00:00Z', available: true, state: 'normal',
    enabled: true, intervalUnit: 'days', intervalValue: 30, minWatchSeconds: 60,
    revision: 7, lastActivityAt: '2024-12-30T10:00:00Z', lastQualifiedAt: '2024-12-30T09:00:00Z',
    manualReferenceAt: null, referenceAt: '2024-12-30T09:00:00Z', referenceSource: 'observed',
    dueAt: '2025-01-29T09:00:00Z', remainingRatio: 0.94,
  }, overrides);
}

test('servers page filters/sorts a derived view without touching upstreamList', () => {
  const h = adminHarness();
  const vm = h.vm;
  vm.upstreamList = [
    { id: 'a', name: 'A', activity: activityDTO({ state: 'normal' }) },
    { id: 'b', name: 'B', activity: activityDTO({ state: 'overdue', dueAt: '2024-12-01T00:00:00Z' }) },
    { id: 'c', name: 'C', activity: activityDTO({ state: 'warning' }) },
  ];
  const original = vm.upstreamList.map(row => row.id);

  vm.activitySort = 'risk';
  // activityRows comes from the VM realm module; Array.from re-homes it before
  // the strict deep compare.
  assert.deepStrictEqual(Array.from(vm.activityRows.map(row => row.server.id)), ['b', 'c', 'a']);
  assert.strictEqual(vm.activityReorderEnabled, false);

  vm.activityFilter = 'attention';
  assert.deepStrictEqual(Array.from(vm.activityRows.map(row => row.server.id)), ['b', 'c']);
  assert.deepStrictEqual(Array.from(vm.activityRows.map(row => row.index)), [1, 2],
    'reorder/edit keep using original indexes, not the derived row position');

  vm.activityFilter = 'all';
  vm.activitySort = 'default';
  assert.deepStrictEqual(Array.from(vm.activityRows.map(row => row.server.id)), original);
  assert.strictEqual(vm.activityReorderEnabled, true);
  assert.deepStrictEqual(vm.upstreamList.map(row => row.id), original,
    'the source list order must never change for a display-only filter/sort');
});

test('activity dialog opens from the list and saves with the server revision', async () => {
  const h = adminHarness({ reply: (url, opts) => {
    if (url.includes('/activity')) {
      return opts && opts.method === 'PUT' ? activityDTO({ revision: 8, intervalValue: 45 }) : activityDTO();
    }
    return {};
  } });
  const vm = h.vm;
  vm.currentPage = 'servers';
  vm.openActivity({ id: 's1', name: 'A' });
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.strictEqual(vm.activityDialog.serverId, 's1');
  assert.strictEqual(vm.activityDialog.loaded, true);
  assert.match(vm.activityDialog.notice || '', /^$/);
  assert.strictEqual(vm.activityCanSave, true);

  vm.activityDialog.form.intervalValue = 45;
  await vm.saveActivitySettings();
  const put = h.seen.find(call => call.method === 'PUT' && call.url.includes('/activity'));
  assert.ok(put, 'the dialog issued the activity PUT');
  const body = JSON.parse(put.body);
  assert.strictEqual(body.expectedRevision, 7);
  assert.strictEqual(body.intervalValue, 45);
  assert.strictEqual(vm.activityDialog.form.expectedRevision, 8);
  assert.strictEqual(vm.activityDialog.savedNotice, '保活设置已保存');
  assert.ok(h.seen.some(call => call.url.includes('/admin/api/upstream') && !call.url.includes('/activity')),
    'a successful save refreshes the server list');
  vm.closeActivity();
});

test('activity dialog falls back to the row index when a server has no id yet', async () => {
  const h = adminHarness({ reply: () => activityDTO() });
  const vm = h.vm;
  vm.openActivity({ index: 2, name: 'Unpersisted' });
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.strictEqual(vm.activityDialog.serverId, 2);
  assert.ok(h.seen.some(call => call.url.includes('/admin/api/upstream/2/activity')));
  vm.closeActivity();
});

test('closing the activity dialog aborts its request and keeps it closed', async () => {
  const h = adminHarness({ reply: () => ({ __delay: true }) });
  const vm = h.vm;
  vm.currentPage = 'servers';
  vm.openActivity({ id: 's1', name: 'A' });
  // The GET is issued from a promise microtask; flush once so the recorded call
  // carries the AbortController signal that closing must abort.
  await new Promise(resolve => setTimeout(resolve, 0));
  const call = h.seen.find(entry => entry.url.includes('/activity'));
  assert.ok(call && call.signal, 'the GET carried an AbortController signal');
  vm.closeActivity();
  assert.strictEqual(call.signal.aborted, true);
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.strictEqual(vm.activityDialog.open, false);
  assert.strictEqual(vm.activityDialog.dto, null);
});

test('leaving the servers page or logging out closes the activity dialog', async () => {
  const h = adminHarness({ reply: () => activityDTO() });
  const vm = h.vm;
  vm.currentPage = 'servers';
  vm.isLoggedIn = true;
  vm.openActivity({ id: 's1', name: 'A' });
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.strictEqual(vm.activityDialog.open, true);

  h.options.watch.currentPage.call(vm, 'dashboard');
  assert.strictEqual(vm.activityDialog.open, false, 'leaving the servers page must close the dialog');
  if (vm._refreshTimer) clearTimeout(vm._refreshTimer);

  vm.currentPage = 'servers';
  vm.openActivity({ id: 's1', name: 'A' });
  await new Promise(resolve => setTimeout(resolve, 0));
  vm.logout();
  assert.strictEqual(vm.isLoggedIn, false);
  assert.strictEqual(vm.activityDialog.open, false);
  assert.strictEqual(vm.activityDialog.dto, null, 'logout must not leave activity data for the next session');
});

test('a 401 on the activity request logs out and drops the dialog data', async () => {
  const h = adminHarness({ reply: () => ({ __status: 401, __body: { error: 'unauthorized' } }) });
  const vm = h.vm;
  vm.currentPage = 'servers';
  vm.isLoggedIn = true;
  vm.openActivity({ id: 's1', name: 'A' });
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.strictEqual(vm.isLoggedIn, false);
  assert.strictEqual(vm.activityDialog.open, false);
  assert.strictEqual(vm.activityDialog.dto, null);
});

// --- Theme management wiring (T3) -----------------------------------------

function themePanelCatalog(overrides = {}) {
  return Object.assign({
    available: true,
    themes: [
      { id: 'builtin', name: '内置主题', builtin: true, enabled: true, available: true, revision: 0, variants: ['light', 'dark'] },
      {
        id: 'aurora', name: 'Aurora', author: 'Studio', description: '', version: '1.0.0',
        hash: 'h1', variants: ['light', 'dark'], builtin: false, enabled: true, available: true,
        revision: 6, packageBytes: 2048, currentHash: 'h1', previousHash: '',
        cssUrl: '/web/themes/h1/theme.css', previewUrl: '', backgroundUrl: '',
        previewLightUrl: '/web/themes/h1/preview.html?mode=light',
        previewDarkUrl: '/web/themes/h1/preview.html?mode=dark',
      },
    ],
    site: { available: true, themeId: 'builtin', revision: 2 },
    quota: { maxThemes: 20, usedThemes: 1, maxBytes: 1024, usedBytes: 2048 },
    health: { available: true, recovered: 0, missing: 0, orphanDirs: 0, orphanBytes: 0, problems: [] },
  }, overrides);
}

test('the themes page is in the navigation and the module state is wired', () => {
  const h = adminHarness();
  assert.ok(h.vm.pages.some(page => page.id === 'themes'), 'the themes page is missing from the nav');
  assert.ok(h.vm.themeAdmin, 'admin.js did not create the theme state from EIOAdminTheme');
  assert.strictEqual(h.vm.themeAdmin.site.themeId, 'builtin');
  assert.strictEqual(h.vm.themeCanInstall, false, 'an unloaded catalog cannot offer an install');
});

test('admin api merges ZIP headers but never lets a caller override the admin token', async () => {
  const h = adminHarness({ reply: () => ({ success: true }) });
  const file = { size: 16, name: 'a.zip' };
  await h.vm.api('/admin/api/themes/aurora/package', {
    method: 'PUT',
    headers: { 'Content-Type': 'application/zip', 'If-Match': '7', 'X-Emby-Token': 'attacker' },
    body: file,
  });
  const call = h.seen[0];
  assert.strictEqual(call.method, 'PUT');
  assert.strictEqual(call.body, file);
  assert.strictEqual(call.headers['Content-Type'], 'application/zip', 'the ZIP content type was dropped');
  assert.strictEqual(call.headers['If-Match'], '7', 'the CAS premise was dropped');
  assert.strictEqual(call.headers['X-Emby-Token'], 'admin-token', 'opts must not override the stored admin token');
});

test('a 401 on a theme request logs out and clears the previous admin theme state', async () => {
  const h = adminHarness({ reply: () => ({ __status: 401, __body: { message: '需要登录' } }) });
  const vm = h.vm;
  vm.isLoggedIn = true;
  vm.themeAdmin.themes = [{ id: 'aurora', name: 'Aurora' }];
  vm.themeAdmin.loaded = true;
  await assert.rejects(vm.api('/admin/api/themes'), error => error.status === 401);
  assert.strictEqual(vm.isLoggedIn, false, 'a 401 must log the admin out');
  assert.strictEqual(vm.themeAdmin.themes.length, 0, 'login state must not leak the previous admin theme list');
  assert.strictEqual(vm.themeAdmin.loaded, false);
});

// --- Delayed 401 session isolation (T3 hardening) -------------------------
// The theme module guards its own state with generations, but api() sits one
// layer below it: a request issued with the previous token can settle after a
// new login and must not log the new session out.

function deferredAdminFetch(h) {
  const calls = [];
  h.context.fetch = (url, opts) => new Promise((resolve, reject) => {
    const entry = { url: String(url), opts, headers: (opts && opts.headers) || {}, resolve };
    const signal = opts && opts.signal;
    // Mirror the browser: aborting a still-pending request rejects it.
    if (signal) signal.addEventListener('abort', () => reject(new DOMException('The operation was aborted.', 'AbortError')));
    calls.push(entry);
  });
  return calls;
}

function unauthorizedResponse(body = { error: 'unauthorized' }) {
  return {
    ok: false, status: 401, headers: { get: () => null },
    json: async () => body, text: async () => JSON.stringify(body),
  };
}

test('a delayed 401 from a previous token must not log the new session out', async () => {
  const h = adminHarness();
  const calls = deferredAdminFetch(h);
  const storage = h.context.localStorage;
  const vm = h.vm;
  vm.isLoggedIn = true;
  vm.themeAdmin.themes = [{ id: 'aurora', name: 'Aurora' }];
  vm.themeAdmin.loaded = true;

  // The old session's request leaves with the old token...
  const stale = vm.api('/admin/api/themes');
  assert.strictEqual(calls.length, 1);
  assert.strictEqual(calls[0].headers['X-Emby-Token'], 'admin-token');

  // ...then the admin logs in again while it is still in flight.
  storage.setItem('eio_admin_token', 'fresh-token');
  calls[0].resolve(unauthorizedResponse());

  // The 401 still reaches the caller, it just must not end the new session.
  await assert.rejects(stale, error => error.status === 401 && error.message === 'unauthorized');
  assert.strictEqual(storage.getItem('eio_admin_token'), 'fresh-token', 'the stale 401 cleared the new token');
  assert.strictEqual(vm.isLoggedIn, true, 'the stale 401 logged the new session out');
  assert.strictEqual(vm.themeAdmin.themes.length, 1, 'the stale 401 dropped the new session state');
});

test('a 401 for a request whose signal was aborted must not log out', async () => {
  const h = adminHarness();
  const calls = deferredAdminFetch(h);
  const storage = h.context.localStorage;
  const vm = h.vm;
  vm.isLoggedIn = true;
  const controller = new AbortController();
  const pending = vm.api('/admin/api/themes', { signal: controller.signal });
  assert.strictEqual(calls.length, 1);

  // The response was already on the wire when the caller cancelled: fetch
  // still settles, but api() must treat it as a leftover.
  calls[0].resolve(unauthorizedResponse());
  controller.abort();

  await assert.rejects(pending, error => error.status === 401);
  assert.strictEqual(storage.getItem('eio_admin_token'), 'admin-token', 'an aborted 401 cleared the token');
  assert.strictEqual(vm.isLoggedIn, true, 'an aborted request must not end the session');
});

test('a 401 on the current token still ends the session and clears theme and activity state', async () => {
  const h = adminHarness({ reply: () => ({ __status: 401, __body: { error: 'unauthorized' } }) });
  const vm = h.vm;
  const storage = h.context.localStorage;
  vm.isLoggedIn = true;
  vm.themeAdmin.themes = [{ id: 'aurora', name: 'Aurora' }];
  vm.themeAdmin.loaded = true;
  vm.themeAdmin.dialog = { kind: 'install' };
  vm.activityDialog.open = true;
  vm.activityDialog.loaded = true;
  vm.activityDialog.dto = { serverName: 'A' };

  await assert.rejects(vm.api('/admin/api/themes'), error => error.status === 401 && error.message === 'unauthorized');
  assert.strictEqual(storage.getItem('eio_admin_token'), null, 'the rejected token must be cleared');
  assert.strictEqual(vm.isLoggedIn, false, 'a current 401 must still log the admin out');
  assert.strictEqual(vm.themeAdmin.themes.length, 0, 'the previous admin theme list must not leak');
  assert.strictEqual(vm.themeAdmin.loaded, false);
  assert.strictEqual(vm.themeAdmin.dialog, null);
  assert.strictEqual(vm.activityDialog.open, false);
  assert.strictEqual(vm.activityDialog.dto, null);
});

// --- Session termination: revoke on logout, forced re-login ----------------
// The admin token never expires by itself: only POST /admin/api/logout (or a
// password change, which revokes every token) makes it unusable. Logout must
// therefore call that endpoint, while an already-rejected token (401) and a
// password change must only drop the local session and return to the login view.

test('logout revokes the stored token exactly once and leaves the panel immediately', async () => {
  const h = adminHarness({ reply: () => ({ success: true }) });
  const vm = h.vm;
  vm.isLoggedIn = true;
  vm.themeAdmin.themes = [{ id: 'aurora', name: 'Aurora' }];
  vm.themeAdmin.loaded = true;

  const pending = vm.logout();
  // The login view must not wait on the network round-trip.
  assert.strictEqual(vm.isLoggedIn, false, 'logout did not return to the login view');
  assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), null, 'the local token survived logout');
  await pending;

  const revokes = h.seen.filter(call => call.url === '/admin/api/logout');
  assert.strictEqual(revokes.length, 1, 'logout must revoke the token exactly once');
  assert.strictEqual(revokes[0].method, 'POST');
  assert.strictEqual(revokes[0].headers['X-Emby-Token'], 'admin-token',
    'the revoke request must carry the session token');
  assert.ok(!('skipAuthLogout' in (revokes[0].init || {})),
    'the internal skipAuthLogout option leaked into the fetch init');
  assert.deepStrictEqual(h.alerts, [], 'an explicit logout must not raise a prompt');
  assert.strictEqual(vm.themeAdmin.themes.length, 0, 'the previous admin theme list must not survive logout');
});

test('a failed revoke still logs out and reports nothing', async () => {
  const h = adminHarness({ reply: () => ({ __status: 500, __body: { error: 'boom' } }) });
  const vm = h.vm;
  vm.isLoggedIn = true;

  await vm.logout();

  assert.strictEqual(vm.isLoggedIn, false, 'a failed revoke must not keep the panel logged in');
  assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), null);
  assert.strictEqual(h.seen.filter(call => call.url === '/admin/api/logout').length, 1);
  assert.deepStrictEqual(h.alerts, [], 'a failed revoke is not a user-facing error');
});

test('a network error on the revoke still logs out', async () => {
  const h = adminHarness({ reply: () => ({ __networkError: true }) });
  const vm = h.vm;
  vm.isLoggedIn = true;

  await assert.doesNotReject(vm.logout(), 'an offline revoke must not break the logout flow');
  assert.strictEqual(vm.isLoggedIn, false, 'an offline logout must still leave the panel');
  assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), null);
  assert.deepStrictEqual(h.alerts, []);
});

test('a 401 from the revoke request must not re-enter logout', async () => {
  const h = adminHarness({ reply: () => ({ __status: 401, __body: { error: 'unauthorized' } }) });
  const vm = h.vm;
  vm.isLoggedIn = true;

  await vm.logout();
  await new Promise(resolve => setTimeout(resolve, 0));

  assert.strictEqual(h.seen.filter(call => call.url === '/admin/api/logout').length, 1,
    'the revoke 401 re-entered the logout path (recursion)');
  assert.deepStrictEqual(h.alerts, [], 'the revoke 401 must not be reported as an expired session');
  assert.strictEqual(vm.isLoggedIn, false);
  assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), null);
});

test('a 401 on a normal request force-logs-out without calling the revoke API', async () => {
  const h = adminHarness({ reply: () => ({ __status: 401, __body: { error: 'unauthorized' } }) });
  const vm = h.vm;
  vm.isLoggedIn = true;

  await assert.rejects(vm.api('/admin/api/themes'), error => error.status === 401);

  assert.strictEqual(vm.isLoggedIn, false, 'a 401 must return to the login view');
  assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), null);
  assert.deepStrictEqual(h.alerts, ['登录已过期，请重新登录']);
  assert.strictEqual(h.seen.filter(call => call.url === '/admin/api/logout').length, 0,
    'an already rejected token must not be sent to the revoke endpoint');
});

test('concurrent 401s raise the expiry prompt once', async () => {
  const h = adminHarness({ reply: () => ({ __status: 401, __body: { error: 'unauthorized' } }) });
  const vm = h.vm;
  vm.isLoggedIn = true;

  const settled = await Promise.allSettled([
    vm.api('/admin/api/status'),
    vm.api('/admin/api/upstream'),
    vm.api('/admin/api/logs'),
  ]);

  assert.ok(settled.every(result => result.status === 'rejected' && result.reason.status === 401),
    'every 401 must still reach its caller');
  assert.deepStrictEqual(h.alerts, ['登录已过期，请重新登录'], 'the expiry prompt must not repeat per request');
});

test('changing the admin password forces a new login instead of a save badge', async () => {
  const h = adminHarness({ reply: url => url.includes('/admin/api/settings') ? { success: true } : {} });
  const vm = h.vm;
  vm.settingsLoadedOnce = true;
  vm.settingsLoadState = 'loaded';
  vm.isLoggedIn = true;
  vm.settings.adminPassword = 'newpassword123';
  vm.settings.currentPassword = 'currentpass';

  await vm.saveSettings();

  assert.ok(h.seen.some(call => call.method === 'PUT' && call.url === '/admin/api/settings'),
    'the save was never issued');
  assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), null,
    'a password change revokes every token, so the local one must go too');
  assert.strictEqual(vm.isLoggedIn, false, 'a password change must return to the login view');
  assert.strictEqual(vm.saveSuccess, false, 'the save badge must not appear for an already dead session');
  assert.deepStrictEqual(h.alerts, ['密码已修改，请使用新密码重新登录']);
  assert.strictEqual(vm.settings.adminPassword, '', 'the new password must not linger in the form');
  assert.strictEqual(h.seen.filter(call => call.url === '/admin/api/logout').length, 0,
    'the server already revoked every token: no second revoke round-trip');
});

test('saving settings without a new password keeps the session and shows the badge', async () => {
  const h = adminHarness({ reply: url => url.includes('/admin/api/settings') ? { success: true } : {} });
  const vm = h.vm;
  vm.settingsLoadedOnce = true;
  vm.settingsLoadState = 'loaded';
  vm.isLoggedIn = true;
  vm.settings.serverName = 'Renamed';

  try {
    await vm.saveSettings();

    assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), 'admin-token',
      'a plain save must keep the session token');
    assert.strictEqual(vm.isLoggedIn, true);
    assert.strictEqual(vm.saveSuccess, true, 'a plain save still reports success');
    assert.deepStrictEqual(h.alerts, []);
  } finally {
    // The badge schedules a 3 s reset; drop it so the runner is not kept alive.
    for (const id of h.timers) clearTimeout(id);
  }
});

const rejectedPasswordChange = { 403: '当前密码不正确', 400: '密码长度必须介于 8 和 128 之间' };
for (const status of [403, 400]) {
  test(`a rejected password change (HTTP ${status}) keeps the session and reports the save error`, async () => {
    const h = adminHarness({ reply: url => url.includes('/admin/api/settings')
      ? { __status: status, __body: { error: rejectedPasswordChange[status] } } : {} });
    const vm = h.vm;
    vm.settingsLoadedOnce = true;
    vm.settingsLoadState = 'loaded';
    vm.isLoggedIn = true;
    vm.settings.adminPassword = 'newpassword123';
    vm.settings.currentPassword = 'wrong';

    await vm.saveSettings();

    assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), 'admin-token',
      'a rejected save must not end the session');
    assert.strictEqual(vm.isLoggedIn, true);
    assert.deepStrictEqual(h.alerts, ['保存失败：' + rejectedPasswordChange[status]]);
    assert.strictEqual(h.seen.filter(call => call.url === '/admin/api/logout').length, 0);
  });
}

test('leaving the themes page aborts its refresh and closes dialog/preview', async () => {
  const h = adminHarness({ reply: () => ({ __delay: true }) });
  const vm = h.vm;
  vm.currentPage = 'themes';
  const pending = vm.themeRefresh();
  await new Promise(resolve => setTimeout(resolve, 0));
  const call = h.seen.find(entry => entry.url === '/admin/api/themes');
  assert.ok(call && call.signal, 'the theme refresh carried an AbortController signal');

  vm.themeOpenUpload();
  vm.themeAdmin.preview = { themeId: 'aurora', name: 'Aurora', mode: 'light', lightUrl: '/web/themes/h1/preview.html?mode=light', darkUrl: '' };
  h.options.watch.currentPage.call(vm, 'dashboard');
  assert.strictEqual(call.signal.aborted, true, 'leaving the page must abort the in-flight theme refresh');
  assert.strictEqual(vm.themeAdmin.dialog, null);
  assert.strictEqual(vm.themeAdmin.preview, null);
  if (vm._refreshTimer) clearTimeout(vm._refreshTimer);
  await pending;
});

test('theme upload delegates through admin.js with the ZIP body and headers', async () => {
  const uploaded = Object.assign(themePanelCatalog().themes[1], { revision: 7 });
  const h = adminHarness({ reply: (url, opts) => {
    if (url === '/admin/api/themes' && opts && opts.method === 'POST') return uploaded;
    if (url === '/admin/api/themes') return themePanelCatalog({ themes: [themePanelCatalog().themes[0], uploaded], quota: { maxThemes: 20, usedThemes: 1, maxBytes: 1024, usedBytes: 4096 } });
    return {};
  } });
  const vm = h.vm;
  vm.currentPage = 'themes';
  await vm.themeRefresh();
  assert.strictEqual(vm.themeAdmin.themes.length, 2);
  assert.strictEqual(vm.themeCanInstall, true);

  vm.themeOpenUpload();
  const file = { size: 64, name: 'aurora.zip' };
  vm.themeSelectFile({ target: { files: [file] } });
  assert.strictEqual(vm.themeDialogReady, true, 'a valid ZIP must enable the install button');
  await vm.themeSubmit();

  const post = h.seen.find(entry => entry.url === '/admin/api/themes' && entry.method === 'POST');
  assert.ok(post, 'the install did not reach the admin API');
  assert.strictEqual(post.headers['Content-Type'], 'application/zip');
  assert.strictEqual(post.headers['X-Emby-Token'], 'admin-token');
  assert.strictEqual(post.headers['If-Match'], undefined);
  assert.strictEqual(post.body, file);
  assert.strictEqual(vm.themeAdmin.dialog, null);
  assert.ok(vm.themeAdmin.themes.some(theme => theme.id === 'aurora' && theme.revision === 7));
});

test('theme update sends the row revision as If-Match through the panel API', async () => {
  const updated = Object.assign(themePanelCatalog().themes[1], { revision: 7 });
  let catalogServed = false;
  const h = adminHarness({ reply: (url, opts) => {
    if (url.includes('/package') && opts && opts.method === 'PUT') {
      catalogServed = true;
      return updated;
    }
    if (url === '/admin/api/themes') {
      return catalogServed
        ? themePanelCatalog({ themes: [themePanelCatalog().themes[0], updated] })
        : themePanelCatalog();
    }
    return {};
  } });
  const vm = h.vm;
  vm.currentPage = 'themes';
  await vm.themeRefresh();
  const row = vm.themeAdmin.themes.find(theme => theme.id === 'aurora');
  assert.ok(row);
  assert.strictEqual(vm.themeOpenUpdate(row), true);
  vm.themeSelectFile({ target: { files: [{ size: 64, name: 'aurora.zip' }] } });
  await vm.themeSubmit();

  const put = h.seen.find(entry => entry.method === 'PUT' && entry.url === '/admin/api/themes/aurora/package');
  assert.ok(put, 'the update did not reach the package endpoint');
  assert.strictEqual(put.headers['If-Match'], '6');
  assert.strictEqual(put.headers['Content-Type'], 'application/zip');
  assert.strictEqual(vm.themeAdmin.dialog, null);
  assert.strictEqual(vm.themeAdmin.themes.find(theme => theme.id === 'aurora').revision, 7);
});
// --- 管理面板审查修复（P2-A-1/A-3/A-4/A-6/A-7/A-8） -------------------------

test('every refresh button passes an argument list instead of the MouseEvent', () => {
  const html = fs.readFileSync(path.join(__dirname, '..', 'public', 'admin.html'), 'utf8');
  // @click="refreshX" 不带括号时，Vue 会把 MouseEvent 作为第一个实参传进
  // async refreshX(signal)，api() 再把它当 AbortSignal 交给 fetch → TypeError。
  const bare = [...html.matchAll(/@click="(refresh[A-Za-z]*)"/g)].map(match => match[1]);
  assert.deepStrictEqual(bare, [], 'a bare @click="refreshX" hands the MouseEvent to fetch as the AbortSignal');
  const calls = [...html.matchAll(/@click="(refresh[A-Za-z]*)\(\)"/g)].map(match => match[1]);
  assert.ok(calls.length >= 8, 'the refresh/retry buttons must call their handler with an empty argument list');
  for (const name of ['refreshLogs', 'refreshServers', 'refreshProxies', 'refreshUsers', 'refreshSettings']) {
    assert.ok(calls.includes(name), name + '() is missing from the template');
  }
});

test('a failed admin home load shows an error state instead of an empty server list', async () => {
  const h = adminHarness({
    reply: url => url.includes('/admin/api/home-libraries') ? { __status: 500, __body: { error: 'boom' } } : {},
  });
  const vm = h.vm;
  vm.upstreamList = [{ id: 's1', name: 'A' }];

  await vm.openAdminHome();

  assert.strictEqual(vm.adminHomeOpen, true);
  assert.strictEqual(vm.libraryGroupsLoading, false);
  assert.strictEqual(vm.adminLibraryGroups.length, 0);
  assert.strictEqual(vm.adminHomeError, 'boom', 'the failure must be an explicit error state, not an empty list');
  assert.deepStrictEqual(h.alerts, ['加载上游库失败：boom']);

  // 空列表可能只是加载失败：此时保存会用空 payload 抹掉已存的隐藏项，必须拦住。
  await vm.saveAdminHome();
  assert.strictEqual(h.seen.filter(call => call.method === 'PUT').length, 0, 'a failed load must not be saved as an empty config');
  assert.deepStrictEqual(h.alerts, ['加载上游库失败：boom', '上游库列表加载失败，请重试后再保存']);
});

test('logging out drops the previous administrator data, not just the token', async () => {
  const h = adminHarness({ reply: () => ({ success: true }) });
  const vm = h.vm;
  const fresh = h.options.data();
  vm.isLoggedIn = true;
  vm.upstreamList = [{ id: 's1', name: 'A' }];
  vm.proxyList = [{ id: 'p1', name: 'P' }];
  vm.userList = [{ id: 'u1', username: 'alice' }];
  vm.logs = [{ level: 'INFO', message: 'secret' }];
  vm.stats = { upstreamCount: 3, upstreamOnline: 2, idMappings: { mappingCount: 9, persistent: false }, upstream: [{ id: 's1' }] };
  vm.clientInfo = { userAgent: 'Emby/4.8 Android', deviceName: 'Pixel 9' };
  vm.listErrors = { upstream: '加载失败', proxies: '', users: '', logs: '' };

  await vm.logout();

  // 换人登录时不能先渲染上一位管理员的数据（含管理员 UA / 设备名）。
  assert.deepStrictEqual(vm.upstreamList, fresh.upstreamList);
  assert.deepStrictEqual(vm.proxyList, fresh.proxyList);
  assert.deepStrictEqual(vm.userList, fresh.userList);
  assert.deepStrictEqual(vm.logs, fresh.logs);
  assert.deepStrictEqual(vm.stats, fresh.stats);
  assert.strictEqual(vm.clientInfo, null);
  assert.deepStrictEqual(vm.listErrors, fresh.listErrors);
  assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), null);
});

// --- Session epoch: a response that lands after the session ended ----------
// clearSession() bumps the session epoch and aborts the refresh controller, so
// a response from the previous administrator cannot write stats/lists/settings
// or raise the "保存成功" badge, no matter whether it is a success or a failure.

// A response that already reached the network layer can still settle after the
// caller aborted: aborting the request must not be the only guard that drops it.
function lateAdminFetch(h) {
  const calls = [];
  h.context.fetch = (url, opts) => new Promise(resolve => {
    calls.push({ url: String(url), opts, resolve, method: opts && opts.method, headers: (opts && opts.headers) || {} });
  });
  return calls;
}

function okResponse(body) {
  return {
    ok: true, status: 200, headers: { get: () => null },
    json: async () => body, text: async () => JSON.stringify(body),
  };
}

test('a delayed dashboard success cannot refill stats after a forced logout', async () => {
  const h = adminHarness();
  const vm = h.vm;
  const calls = lateAdminFetch(h);
  const fresh = h.options.data();
  vm.isLoggedIn = true;
  vm.stats = { upstreamCount: 7, upstreamOnline: 3, idMappings: { mappingCount: 2, persistent: false }, upstream: [{ id: 'old' }] };

  const signal = vm.refreshSignal();
  const pending = vm.refreshDashboard(signal);
  assert.strictEqual(calls.length, 1);
  assert.ok(calls[0].url.includes('/admin/api/status'), 'the dashboard refresh issued its status request');

  vm.forceLogout();
  assert.strictEqual(signal.aborted, true, 'clearSession must abort the in-flight refresh');
  assert.strictEqual(vm.stats.upstreamCount, 0, 'logout must reset the previous account stats');

  calls[0].resolve(okResponse({ marker: 'old-account-stats', upstreamCount: 99, upstream: [] }));
  await pending;

  assert.deepStrictEqual(vm.stats, fresh.stats, 'a late 200 response refilled the previous account stats');
  assert.strictEqual(vm.stats.marker, undefined);
  assert.strictEqual(vm.clientInfo, null, 'the late response went on to refetch client info');
});

test('a delayed settings success cannot refill the form after a forced logout', async () => {
  const h = adminHarness();
  const vm = h.vm;
  const calls = lateAdminFetch(h);
  const fresh = h.options.data();
  vm.isLoggedIn = true;
  vm.settingsLoadedOnce = true;
  vm.settingsLoadState = 'loaded';
  vm.settings.serverName = 'Old';
  vm.settings.adminPassword = 'newpassword123';
  vm.settings.currentPassword = 'previous-secret';

  const pending = vm.refreshSettings(vm.refreshSignal());
  assert.strictEqual(calls.length, 1);
  vm.forceLogout();
  calls[0].resolve(okResponse({ serverName: 'old-account', adminUsername: 'admin', timeouts: { api: 1234 } }));
  await pending;

  assert.deepStrictEqual(vm.settings, fresh.settings, 'a late settings response refilled the previous account form');
  assert.notStrictEqual(vm.settingsLoadState, 'loaded', 'the late response must not mark the form loaded');
  assert.strictEqual(vm.settingsLoadedOnce, false);
  assert.strictEqual(vm.adminUsernameOriginal, '');
});

test('a settings save that lands after logout must not report success or write the form', async () => {
  const h = adminHarness();
  const vm = h.vm;
  const calls = lateAdminFetch(h);
  vm.isLoggedIn = true;
  vm.settingsLoadedOnce = true;
  vm.settingsLoadState = 'loaded';
  vm.settings.serverName = 'Renamed';
  vm.adminUsernameOriginal = 'admin';

  const pending = vm.saveSettings();
  assert.strictEqual(calls.length, 1);
  assert.strictEqual(calls[0].method, 'PUT', 'the save issued its PUT');

  vm.forceLogout();
  calls[0].resolve(okResponse({ success: true }));
  await pending;

  assert.strictEqual(vm.saveSuccess, false, 'the save badge must not appear after the session ended');
  assert.deepStrictEqual(h.alerts, [], 'a save that lands after logout must stay silent');
  assert.strictEqual(vm.adminUsernameOriginal, '', 'a late save must not rewrite the saved username');
  assert.strictEqual(vm.settings.serverName, '');
  assert.deepStrictEqual(h.timers, [], 'no badge reset timer may be scheduled for a closed session');
});

test('logging out clears every password it kept in memory', async () => {
  const h = adminHarness({ reply: () => ({ success: true }) });
  const vm = h.vm;
  const fresh = h.options.data();
  vm.isLoggedIn = true;
  vm.settings.adminPassword = 'newpassword123';
  vm.settings.currentPassword = 'previous-secret';
  vm.loginForm.pass = 'typed-at-login';
  vm.loginForm.user = 'admin';
  vm.userForm.password = 'user-secret';
  vm.serverForm = { name: 'S', password: 'srv-secret', apiKey: 'srv-key' };
  vm.showModal = true;
  // Local UI preferences are not account data and must survive the logout.
  vm.currentPage = 'logs'; vm.logLevelFilter = 'WARN'; vm.logSearch = 'needle'; vm.activityFilter = 'active';

  await vm.logout();

  assert.strictEqual(vm.settings.adminPassword, '', 'the new admin password stayed in the form');
  assert.strictEqual(vm.settings.currentPassword, '', 'the current password stayed in the form');
  assert.strictEqual(vm.loginForm.pass, '', 'the login form kept the typed password');
  assert.strictEqual(vm.loginForm.user, 'admin', 'the login username is a convenience prefill, not a credential');
  assert.strictEqual(vm.userForm.password, '', 'the user editor kept a password');
  assert.deepStrictEqual(vm.serverForm, fresh.serverForm);
  assert.strictEqual(vm.showModal, false);
  assert.ok(vm.sessionEpoch > fresh.sessionEpoch, 'clearSession must advance the session epoch');
  assert.strictEqual(vm.currentPage, 'logs', 'the current page is a local UI preference');
  assert.strictEqual(vm.logLevelFilter, 'WARN', 'the log filter is a local UI preference');
  assert.strictEqual(vm.logSearch, 'needle');
  assert.strictEqual(vm.activityFilter, 'active');
});

test('a normal refresh and save still write after the epoch guard', async () => {
  const h = adminHarness({ reply: (url, opts) => {
    if (url.includes('/admin/api/status')) return { upstreamCount: 4, upstreamOnline: 3, idMappings: { mappingCount: 5, persistent: true }, upstream: [] };
    if (url.includes('/admin/api/settings')) {
      return opts && opts.method === 'PUT' ? { success: true } : { serverName: 'Live', adminUsername: 'admin', timeouts: { api: 20000 } };
    }
    return {};
  } });
  const vm = h.vm;
  vm.isLoggedIn = true;

  await vm.refreshDashboard(vm.refreshSignal());
  assert.strictEqual(vm.stats.upstreamCount, 4, 'a normal refresh must still write stats');

  await vm.refreshSettings(vm.refreshSignal());
  assert.strictEqual(vm.settingsLoadState, 'loaded');
  assert.strictEqual(vm.settings.serverName, 'Live');
  vm.settings.serverName = 'Renamed';
  await vm.saveSettings();
  assert.strictEqual(vm.saveSuccess, true, 'a normal save must still report success');
  assert.strictEqual(vm.settings.serverName, 'Renamed');
  assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), 'admin-token', 'a plain save keeps the session');
  for (const id of h.timers) clearTimeout(id);
});

test('a delayed failure cannot write error state into a closed session', async () => {
  const h = adminHarness();
  const vm = h.vm;
  const calls = lateAdminFetch(h);
  vm.isLoggedIn = true;
  vm.settingsLoadedOnce = true;
  vm.settingsLoadState = 'loaded';

  const settingsPending = vm.refreshSettings(vm.refreshSignal());
  const serversPending = vm.refreshServers(vm.refreshSignal());
  assert.strictEqual(calls.length, 2, 'both refreshes issued their request');
  vm.forceLogout();

  const failed = {
    ok: false, status: 500, headers: { get: () => null },
    json: async () => ({ error: 'boom' }), text: async () => JSON.stringify({ error: 'boom' }),
  };
  calls[0].resolve(failed);
  calls[1].resolve(failed);
  await Promise.all([settingsPending, serversPending]);

  assert.notStrictEqual(vm.settingsLoadState, 'error', 'a late failure marked the closed settings form as errored');
  assert.strictEqual(vm.settingsError, '');
  assert.strictEqual(vm.listErrors.upstream, '', 'a late failure wrote an error banner into the closed session');
  assert.strictEqual(vm.upstreamList.length, 0);
});

test('a refresh issued in the new session after logout still writes', async () => {
  const h = adminHarness({ reply: () => ({ upstreamCount: 6, upstreamOnline: 2, idMappings: { mappingCount: 1, persistent: true }, upstream: [] }) });
  const vm = h.vm;
  vm.isLoggedIn = true;
  vm.forceLogout();
  // The next administrator logs in: the guard compares against the new epoch,
  // so a request issued after the switch must not be dropped as stale.
  h.context.localStorage.setItem('eio_admin_token', 'next-admin-token');
  await vm.refreshDashboard(vm.refreshSignal());
  assert.strictEqual(vm.stats.upstreamCount, 6, 'the new session refresh was dropped as stale');
});

test('a 401 while downloading logs ends the session instead of a bare download error', async () => {
  const h = adminHarness({ reply: () => ({ __status: 401, __body: { error: 'unauthorized' } }) });
  const vm = h.vm;
  vm.isLoggedIn = true;

  await vm.downloadLogs();

  assert.deepStrictEqual(h.alerts, ['登录已过期，请重新登录'], 'the 401 must end the session, not just report a download failure');
  assert.strictEqual(vm.isLoggedIn, false);
  assert.strictEqual(h.context.localStorage.getItem('eio_admin_token'), null);
  const downloads = h.seen.filter(call => call.url === '/admin/api/logs/download');
  assert.strictEqual(downloads.length, 1);
  assert.strictEqual(downloads[0].headers['X-Emby-Token'], 'admin-token', 'the download must still carry the token');
});

test('a failed log download reports the server error instead of a bare message', async () => {
  const h = adminHarness({ reply: () => ({ __status: 500, __body: { error: 'boom' } }) });
  await h.vm.downloadLogs();
  assert.deepStrictEqual(h.alerts, ['下载日志失败：boom']);
});

test('downloadLogs goes through api() and defers the object URL release', async () => {
  const h = adminHarness({ reply: () => ({ __blob: { size: 3 } }) });
  const revoked = [];
  h.context.URL = { createObjectURL: () => 'blob:log', revokeObjectURL: url => revoked.push(url) };

  try {
    await h.vm.downloadLogs();

    assert.deepStrictEqual(h.alerts, []);
    assert.strictEqual(h.seen.length, 1);
    assert.strictEqual(h.seen[0].url, '/admin/api/logs/download');
    assert.strictEqual(h.seen[0].headers['X-Emby-Token'], 'admin-token');
    assert.ok(!('raw' in h.seen[0].init), 'the internal raw option leaked into the fetch init');
    assert.deepStrictEqual(revoked, [], 'revoking right after click() can cancel the download');
    assert.strictEqual(h.timers.length, 1, 'the object URL must be released after the download starts');
  } finally {
    for (const id of h.timers) clearTimeout(id);
  }
});

test('a cleared timeout field is omitted so the rest of the settings still save', async () => {
  const h = adminHarness({ reply: url => url.includes('/admin/api/settings') ? { success: true } : {} });
  const vm = h.vm;
  vm.settingsLoadedOnce = true;
  vm.settingsLoadState = 'loaded';
  vm.isLoggedIn = true;
  vm.settings.serverName = 'Renamed';
  vm.settings.timeouts = {
    api: '', global: 20000, login: NaN, healthCheck: 10000, healthInterval: 60000,
    searchGracePeriod: 3000, metadataGracePeriod: 3000, latestGracePeriod: 0,
  };

  try {
    await vm.saveSettings();

    const put = h.seen.find(call => call.method === 'PUT' && call.url === '/admin/api/settings');
    assert.ok(put, 'the save was never issued');
    const body = JSON.parse(put.body);
    assert.strictEqual(body.serverName, 'Renamed', 'the unrelated edit must survive');
    assert.strictEqual('api' in body.timeouts, false, 'an empty timeout box must not be sent as ""');
    assert.strictEqual('login' in body.timeouts, false, 'a NaN timeout must not be sent as null');
    assert.strictEqual(body.timeouts.global, 20000, 'the untouched timeouts must still be sent');
    assert.strictEqual(vm.saveSuccess, true);
    assert.deepStrictEqual(h.alerts, []);
  } finally {
    for (const id of h.timers) clearTimeout(id);
  }
});

test('editing a user with a blank username aborts instead of reporting success', async () => {
  const h = adminHarness({ reply: () => ({ success: true }) });
  const vm = h.vm;
  vm.editUserId = 'user-1';
  vm.userForm = { username: '   ', password: '', enabled: true, allowedServers: [], maxParentalRating: 0, blockUnratedItems: false };
  vm.userLibraryGroups = [];
  vm.showUserModal = true;

  await vm.saveUser();

  assert.deepStrictEqual(h.alerts, ['用户名不能为空']);
  assert.strictEqual(h.seen.length, 0, 'a blank username must not reach the server');
  assert.strictEqual(vm.showUserModal, true, 'the dialog must stay open so the name can be fixed');
});
// The startup self-check has no signal of its own: a 200 that arrives after the
// session ended used to set isLoggedIn back to true and re-render the panel for a
// user who had already logged out.
test('a late status response cannot re-open a logged-out panel', async () => {
  const h = adminHarness({ reply: () => ({ __deferred: true }) });
  const vm = h.vm;
  vm.isLoggedIn = true;

  const pending = vm.checkAuth();
  await Promise.resolve();
  // The operator logs out while the startup status request is still in flight.
  vm.logout();
  assert.strictEqual(vm.isLoggedIn, false, 'logout must end the session immediately');
  assert.strictEqual(h.deferred.length >= 1, true, 'the status request was never issued');

  h.deferred[0].resolve({ username: 'admin' });
  await pending;

  assert.strictEqual(vm.isLoggedIn, false, 'a late 200 must not restore the session');
  // A cross-realm array never deep-equals [], so compare the length.
  assert.strictEqual(vm.upstreamList.length, 0, 'a late 200 must not repopulate the panel');
});
