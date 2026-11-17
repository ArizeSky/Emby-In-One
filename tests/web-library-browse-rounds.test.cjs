'use strict';
/* C-5 — frozen browse rounds on the Web client.
 *
 * The Go side freezes one browse round per listing: every list response may
 * carry EioBrowseId / EioBrowseExpiresAt, later pages send the id back as
 * EioBrowseId, and a page whose round is gone is answered with HTTP 409 and a
 * body {kind, message, retryable:false, restartRequired:true} whose kind is one
 * of catalog-browse-expired/-changed/-mismatch/-required. The client must never
 * silently continue such a page on a fresh list.
 *
 * These tests drive only the browser modules in a VM with a fake api/query (no
 * network, no upstream): library-query.js (params), library-state.js (library
 * page), data.js (collection paging) and, once, the shared app.js harness to
 * prove the parsed error body reaches the browse classification.
 */
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const { harness } = require('./web-ui-harness.cjs');

const WEB = path.join(__dirname, '..', 'public', 'web');
const NOTICE = '列表已更新，请刷新后继续';
const KINDS = ['catalog-browse-expired', 'catalog-browse-changed',
  'catalog-browse-mismatch', 'catalog-browse-required'];
const flush = () => new Promise(resolve => setTimeout(resolve, 0));
const ids = list => Array.from(list, x => x.Id);

async function until(predicate, label) {
  for (let i = 0; i < 50; i++) {
    if (predicate()) return;
    await flush();
  }
  throw new Error('timed out waiting for ' + (label || 'condition'));
}

// The server-side 409 shape, as app.js api() throws it (status + parsed body).
function browseError(kind) {
  const error = new Error('409: ' + kind);
  error.status = 409;
  error.payload = { kind, message: 'round ' + kind, retryable: false, restartRequired: true };
  return error;
}

function createRuntime(reply, options = {}) {
  const calls = [];
  const attached = [];
  const context = {
    URL, AbortController, DOMException, console, Math, JSON, Promise, Set, Map, Date,
    setTimeout, clearTimeout,
    location: { origin: 'http://localhost' },
    Vue: {
      ref: value => ({ value }),
      computed: fn => ({ get value() { return fn(); } }),
      nextTick: fn => Promise.resolve().then(() => fn && fn()),
    },
  };
  context.window = context;
  vm.createContext(context);
  vm.runInContext(fs.readFileSync(path.join(WEB, 'data.js'), 'utf8'), context);
  vm.runInContext(fs.readFileSync(path.join(WEB, 'library-query.js'), 'utf8'), context);
  vm.runInContext(fs.readFileSync(path.join(WEB, 'library-state.js'), 'utf8'), context);
  const libraries = { value: options.libraries || [
    { Id: 'lib-a', Name: 'Library A', CollectionType: 'movies' },
    { Id: 'lib-b', Name: 'Library B', CollectionType: 'tvshows' },
  ] };
  const api = options.api || (async (url, opts) => {
    if (opts && opts.signal && opts.signal.aborted) throw new DOMException('aborted', 'AbortError');
    const parsed = new URL(url, 'http://localhost');
    calls.push(parsed);
    return reply(parsed, opts, calls.length);
  });
  const lib = context.EIOLibrary.create({
    api,
    query: context.EIOData.query,
    nextTick: fn => Promise.resolve().then(() => fn && fn()),
    formatError: e => (e && e.message) || String(e),
    getUserId: () => 'user',
    isActive: options.isActive || (() => true),
    libraries,
    view: {
      disconnect() {},
      setSentinel() {},
      attachObserver(cb) { attached.push(cb); },
    },
    refreshIcons() {},
  });
  const itemRequests = () => calls.filter(url => url.pathname.endsWith('/Items'));
  return { context, data: context.EIOData, query: context.EIOLibraryQuery,
    lib, calls, attached, libraries, itemRequests };
}

// A page api whose answers are released by the test; it honours AbortController.
function deferredApi() {
  const pending = [];
  const api = (url, opts) => {
    const entry = { url: new URL(url, 'http://localhost') };
    entry.promise = new Promise((resolve, reject) => { entry.resolve = resolve; entry.reject = reject; });
    if (opts && opts.signal) {
      opts.signal.addEventListener('abort', () => entry.reject(new DOMException('aborted', 'AbortError')));
    }
    pending.push(entry);
    return entry.promise;
  };
  const itemRequests = () => pending.filter(entry => entry.url.pathname.endsWith('/Items'));
  return { api, pending, itemRequests };
}

/* ================= library-query.js ================= */

test('pageParams adds EioBrowseId only when a browse id is given', () => {
  const { query } = createRuntime(() => ({ Items: [] }));
  const legacy = (extra = {}) => JSON.stringify({
    ParentId: 'lib-a',
    Limit: 50,
    SortBy: 'DateCreated',
    SortOrder: 'Descending',
    Genres: '',
    Fields: query.FIELDS,
    Recursive: true,
    IncludeItemTypes: 'Movie',
    StartIndex: 50,
    ...extra,
  });
  // Byte-identical: same keys in the same order when no round id is passed.
  assert.equal(JSON.stringify(query.pageParams({
    id: 'lib-a', type: 'movies', limit: 50, startIndex: 50,
  })), legacy());
  assert.equal(JSON.stringify(query.pageParams({
    id: 'lib-a', type: 'movies', limit: 50, startIndex: 50, browseId: '',
  })), legacy(), 'an empty id is absent, not an empty parameter');

  const frozen = query.pageParams({ id: 'lib-a', type: 'movies', limit: 50, startIndex: 50, browseId: 'round-1' });
  assert.equal(JSON.stringify(frozen), legacy({ EioBrowseId: 'round-1' }));
  assert.equal(query.pageParams({ id: 'lib-a', type: 'movies', browseId: 'round-1' }).ParentId, 'lib-a');
});

/* ================= library-state.js ================= */

test('the first page captures the round and the next page replays it', async () => {
  const runtime = createRuntime(url => {
    if (url.pathname === '/Genres') return { Items: [] };
    if (url.searchParams.get('StartIndex') === '0') {
      return { Items: [{ Id: 'a' }], TotalRecordCount: 2, EioBrowseId: 'round-1', EioBrowseExpiresAt: '2026-11-18T12:05:00Z' };
    }
    return { Items: [{ Id: 'b' }], TotalRecordCount: 2, EioBrowseId: 'round-1' };
  });
  await runtime.lib.load('lib-a');
  assert.equal(runtime.lib.browseId.value, 'round-1');
  assert.equal(runtime.lib.browseExpiresAt.value, '2026-11-18T12:05:00Z');
  assert.equal(runtime.lib.browseStale.value, false);
  assert.equal(runtime.itemRequests()[0].searchParams.get('EioBrowseId'), null,
    'a first page never asks the server to reopen a round');

  await runtime.lib.loadMore();
  const [, second] = runtime.itemRequests();
  assert.equal(second.searchParams.get('StartIndex'), '1');
  assert.equal(second.searchParams.get('EioBrowseId'), 'round-1', 'the append page stays in the captured round');
  assert.deepEqual(ids(runtime.lib.items.value), ['a', 'b']);
  assert.equal(runtime.lib.hasMore.value, false);
  assert.equal(runtime.lib.browseStale.value, false);
});

test('refresh, sort and filter changes drop the round and start at offset 0', async () => {
  let round = 0;
  const runtime = createRuntime(url => {
    if (url.pathname === '/Genres') return { Items: [] };
    if (url.searchParams.get('StartIndex') === '0') {
      round += 1;
      return { Items: [{ Id: 'a-' + round }], TotalRecordCount: 2, EioBrowseId: 'round-' + round };
    }
    return { Items: [{ Id: 'b' }], TotalRecordCount: 2, EioBrowseId: 'round-' + round };
  });
  await runtime.lib.load('lib-a');
  await runtime.lib.loadMore();
  assert.equal(runtime.lib.browseId.value, 'round-1');
  assert.equal(runtime.itemRequests().at(-1).searchParams.get('EioBrowseId'), 'round-1');

  await runtime.lib.retry();
  assert.equal(runtime.lib.browseId.value, 'round-2');
  let last = runtime.itemRequests().at(-1);
  assert.equal(last.searchParams.get('StartIndex'), '0', 'a refresh starts from the first page');
  assert.equal(last.searchParams.get('EioBrowseId'), null, 'a refresh never carries the old id');

  runtime.lib.setSort('SortName,Ascending');
  await until(() => runtime.lib.browseId.value === 'round-3', 'sorted round');
  await flush();
  last = runtime.itemRequests().at(-1);
  assert.equal(last.searchParams.get('StartIndex'), '0');
  assert.equal(last.searchParams.get('SortBy'), 'SortName');
  assert.equal(last.searchParams.get('EioBrowseId'), null);

  runtime.lib.setFilter('drama');
  await until(() => runtime.lib.browseId.value === 'round-4', 'filtered round');
  await flush();
  last = runtime.itemRequests().at(-1);
  assert.equal(last.searchParams.get('StartIndex'), '0');
  assert.equal(last.searchParams.get('Genres'), 'drama');
  assert.equal(last.searchParams.get('EioBrowseId'), null);
  assert.equal(runtime.lib.browseStale.value, false);
});

test('a 409 on an append page keeps the shown items and stops auto-paging', async () => {
  const runtime = createRuntime(url => {
    if (url.pathname === '/Genres') return { Items: [] };
    if (url.searchParams.get('StartIndex') === '0') {
      return { Items: [{ Id: 'a' }], TotalRecordCount: 3, EioBrowseId: 'round-1' };
    }
    throw browseError('catalog-browse-expired');
  });
  await runtime.lib.load('lib-a');
  await flush();
  assert.deepEqual(ids(runtime.lib.items.value), ['a']);
  assert.equal(runtime.lib.hasMore.value, true);
  const armed = runtime.attached.length;

  await runtime.lib.loadMore();
  await flush();
  assert.deepEqual(ids(runtime.lib.items.value), ['a'], 'the already shown items stay');
  assert.equal(runtime.lib.error.value, '', 'not a first-page load failure');
  assert.equal(runtime.lib.pageError.value, NOTICE, 'a distinct notice, not 加载失败');
  assert.equal(runtime.lib.browseStale.value, true);
  assert.equal(runtime.lib.retryAppend.value, false, 'no retry of the dead window');
  assert.equal(runtime.lib.hasMore.value, false, 'auto-paging is stopped');
  assert.equal(runtime.lib.browseId.value, '', 'the dead round is dropped');
  assert.equal(runtime.lib.browseExpiresAt.value, '');
  assert.equal(runtime.itemRequests().length, 2);

  // Neither auto-paging nor a manual load-more may ask for another page.
  await runtime.lib.loadMore();
  await flush();
  assert.equal(runtime.itemRequests().length, 2, 'no further page request for a dead round');
  assert.equal(runtime.attached.length, armed, 'no observer is armed for a stale round');

  // The page's refresh action starts a new, explicit round.
  await runtime.lib.retryPage();
  await flush();
  const retry = runtime.itemRequests().at(-1);
  assert.equal(retry.searchParams.get('StartIndex'), '0');
  assert.equal(retry.searchParams.get('EioBrowseId'), null);
  assert.equal(runtime.lib.browseStale.value, false, 'a successful refresh clears the stale flag');
  assert.equal(runtime.lib.browseId.value, 'round-1', 'the new round is captured from its first page');
  assert.equal(runtime.lib.pageError.value, '');
});

test('every catalog-browse-* kind is browse-stale and never blanks the list', async () => {
  for (const kind of KINDS) {
    const runtime = createRuntime(url => {
      if (url.pathname === '/Genres') return { Items: [] };
      if (url.searchParams.get('StartIndex') === '0') {
        return { Items: [{ Id: 'a' }, { Id: 'b' }], TotalRecordCount: 4, EioBrowseId: 'round-' + kind };
      }
      throw browseError(kind);
    });
    await runtime.lib.load('lib-a');
    await runtime.lib.loadMore();
    await flush();
    assert.equal(runtime.lib.browseStale.value, true, kind);
    assert.equal(runtime.lib.pageError.value, NOTICE, kind);
    assert.equal(runtime.lib.error.value, '', kind);
    assert.deepEqual(ids(runtime.lib.items.value), ['a', 'b'], kind);
    assert.equal(runtime.lib.partial.value, false, kind);
    assert.equal(runtime.lib.hasMore.value, false, kind);
    assert.equal(runtime.itemRequests().length, 2, kind);
  }

  // A 409 that is not a browse-round rejection keeps the ordinary failure path.
  const other = createRuntime(url => {
    if (url.pathname === '/Genres') return { Items: [] };
    if (url.searchParams.get('StartIndex') === '0') {
      return { Items: [{ Id: 'a' }], TotalRecordCount: 2 };
    }
    throw browseError('some-other-conflict');
  });
  await other.lib.load('lib-a');
  await other.lib.loadMore();
  await flush();
  assert.equal(other.lib.browseStale.value, false);
  assert.match(other.lib.pageError.value, /^加载失败：/);
  assert.equal(other.lib.retryAppend.value, true);
});

test('a stale round keeps a partial listing and its notice on screen', async () => {
  const runtime = createRuntime(url => {
    if (url.pathname === '/Genres') return { Items: [] };
    if (url.searchParams.get('StartIndex') === '0') {
      return { Items: [{ Id: 'a' }], TotalRecordCount: 3, EioIncompleteResults: true, EioBrowseId: 'round-1' };
    }
    throw browseError('catalog-browse-expired');
  });
  await runtime.lib.load('lib-a');
  assert.equal(runtime.lib.partial.value, true);
  await runtime.lib.loadMore();
  await flush();
  assert.deepEqual(ids(runtime.lib.items.value), ['a']);
  assert.equal(runtime.lib.partial.value, true, 'a partial listing does not lose its partial state');
  assert.match(runtime.lib.partialNotice.value, /^部分结果/);
  assert.equal(runtime.lib.browseStale.value, true);
  assert.equal(runtime.lib.pageError.value, NOTICE, 'the stale notice is separate from the partial notice');
  assert.equal(runtime.lib.hasMore.value, false);
});

test('a backend without browse ids keeps exactly today\'s paging', async () => {
  const runtime = createRuntime(url => {
    if (url.pathname === '/Genres') return { Items: [{ Name: 'drama' }] };
    const offset = Number(url.searchParams.get('StartIndex'));
    if (offset === 0) return { Items: [{ Id: 'a' }], TotalRecordCount: 2 };
    return { Items: [{ Id: 'b' }], TotalRecordCount: 2 };
  });
  await runtime.lib.load('lib-a');
  assert.equal(runtime.lib.browseId.value, '');
  assert.equal(runtime.lib.browseExpiresAt.value, '');
  assert.equal(runtime.lib.browseStale.value, false);
  await runtime.lib.loadMore();
  assert.deepEqual(ids(runtime.lib.items.value), ['a', 'b']);
  assert.equal(runtime.lib.countText.value, '共 2 项');
  assert.equal(runtime.lib.hasMore.value, false);
  assert.equal(runtime.lib.error.value, '');
  assert.equal(runtime.lib.pageError.value, '');
  assert.deepEqual(runtime.itemRequests().map(url => url.searchParams.get('StartIndex')), ['0', '1']);
  assert.ok(runtime.itemRequests().every(url => url.searchParams.get('EioBrowseId') === null));
});

test('continuePartial refreshes the round and replaces the list when the answer lands', async () => {
  const source = deferredApi();
  const runtime = createRuntime(null, { api: source.api });
  const requests = () => source.itemRequests();

  const loading = runtime.lib.load('lib-a');
  await until(() => requests().length === 1, 'first page');
  requests()[0].resolve({ Items: [{ Id: 'a' }], TotalRecordCount: 1, EioIncompleteResults: true, EioBrowseId: 'round-1' });
  await loading;
  assert.equal(runtime.lib.partial.value, true);
  assert.equal(runtime.lib.browseId.value, 'round-1');

  const continuing = runtime.lib.continuePartial();
  await until(() => requests().length === 2, 'continue refresh');
  assert.equal(requests()[1].url.searchParams.get('StartIndex'), '0', 'collecting starts a new round at 0');
  assert.equal(requests()[1].url.searchParams.get('EioBrowseId'), null, 'and never carries the old round');
  // The old list and its partial notice stay while the new first page is in flight.
  assert.deepEqual(ids(runtime.lib.items.value), ['a']);
  assert.equal(runtime.lib.partial.value, true);
  assert.match(runtime.lib.partialNotice.value, /^部分结果/);
  assert.equal(runtime.lib.partialCanContinue.value, false, 'a second continue cannot race the refresh');
  assert.equal(runtime.lib.browseId.value, '', 'the old round is dropped before the answer');

  requests()[1].resolve({ Items: [{ Id: 'a' }, { Id: 'b' }], TotalRecordCount: 2, EioBrowseId: 'round-2' });
  await continuing;
  await flush();
  assert.deepEqual(ids(runtime.lib.items.value), ['a', 'b'], 'the new round replaces the list');
  assert.equal(runtime.lib.browseId.value, 'round-2');
  assert.equal(runtime.lib.partial.value, false);
  assert.equal(runtime.lib.countText.value, '共 2 项');
  assert.equal(runtime.lib.partialCanContinue.value, false);
});

test('a late answer of an older round never lands on the current list', async () => {
  const pending = [];
  // Deliberately ignores AbortController: only the identity/epoch guard can
  // drop the stale answer.
  const api = url => {
    const entry = { url: new URL(url, 'http://localhost') };
    entry.promise = new Promise(resolve => { entry.resolve = resolve; });
    pending.push(entry);
    return entry.promise;
  };
  const runtime = createRuntime(null, { api });
  const requests = () => pending.filter(entry => entry.url.pathname.endsWith('/Items'));

  const loading = runtime.lib.load('lib-a');
  await until(() => requests().length === 1, 'first page');
  requests()[0].resolve({ Items: [{ Id: 'a' }], TotalRecordCount: 3, EioBrowseId: 'round-1' });
  await loading;
  assert.equal(runtime.lib.browseId.value, 'round-1');

  const appending = runtime.lib.loadMore();
  await until(() => requests().length === 2, 'append page');
  assert.equal(requests()[1].url.searchParams.get('EioBrowseId'), 'round-1');

  const refreshing = runtime.lib.refresh();
  await until(() => requests().length === 3, 'refresh page');
  assert.equal(requests()[2].url.searchParams.get('StartIndex'), '0');
  assert.equal(requests()[2].url.searchParams.get('EioBrowseId'), null);
  assert.equal(runtime.lib.pageLoading.value, false, 'the superseded append no longer shows as loading');

  requests()[1].resolve({ Items: [{ Id: 'b' }], TotalRecordCount: 3, EioBrowseId: 'round-1' });
  await appending;
  await flush();
  assert.deepEqual(ids(runtime.lib.items.value), ['a'], 'the dropped round answer is ignored');
  assert.equal(runtime.lib.browseId.value, '');

  requests()[2].resolve({ Items: [{ Id: 'c' }], TotalRecordCount: 1, EioBrowseId: 'round-2' });
  await refreshing;
  await flush();
  assert.deepEqual(ids(runtime.lib.items.value), ['c']);
  assert.equal(runtime.lib.browseId.value, 'round-2');
  assert.equal(runtime.lib.hasMore.value, false);
});

/* ================= data.js all() ================= */

function collectingApi(script) {
  const seen = [];
  let call = 0;
  const api = async text => {
    const url = new URL(text, 'http://localhost');
    const entry = { offset: Number(url.searchParams.get('StartIndex')), browseId: url.searchParams.get('EioBrowseId') };
    seen.push(entry);
    call += 1;
    const answer = script(call, entry);
    if (answer instanceof Error) throw answer;
    return answer;
  };
  return { api, seen };
}

test('all() replays the round id on every page and restarts a dead round once', async () => {
  const { data } = createRuntime(() => ({ Items: [] }));
  const { api, seen } = collectingApi(call => {
    if (call === 1) return { Items: [{ Id: 'a' }], TotalRecordCount: 2, EioBrowseId: 'round-old' };
    if (call === 2) return browseError('catalog-browse-changed');
    if (call === 3) return { Items: [{ Id: 'a' }], TotalRecordCount: 2, EioBrowseId: 'round-new' };
    return { Items: [{ Id: 'b' }], TotalRecordCount: 2, EioBrowseId: 'round-new' };
  });
  const results = await data.all(api, '/Users/user/Items');
  assert.deepEqual(ids(results), ['a', 'b']);
  assert.deepEqual(seen, [
    { offset: 0, browseId: null },
    { offset: 1, browseId: 'round-old' },
    { offset: 0, browseId: null },
    { offset: 1, browseId: 'round-new' },
  ], 'the id is replayed on each page and one restart re-reads the first page');
});

test('all() restarts only once and reports the browse kind when that fails too', async () => {
  const { data } = createRuntime(() => ({ Items: [] }));
  const { api, seen } = collectingApi(call => {
    if (call === 1) return { Items: [{ Id: 'a' }], TotalRecordCount: 2, EioBrowseId: 'round-old' };
    if (call === 2) return browseError('catalog-browse-expired');
    if (call === 3) return { Items: [{ Id: 'a' }], TotalRecordCount: 2, EioBrowseId: 'round-new' };
    return browseError('catalog-browse-mismatch');
  });
  await assert.rejects(data.all(api, '/Users/user/Items'), error => {
    assert.equal(error.browseKind, 'catalog-browse-mismatch');
    assert.equal(error.status, 409);
    assert.equal(error.payload.restartRequired, true);
    assert.notEqual(error.name, 'PartialResultsError');
    return true;
  });
  assert.deepEqual(seen.map(entry => entry.offset), [0, 1, 0, 1], 'no second restart');
  assert.deepEqual(seen.map(entry => entry.browseId), [null, 'round-old', null, 'round-new']);
});

test('all() keeps the restarted round prefix on partial results', async () => {
  const { data } = createRuntime(() => ({ Items: [] }));
  const { api, seen } = collectingApi(call => {
    if (call === 1) return { Items: [{ Id: 'stale' }], TotalRecordCount: 2, EioBrowseId: 'round-old' };
    if (call === 2) return browseError('catalog-browse-required');
    if (call === 3) return { Items: [{ Id: 'fresh' }], TotalRecordCount: 2, EioIncompleteResults: true, EioBrowseId: 'round-new' };
    return { Items: [], TotalRecordCount: 2, EioIncompleteResults: true, EioBrowseId: 'round-new' };
  });
  await assert.rejects(data.all(api, '/Users/user/Items'), error => {
    assert.equal(error.name, 'PartialResultsError');
    assert.deepEqual(ids(error.items), ['fresh'], 'the dead round items are never mixed into the prefix');
    assert.equal(error.partial, true);
    return true;
  });
  assert.deepEqual(seen.map(entry => entry.offset), [0, 1, 0, 1]);
});

test('all() without browse ids keeps today\'s requests and query() passes the id through', async () => {
  const { data } = createRuntime(() => ({ Items: [] }));
  const { api, seen } = collectingApi(call => (call === 1
    ? { Items: [{ Id: 'a' }], TotalRecordCount: 2 }
    : { Items: [{ Id: 'b' }], TotalRecordCount: 2 }));
  const results = await data.all(api, '/Users/user/Items', { Fields: 'UserData' });
  assert.deepEqual(ids(results), ['a', 'b']);
  assert.deepEqual(seen, [{ offset: 0, browseId: null }, { offset: 1, browseId: null }]);

  const withId = data.query('/Users/user/Items', { EioBrowseId: 'round-1', StartIndex: 200 });
  assert.match(withId, /EioBrowseId=round-1/);
  assert.equal(new URL(withId, 'http://localhost').searchParams.get('StartIndex'), '200');
  assert.doesNotMatch(data.query('/Users/user/Items', { EioBrowseId: '' }), /EioBrowseId/);
});

/* ================= app.js api() error payload ================= */

test('api() attaches the parsed 409 body so the page classifies the round rejection', async () => {
  const calls = [];
  const { app } = harness({ reply: url => {
    calls.push(url);
    if (url.pathname === '/Genres') return { Items: [] };
    if (url.searchParams.get('StartIndex') === '0') {
      return { Items: [{ Id: 'a' }], TotalRecordCount: 3, EioBrowseId: 'round-1' };
    }
    return {
      __status: 409,
      __body: JSON.stringify({
        kind: 'catalog-browse-changed', message: 'round changed',
        retryable: false, restartRequired: true,
      }),
    };
  } });
  app.libraries.value = [{ Id: 'lib-a', Name: 'Library A', CollectionType: 'movies' }];
  await app.loadLibrary('lib-a');
  assert.deepEqual(Array.from(app.libraryItems.value, x => x.Id), ['a']);

  await app.loadLibraryMore();
  await flush();
  assert.equal(app.libraryPageError.value, NOTICE,
    'the parsed catalog-browse kind travelled through api() as error.payload');
  assert.deepEqual(Array.from(app.libraryItems.value, x => x.Id), ['a'], 'the shown items stay');
  assert.equal(app.libraryHasMore.value, false);
  const itemCalls = calls.filter(url => url.pathname.endsWith('/Items'));
  assert.equal(itemCalls.length, 2);
  assert.equal(itemCalls[1].searchParams.get('EioBrowseId'), 'round-1');
});
