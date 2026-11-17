'use strict';

/*
 * D-4 audit: the owned-resource budget lifecycle of the custom media module
 * layer, asserted against the REAL SharedArrayBuffer ownership controller.
 *
 * Modules under audit:
 *   web-src/player-owned-media-resources.js   (owned wrapper: reserve -> bind)
 *   web-src/player-media-resource-handles.js  (acquire / acquireBatch facade)
 * Ledger: web-src/player-shared-media-ownership.js (FLAGS=1 owned records).
 *
 * Every byte/count assertion reads the shared table itself: heldBytes,
 * reservedBytes, boundBytes, countReserved, countBound, the per-entry
 * STATE/ID/FLAGS words and the monotonic record ids. Wrapper flags
 * (faultCount / faultChargedBytes / ok) are never treated as proof that bytes
 * were credited, and inspectReservation() is only ever read as the
 * nontransactional observation it is.
 *
 * Cases are grouped by what their evidence can claim:
 *
 *   reachable: real controller, no injected return values. Production shapes
 *              (reserve refusal, bind -> BOUND, release, alias, replay,
 *              generation change, destroy sweep) plus interleavings produced by
 *              a second controller instance attached to the same SAB. A single
 *              Atomics.compareExchange shim holds a record in BOUND/COMMITTING
 *              so a genuinely concurrent release or reclaim can be observed; it
 *              restores in a finally block and never invents a credit.
 *   boundary: real controller plus a fault adapter that only perturbs the input
 *              (tampered token identity, dropped response, dropped return) or
 *              wraps the real call and throws afterwards. These prove the
 *              interface recovery contract. The real controller cannot produce
 *              them after a successful reserve (see
 *              docs/owned-acquire-budget-findings-2026-11-18.md), so they are
 *              recorded as interface-boundary risks, not production leaks.
 *   core:     the core guarantee the wrappers rely on.
 */

const { test } = require('node:test');
const assert = require('node:assert/strict');
const path = require('node:path');

const ROOT = path.join(__dirname, '..');
const core = require(path.join(ROOT, 'web-src', 'player-shared-media-ownership.js'));
const owned = require(path.join(ROOT, 'web-src', 'player-owned-media-resources.js'));
const handles = require(path.join(ROOT, 'web-src', 'player-media-resource-handles.js'));

const PROOF = Object.freeze({ referencesDropped: true });
const E = core.LAYOUT.entry;
const STATE = core.STATE;
const FLAGS = core.LAYOUT.flags.OWNED_RESOURCE;

function makeCore(capacityBytes, maxEntries) {
  return core.create({
    capacityBytes: capacityBytes === undefined ? 4096 : capacityBytes,
    maxEntries: maxEntries === undefined ? 8 : maxEntries
  });
}

/* Shared-table reader. This is the ledger; nothing here is a wrapper flag. */
function slot(ctl, entry) {
  const descriptor = ctl.descriptor;
  const view = new Int32Array(descriptor.sab);
  const offset = descriptor.entriesOffset + entry * descriptor.entryWords;
  return {
    word: (name) => Atomics.load(view, offset + E[name]),
    state: () => Atomics.load(view, offset + E.STATE),
    id: () => Atomics.load(view, offset + E.ID),
    flags: () => Atomics.load(view, offset + E.FLAGS),
    free: () => Atomics.load(view, offset + E.STATE) === STATE.FREE &&
      Atomics.load(view, offset + E.ID) === 0
  };
}

function ledger(ctl) {
  const snapshot = ctl.snapshot();
  return {
    held: snapshot.heldBytes,
    reserved: snapshot.reservedBytes,
    bound: snapshot.boundBytes,
    countReserved: snapshot.countReserved,
    countBound: snapshot.countBound,
    countOwned: snapshot.countOwnedResources,
    ownedBytes: snapshot.ownedResourceBytes,
    idCounter: snapshot.idCounter
  };
}

/* Observation adapter: delegates every call to the real controller and only
 * records the tokens/handles that passed through. It changes no result and no
 * ledger byte; it exists so the test can name the record id the wrapper used
 * and so a second controller can act on the exact same receipt. */
function observing(ctl) {
  const seen = { tokens: [], handles: [] };
  const controller = {
    reserve(bytes, generation) {
      const result = ctl.reserve(bytes, generation);
      if (result.ok === true) seen.tokens.push(result.token);
      return result;
    },
    bindOwnedResource(token) {
      const result = ctl.bindOwnedResource(token);
      if (result.ok === true) seen.handles.push(result.handle);
      return result;
    },
    releaseOwnedResource(handle, proof) {
      return ctl.releaseOwnedResource(handle, proof);
    },
    snapshot() {
      return ctl.snapshot();
    }
  };
  return { controller, seen };
}

/* Token and handle share one shape: { brand, entry, id, bytes, generation }.
 * A wrong id is a pure input perturbation; the real core refuses it on its own
 * (no stubbed return value). */
function retag(token, idDelta) {
  return {
    brand: token.brand,
    entry: token.entry,
    id: token.id + (idDelta === undefined ? 7 : idDelta),
    bytes: token.bytes,
    generation: token.generation
  };
}

/* One-shot Atomics.compareExchange shim, same technique as
 * tests/web-owned-media-resources.test.cjs. The match predicate decides which
 * CAS is intercepted; action runs instead of the store (returning a value that
 * is not the expected one makes the caller observe a lost race). */
function withCasShim(ctl, match, action, body) {
  const real = Atomics.compareExchange;
  const sab = ctl.descriptor.sab;
  let armed = true;
  Atomics.compareExchange = function (array, index, expected, replacement) {
    const hit = armed && array && array.buffer === sab &&
      match({ array, index, expected, replacement });
    if (hit) {
      armed = false;
      Atomics.compareExchange = real;
      return action(array, index, expected, replacement);
    }
    return real.call(Atomics, array, index, expected, replacement);
  };
  try {
    return body();
  } finally {
    Atomics.compareExchange = real;
    assert.equal(Atomics.compareExchange, real, 'the CAS shim must be restored');
  }
}

/* ------------------------------------------------------------------ */
/* reachable                                                           */
/* ------------------------------------------------------------------ */

test('reachable: a reserve refusal charges nothing and leaves no token to recover', () => {
  const ctl = makeCore(1000, 4);
  const resources = owned.createOwnedResources(ctl);

  const tooBig = resources.acquire(1001, 'io:read', 1);
  assert.equal(tooBig.ok, false);
  assert.equal(tooBig.code, 'capacity-exceeded');
  assert.equal(tooBig.chargedBytes, 0);
  assert.equal(tooBig.token, undefined, 'no reservation token exists for a refused reserve');
  assert.deepEqual(ledger(ctl), {
    held: 0, reserved: 0, bound: 0, countReserved: 0, countBound: 0,
    countOwned: 0, ownedBytes: 0, idCounter: 0
  }, 'a refused reserve never touched HELD, RESERVED or the id counter');

  /* Entry exhaustion is the other reachable reserve refusal: the first 100
   * bytes stay charged and there is still nothing pending on the failed call. */
  const tight = makeCore(1000, 1);
  const tightResources = owned.createOwnedResources(tight);
  const first = tightResources.acquire(100, 'demux:fixed:iBuffer', 0);
  assert.equal(first.ok, true);
  const second = tightResources.acquire(100, 'demux:fixed:oBuffer', 0);
  assert.equal(second.code, 'entries-exhausted');
  assert.equal(second.chargedBytes, 0);
  assert.equal(second.token, undefined);
  assert.deepEqual(ledger(tight), {
    held: 100, reserved: 0, bound: 100, countReserved: 0, countBound: 1,
    countOwned: 1, ownedBytes: 100, idCounter: 1
  });
  assert.equal(first.handle.release(PROOF).ok, true);
  assert.equal(ledger(tight).held, 0);
});

test('reachable: acquire publishes one FLAGS=1 BOUND record and conserves the charge', () => {
  const ctl = makeCore(4096, 8);
  const observed = observing(ctl);
  const resources = owned.createOwnedResources(observed.controller);
  const acquired = resources.acquire(1024, 'io:read', 3);
  assert.equal(acquired.ok, true);
  assert.equal(observed.seen.handles.length, 1);

  const record = slot(ctl, observed.seen.handles[0].entry);
  assert.deepEqual([record.state(), record.flags(), record.word('DATA'), record.word('BUFFER')],
    [STATE.BOUND, FLAGS, 0, 0], 'owned records are BOUND FLAGS=1 with zero payload pointers');
  assert.deepEqual(
    [record.id(), record.word('BYTES'), record.word('GENERATION')],
    [observed.seen.tokens[0].id, 1024, 3],
    'the published record keeps the reservation identity, size and generation');
  assert.deepEqual(ledger(ctl), {
    held: 1024, reserved: 0, bound: 1024, countReserved: 0, countBound: 1,
    countOwned: 1, ownedBytes: 1024, idCounter: 1
  }, 'bind moves RESERVED -> BOUND and never charges a second time');
  assert.equal(acquired.handle.release(PROOF).ok, true);
  assert.equal(ledger(ctl).held, 0);
});

test('reachable: normal release retires the core record exactly once', () => {
  const ctl = makeCore(2048, 4);
  const observed = observing(ctl);
  const resources = owned.createOwnedResources(observed.controller);
  const acquired = resources.acquire(1000, 'io:read', 1);
  assert.equal(acquired.ok, true);
  const record = slot(ctl, observed.seen.handles[0].entry);

  const released = acquired.handle.release(PROOF);
  assert.equal(released.ok, true);
  assert.equal(released.releasedBytes, 1000);
  assert.deepEqual(ledger(ctl), {
    held: 0, reserved: 0, bound: 0, countReserved: 0, countBound: 0,
    countOwned: 0, ownedBytes: 0, idCounter: 1
  });
  assert.equal(record.free(), true, 'the slot is fully cleared (STATE=0, ID=0)');
  assert.equal(record.flags(), 0);

  /* Replay: the wrapper refuses locally, so the core is not asked twice. */
  const replay = acquired.handle.release(PROOF);
  assert.equal(replay.ok, false);
  assert.equal(replay.code, 'already-released');
  assert.equal(replay.releasedBytes, 0);
  assert.equal(ledger(ctl).held, 0, 'held decreases once, never twice');
  /* The receipt itself is single use even without the wrapper guard. */
  assert.equal(ctl.releaseOwnedResource(observed.seen.handles[0], PROOF).code,
    'stale-token');
  assert.equal(ledger(ctl).held, 0);
});

test('reachable: missing proof or an outstanding alias keeps the record and the charge', () => {
  const ctl = makeCore(2048, 4);
  const observed = observing(ctl);
  const resources = owned.createOwnedResources(observed.controller);
  const acquired = resources.acquire(900, 'io:read', 2);
  assert.equal(acquired.ok, true);
  const record = slot(ctl, observed.seen.handles[0].entry);

  const noProof = acquired.handle.release({});
  assert.equal(noProof.code, 'not-dropped');
  assert.equal(noProof.chargedBytes, 900);
  assert.equal(acquired.handle.retain().ok, true);
  const aliased = acquired.handle.release(PROOF);
  assert.equal(aliased.code, 'aliases-remain');
  assert.deepEqual(ledger(ctl), {
    held: 900, reserved: 0, bound: 900, countReserved: 0, countBound: 1,
    countOwned: 1, ownedBytes: 900, idCounter: 1
  }, 'a still-referenced resource is never credited early');
  assert.equal(record.state(), STATE.BOUND);
  assert.equal(acquired.handle.drop().ok, true);
  assert.equal(acquired.handle.release(PROOF).ok, true);
  assert.equal(ledger(ctl).held, 0);
});

test('reachable: replaying a released handle cannot credit the record that reused its slot', () => {
  const ctl = makeCore(4096, 1); /* one entry forces the slot to be recycled */
  const observed = observing(ctl);
  const resources = owned.createOwnedResources(observed.controller);

  const older = resources.acquire(700, 'io:read', 1);
  assert.equal(older.ok, true);
  assert.equal(older.handle.release(PROOF).ok, true);
  const newer = resources.acquire(500, 'io:read', 2);
  assert.equal(newer.ok, true);
  const newerId = observed.seen.handles[1].id;
  assert.notEqual(newerId, observed.seen.handles[0].id,
    'ids are monotonic across slot reuse');
  assert.equal(slot(ctl, 0).id(), newerId);

  const stale = older.handle.release(PROOF);
  assert.equal(stale.ok, false);
  assert.equal(stale.code, 'already-released');
  /* Bypassing the wrapper guard still cannot credit the new generation. */
  assert.equal(ctl.releaseOwnedResource(observed.seen.handles[0], PROOF).code,
    'stale-token');
  assert.deepEqual(ledger(ctl), {
    held: 500, reserved: 0, bound: 500, countReserved: 0, countBound: 1,
    countOwned: 1, ownedBytes: 500, idCounter: 2
  }, 'the new record keeps every byte; the old handle credits nothing');
  assert.equal(newer.handle.release(PROOF).ok, true);
  assert.equal(ledger(ctl).held, 0);
});

test('reachable: a seek-generational handle only retires its own record', () => {
  const ctl = makeCore(4096, 2);
  const resources = owned.createOwnedResources(ctl);
  /* The old generation is still referenced when the seek copies forward. */
  const oldGen = resources.acquire(400, 'io:read', 1);
  assert.equal(oldGen.ok, true);
  const newGen = resources.acquire(600, 'io:read', 2);
  assert.equal(newGen.ok, true);
  assert.deepEqual([ledger(ctl).held, ledger(ctl).countBound], [1000, 2]);

  /* The reclaimed old generation is credited once ... */
  assert.equal(oldGen.handle.release(PROOF).ok, true);
  assert.deepEqual([ledger(ctl).held, ledger(ctl).countBound], [600, 1]);
  /* ... and the live generation is untouched by that release. */
  assert.equal(oldGen.handle.release(PROOF).code, 'already-released');
  assert.deepEqual([ledger(ctl).held, ledger(ctl).countBound], [600, 1]);
  assert.equal(newGen.handle.release(PROOF).ok, true);
  assert.deepEqual([ledger(ctl).held, ledger(ctl).countBound], [0, 0]);
});

test('core: a concurrent peer release credits once and the loser gets busy, not bytes', () => {
  const ctl = makeCore(2048, 4);
  const peer = core.attach(ctl.descriptor);
  const observed = observing(ctl);
  const resources = owned.createOwnedResources(observed.controller);
  const acquired = resources.acquire(1000, 'io:read', 1);
  assert.equal(acquired.ok, true);
  const receipt = observed.seen.handles[0];

  /* A real second controller on the same SAB wins the BOUND->COMMITTING claim. */
  assert.equal(peer.releaseOwnedResource(receipt, PROOF).ok, true);
  assert.equal(ledger(ctl).held, 0);
  /* The wrapper's own release now loses the race; it must credit nothing. */
  const late = acquired.handle.release(PROOF);
  assert.equal(late.ok, false);
  assert.equal(late.code, 'stale-token');
  assert.equal(ledger(ctl).held, 0);
  assert.equal(ledger(ctl).countBound, 0);
  /* LOCAL OBSERVATION, never a byte: the wrapper keeps its pending record while
   * the shared ledger (the budget) is already at zero. */
  assert.equal(resources.snapshot().liveBytes, 1000);
  assert.equal(resources.snapshot().faultCount, 1);
});

test('reachable: a mid-release loser observes busy and the winner credits exactly once', () => {
  const ctl = makeCore(2048, 4);
  const peer = core.attach(ctl.descriptor);
  const observed = observing(ctl);
  const resources = owned.createOwnedResources(observed.controller);
  const acquired = resources.acquire(1000, 'io:read', 1);
  assert.equal(acquired.ok, true);
  const receipt = observed.seen.handles[0];
  const offset = ctl.descriptor.entriesOffset +
    receipt.entry * ctl.descriptor.entryWords;

  let peerResult = null;
  const result = withCasShim(ctl,
    (cas) => cas.index === offset + E.STATE &&
      cas.expected === STATE.BOUND && cas.replacement === STATE.COMMITTING,
    (array, index, expected, replacement) => {
      const stored = Atomics.compareExchange(array, index, expected, replacement);
      if (stored === expected) {
        /* The record sits in COMMITTING: a second releaser must see busy. */
        peerResult = peer.releaseOwnedResource(receipt, PROOF);
      }
      return stored;
    },
    () => acquired.handle.release(PROOF));

  assert.equal(peerResult.ok, false);
  assert.equal(peerResult.code, 'busy');
  assert.equal(result.ok, true);
  assert.equal(result.releasedBytes, 1000);
  assert.deepEqual(ledger(ctl), {
    held: 0, reserved: 0, bound: 0, countReserved: 0, countBound: 0,
    countOwned: 0, ownedBytes: 0, idCounter: 1
  }, 'one credit for the pair, never two');
});

test('reachable: no peer churn can make bind refuse a token this call just reserved', () => {
  const ctl = makeCore(4096, 4);
  const peer = core.attach(ctl.descriptor);
  const observed = observing(ctl);
  const resources = owned.createOwnedResources(observed.controller);
  let bindRefusals = 0;
  let releaseRefusals = 0;
  let reserveRefusals = 0;
  let peerRefusals = 0;
  let completed = 0;

  for (let round = 0; round < 200; round += 1) {
    const bytes = 1 + (round % 8);
    const acquired = resources.acquire(bytes, 'churn:' + (round % 3), round % 5);
    if (acquired.ok !== true) {
      /* A reserve refusal is the only reachable acquire refusal; it carries no
       * token because nothing was charged. */
      assert.equal(acquired.token, undefined);
      reserveRefusals += 1;
      continue;
    }
    /* Peer traffic on the very same table: its own reserve/reclaim cycle, and
     * a full sample bind/prepare/commit cycle that recycles entries. */
    const peerOwn = peer.reserve(bytes, round % 3);
    assert.equal(peerOwn.ok, true, 'the peer could always reserve its own entry');
    assert.equal(peer.reclaimUnused(peerOwn.token).ok, true);
    if (round % 7 === 0) {
      const sample = peer.reserve(bytes, 1);
      assert.equal(sample.ok, true);
      const data = 0x10000 + round * 0x10;
      const buffer = 0x20000 + round * 0x10;
      if (peer.bind(sample.token, { data, buffer }).ok !== true) peerRefusals += 1;
      const prepared = peer.prepareFinalFree({ data, buffer });
      assert.equal(prepared.ok, true);
      if (peer.commitFinalFree(prepared.ticket, { dataFreed: true }).ok !== true) {
        peerRefusals += 1;
      }
    }
    if (acquired.handle.release(PROOF).ok !== true) releaseRefusals += 1;
    else completed += 1;
  }

  assert.equal(bindRefusals, 0, 'bind never refused a reservation this call just made');
  assert.equal(releaseRefusals, 0);
  assert.equal(peerRefusals, 0);
  assert.equal(completed, 200 - reserveRefusals);
  assert.ok(completed > 100, 'the churn exercised the real table, not a degenerate path');
  const settled = ledger(ctl);
  assert.deepEqual(
    [settled.held, settled.reserved, settled.bound, settled.countReserved, settled.countBound,
      settled.countOwned, settled.ownedBytes],
    [0, 0, 0, 0, 0, 0, 0], 'every churn charge was retired exactly once');
  assert.ok(settled.idCounter > completed, 'ids stayed monotonic across slot reuse');

  /* Negative control: the harness does see a refusal when one really exists,
   * so the zero above is evidence, not a silently swallowed failure. */
  const control = peer.reserve(4, 0);
  assert.equal(control.ok, true);
  assert.equal(ctl.bindOwnedResource(retag(control.token)).ok, false);
  assert.equal(ctl.reclaimUnused(control.token).ok, true);
  assert.equal(ledger(ctl).held, 0);

  /* The successful handle exposes no core token: no other layer can reclaim or
   * promote this record behind the wrapper. */
  const last = resources.acquire(16, 'token-shape', 1);
  assert.equal(last.ok, true);
  assert.deepEqual(Object.keys(last.handle), ['bytes', 'label', 'release']);
  assert.equal(last.handle.token, undefined);
  assert.ok(observed.seen.handles.length > 100,
    'the churn really went through the wrapper, not around it');
  assert.equal(last.handle.release(PROOF).ok, true);
  assert.equal(ledger(ctl).held, 0);
});

test('reachable: a busy reclaim keeps the charge and is not retried blindly', () => {
  const ctl = makeCore(1024, 4);
  const facade = handles.createMediaResourceHandles({ controller: ctl });
  const acquired = facade.acquire({
    kind: 'sample', size: 40, label: 'reserved-sample', owner: 0x11, generation: 2
  });
  assert.equal(acquired.ok, true);
  assert.deepEqual([ledger(ctl).held, ledger(ctl).reserved, ledger(ctl).countReserved],
    [40, 40, 1]);
  const offset = ctl.descriptor.entriesOffset +
    acquired.handle.token.entry * ctl.descriptor.entryWords;

  /* The RESERVED -> RECLAIMING CAS is lost: the core reports busy and keeps
   * every byte, so the facade must keep the record and refuse a blind retry. */
  const busy = withCasShim(ctl,
    (cas) => cas.index === offset + E.STATE &&
      cas.expected === STATE.RESERVED && cas.replacement === STATE.RECLAIMING,
    () => 0,
    () => acquired.handle.finalRelease(PROOF));

  assert.equal(busy.ok, false);
  assert.equal(busy.code, 'busy');
  assert.equal(busy.fault, true);
  assert.deepEqual([ledger(ctl).held, ledger(ctl).reserved, ledger(ctl).countReserved],
    [40, 40, 1], 'a lost reclaim race credits nothing');
  assert.equal(slot(ctl, acquired.handle.token.entry).state(), STATE.RESERVED);
  assert.equal(facade.snapshot().releaseFailedCount, 1);
  assert.equal(facade.snapshot().liveCount, 1);

  const retry = acquired.handle.finalRelease(PROOF);
  assert.equal(retry.ok, false);
  assert.deepEqual([ledger(ctl).held, facade.snapshot().liveCount], [40, 1],
    'the failed release keeps the charge and is never silently retried');

  /* The token was not lost: the core still retires it exactly once, and a later
   * facade call cannot credit a second time. */
  const reclaimed = ctl.reclaimUnused(acquired.handle.token);
  assert.equal(reclaimed.ok, true);
  assert.equal(reclaimed.reclaimedBytes, 40);
  assert.deepEqual(ledger(ctl), {
    held: 0, reserved: 0, bound: 0, countReserved: 0, countBound: 0,
    countOwned: 0, ownedBytes: 0, idCounter: 1
  });
  assert.equal(acquired.handle.finalRelease(PROOF).ok, false);
  assert.equal(ledger(ctl).held, 0, 'no second credit after external retirement');
});

test('reachable: destroy sweep credits every owned record once, a busy one stays charged', () => {
  const ctl = makeCore(4096, 4);
  const facade = handles.createMediaResourceHandles({ controller: ctl });
  const a = facade.acquire({ kind: 'owned', size: 100, label: 'a', generation: 1 });
  const b = facade.acquire({ kind: 'owned', size: 200, label: 'b', generation: 1 });
  const c = facade.acquire({ kind: 'owned', size: 300, label: 'c', generation: 1 });
  assert.deepEqual([a.ok, b.ok, c.ok], [true, true, true]);
  assert.deepEqual([ledger(ctl).held, ledger(ctl).countBound], [600, 3]);
  const offset = ctl.descriptor.entriesOffset +
    b.handle.token.entry * ctl.descriptor.entryWords;

  /* One record is mid-release (COMMITTING) when the destroy sweep runs. */
  const sweep = withCasShim(ctl,
    (cas) => cas.index === offset + E.STATE &&
      cas.expected === STATE.BOUND && cas.replacement === STATE.COMMITTING,
    () => 0,
    () => facade.releaseOwned('destroy'));

  assert.deepEqual([sweep.released, sweep.refused, sweep.ok], [2, 1, false]);
  assert.deepEqual([ledger(ctl).held, ledger(ctl).countBound, ledger(ctl).countReserved],
    [200, 1, 0], 'the busy record keeps its own bytes and nothing else stays charged');
  assert.equal(facade.snapshot().liveCount, 1);

  /* A failed owned release is fail-closed in the facade: no blind retry. */
  const retry = b.handle.finalRelease(PROOF);
  assert.equal(retry.ok, false);
  assert.equal(ledger(ctl).held, 200);
  assert.equal(a.handle.finalRelease(PROOF).code, 'already-released');
  assert.equal(c.handle.finalRelease(PROOF).code, 'already-released');
  assert.equal(ledger(ctl).held, 200, 'the swept records cannot be credited twice');
});

/* ------------------------------------------------------------------ */
/* boundary (interface recovery contract)                              */
/* ------------------------------------------------------------------ */

test('boundary: a bind refused before publishing strands the charge with no handle owner', () => {
  const ctl = makeCore(1024, 4);
  let realToken = null;
  const faultController = {
    reserve(bytes, generation) {
      const result = ctl.reserve(bytes, generation);
      if (result.ok === true) realToken = result.token;
      return result;
    },
    /* Pure input perturbation: the real core performs the refusal itself. */
    bindOwnedResource(token) {
      return ctl.bindOwnedResource(retag(token));
    },
    releaseOwnedResource(handle, proof) {
      return ctl.releaseOwnedResource(handle, proof);
    },
    snapshot() {
      return ctl.snapshot();
    }
  };
  const resources = owned.createOwnedResources(faultController);
  const failed = resources.acquire(300, 'demux:fixed:oBuffer', 2);

  assert.equal(failed.ok, false);
  assert.equal(failed.code, 'stale-token');
  assert.equal(failed.chargedBytes, 300);
  assert.equal(failed.fault, true);
  assert.ok(failed.token, 'the wrapper hands the reservation token back');

  /* The real core refused after the CAS and restored RESERVED with the charge
   * intact, so nothing was published and nothing was credited. */
  const record = slot(ctl, realToken.entry);
  assert.deepEqual([record.state(), record.flags(), record.id()],
    [STATE.RESERVED, 0, realToken.id]);
  assert.deepEqual(ledger(ctl), {
    held: 300, reserved: 300, bound: 0, countReserved: 1, countBound: 0,
    countOwned: 0, ownedBytes: 0, idCounter: 1
  });
  /* No local owner: the wrapper's live map has no record for this charge. */
  assert.equal(resources.snapshot().liveBytes, 0);
  assert.equal(resources.snapshot().liveCount, 0);
  /* OBSERVATION: the wrapper never reclaims. The charge is recoverable only by
   * a caller that still holds failed.token and calls the core itself. */
  assert.equal(ctl.reclaimUnused(realToken).reclaimedBytes, 300);
  assert.equal(ledger(ctl).held, 0);
});

test('boundary: a lost bind response leaves a BOUND record the wrapper cannot own', () => {
  const ctl = makeCore(1024, 4);
  let realToken = null;
  let publishedHandle = null;
  const faultController = {
    reserve(bytes, generation) {
      const result = ctl.reserve(bytes, generation);
      if (result.ok === true) realToken = result.token;
      return result;
    },
    bindOwnedResource(token) {
      const result = ctl.bindOwnedResource(token);
      publishedHandle = result.handle;
      /* Dropped response: the core published, the wrapper hears busy. */
      return { ok: false, code: 'busy', message: 'response lost after publish' };
    },
    releaseOwnedResource(handle, proof) {
      return ctl.releaseOwnedResource(handle, proof);
    },
    snapshot() {
      return ctl.snapshot();
    }
  };
  const resources = owned.createOwnedResources(faultController);
  const failed = resources.acquire(200, 'mp4-hevc-hvcc-native', 4);

  assert.equal(failed.code, 'busy');
  assert.equal(failed.chargedBytes, 200);
  assert.equal(resources.snapshot().liveCount, 0, 'no handle was handed out');
  const record = slot(ctl, realToken.entry);
  assert.deepEqual([record.state(), record.flags()], [STATE.BOUND, FLAGS]);
  assert.deepEqual(ledger(ctl), {
    held: 200, reserved: 0, bound: 200, countReserved: 0, countBound: 1,
    countOwned: 1, ownedBytes: 200, idCounter: 1
  });
  /* reclaimUnused is the right refusal here: this record is no longer unbound. */
  assert.equal(ctl.reclaimUnused(realToken).code, 'bound');
  assert.equal(ledger(ctl).held, 200);
  /* inspectReservation is an observation, not proof: the record is still live. */
  const inspected = ctl.inspectReservation(realToken);
  assert.deepEqual([inspected.ok, inspected.retired, inspected.state],
    [true, false, 'bound']);
  /* OBSERVATION: the reservation token is shape-compatible with an owned
   * handle, so releaseOwnedResource(token) would credit this record. The
   * wrapper must not rely on that promotion (D-4 section 8.3 B): it cannot
   * prove the record was never published. Recorded as a fact, not a path. */
  assert.equal(publishedHandle !== null, true);
  assert.equal(ctl.releaseOwnedResource(realToken, PROOF).ok, true);
  assert.equal(ledger(ctl).held, 0);
});

test('boundary: acquireBatch item k retires its own reservation even though the result carries no token', () => {
  const ctl = makeCore(4096, 8);
  let bindCalls = 0;
  const tokenByCall = [];
  const faultController = {
    reserve: (bytes, generation) => ctl.reserve(bytes, generation),
    /* Perturb only the second owned bind; the real core refuses it. */
    bindOwnedResource(token) {
      bindCalls += 1;
      tokenByCall.push(token);
      return bindCalls === 2 ?
        ctl.bindOwnedResource(retag(token)) : ctl.bindOwnedResource(token);
    },
    releaseOwnedResource: (handle, proof) => ctl.releaseOwnedResource(handle, proof),
    reclaimUnused: (token) => ctl.reclaimUnused(token),
    bind: (token, payload) => ctl.bind(token, payload),
    prepareFinalFree: (key) => ctl.prepareFinalFree(key),
    commitFinalFree: (ticket, evidence) => ctl.commitFinalFree(ticket, evidence),
    snapshot: () => ctl.snapshot()
  };
  const facade = handles.createMediaResourceHandles({ controller: faultController });
  const failed = facade.acquireBatch([
    { kind: 'owned', size: 100, label: 'k0', generation: 1 },
    { kind: 'owned', size: 200, label: 'k1', generation: 1 },
    { kind: 'owned', size: 300, label: 'k2', generation: 1 }
  ]);

  assert.equal(failed.ok, false);
  assert.equal(failed.code, 'stale-token');
  assert.equal(failed.chargedBytes, 0,
    'the failed item charged nothing: its own reservation was retired before the report');
  assert.equal(Object.prototype.hasOwnProperty.call(failed, 'token'), false,
    'unlike acquire(), the batch failure exposes no recovery token - which is exactly why the ledger must retire the charge itself');

  /* k0 was released, k2 was reclaimed, and k1's own reservation is retired here:
   * nothing is left charged and no slot stays reserved. */
  const k1 = tokenByCall[1];
  const record = slot(ctl, k1.entry);
  assert.deepEqual([record.state(), record.flags(), record.id()],
    [STATE.FREE, 0, 0]);
  assert.deepEqual(ledger(ctl), {
    held: 0, reserved: 0, bound: 0, countReserved: 0, countBound: 0,
    countOwned: 0, ownedBytes: 0, idCounter: 3
  });
  assert.equal(facade.snapshot().liveCount, 0, 'no local record owns the failed item');
  assert.equal(facade.snapshot().liveBytes, 0);
  /* A second credit attempt on the same token must be refused. */
  assert.equal(ctl.reclaimUnused(k1).ok, false);
  assert.equal(ledger(ctl).held, 0);
});

test('boundary: the owned wrapper has no try/catch around bind, so a post-publish throw strands BOUND', () => {
  const ctl = makeCore(1024, 4);
  let published = null;
  const throwing = {
    reserve: (bytes, generation) => ctl.reserve(bytes, generation),
    bindOwnedResource(token) {
      const result = ctl.bindOwnedResource(token);
      published = result.ok === true ? result.handle : null;
      if (result.ok === true) throw new Error('injected post-publish throw');
      return result;
    },
    releaseOwnedResource: (handle, proof) => ctl.releaseOwnedResource(handle, proof),
    snapshot: () => ctl.snapshot()
  };
  const resources = owned.createOwnedResources(throwing);
  assert.throws(() => resources.acquire(500, 'io:read', 1), /injected post-publish throw/);
  assert.deepEqual(ledger(ctl), {
    held: 500, reserved: 0, bound: 500, countReserved: 0, countBound: 1,
    countOwned: 1, ownedBytes: 500, idCounter: 1
  });
  assert.equal(resources.snapshot().liveCount, 0, 'the throw left no local record');
  assert.equal(published !== null, true);
  assert.equal(ctl.releaseOwnedResource(published, PROOF).ok, true);
  assert.equal(ledger(ctl).held, 0);
});
