/* Emby-In-One player realm lifecycle helpers.
 *
 * Lives outside player-libmedia.js (project hard limit: 1300 lines) because the
 * shared-domain release state machine and the idle pipeline stop are one
 * responsibility: bounding what a player generation leaves behind in this realm
 * and in the generated pipeline/Worker realms.
 *
 * The page cannot execute code in a Worker realm. The generated pipeline Worker
 * therefore has no unregisterDomain teardown of its own (vendor bundle), so the
 * only page-side way to drop that realm's per-realm 64-slot registry and its
 * actor attachments is to terminate the shared pipeline threads. We do that only
 * after every engine of this player has really exited and no teardown is in
 * flight; the next AVPlayer recreates the pipelines lazily. Real-browser proof of
 * the 65+-play bound is still required; this module only makes the page-side
 * lifecycle correct and testable.
 */
(function (root, factory) {
  'use strict';
  if (typeof module === 'object' && module && module.exports) module.exports = factory();
  else root.EIOPLayerRealmLifecycle = factory();
})(typeof globalThis !== 'undefined' ? globalThis : this, function () {
  'use strict';

  var DOMAIN_RELEASE_RETRY_LIMIT = 3;
  var DOMAIN_RELEASE_RETRY_MS = 25;

  function facade() {
    var scope = typeof globalThis !== 'undefined' ? globalThis : null;
    return scope ? scope.__eioSharedMediaDomainFacade || null : null;
  }

  function retainDomainRelease(player, message) {
    player._domainRelease.status = 'retained';
    player._domainReleaseDeferred = true;
    console.warn('[eio] ' + message);
    if (player._domainReleaseRetryTimer != null) return;
    // Bounded retries only give a settling final free a chance to land.
    if (player._domainRelease.attempts >= DOMAIN_RELEASE_RETRY_LIMIT) return;
    player._domainReleaseRetryTimer = setTimeout(function () {
      player._domainReleaseRetryTimer = null;
      releaseOwnershipDomain(player);
    }, DOMAIN_RELEASE_RETRY_MS);
    if (player._domainReleaseRetryTimer && typeof player._domainReleaseRetryTimer.unref === 'function') {
      player._domainReleaseRetryTimer.unref();
    }
  }

  function destroyReleasedDomainDescriptor(player, domain) {
    var api = facade();
    if (!api || typeof api.destroyDomainDescriptor !== 'function') {
      retainDomainRelease(player, 'shared domain destroyDomainDescriptor is missing; control block kept');
      return false;
    }
    try {
      api.destroyDomainDescriptor(domain);
    } catch (error) {
      var code = (error && (error.code || error.message)) || 'descriptor-release-failed';
      player._domainRelease.lastCode = code;
      if (code === 'EIO_DOMAIN_STILL_HELD') {
        retainDomainRelease(player, 'shared domain still holds ownership; descriptor kept');
      } else {
        player._domainRelease.status = 'faulted';
        console.warn('[eio] shared domain descriptor release failed', code);
      }
      return false;
    }
    player._domainRelease.status = 'released';
    player._domainReleaseDeferred = false;
    return true;
  }

  // Final ownership-domain release (review 07/F1): only after every actor of this
  // realm stopped. Each unreleased ~2 MiB table consumes one of the vendor
  // registry's 64 slots. A wedged engine or a retained unregister (bytes or a
  // live, possibly zero-byte record remain) keeps both the entry and the control
  // block intact; it is never destroyed behind live ownership.
  function releaseOwnershipDomain(player) {
    if (player._domainRelease.status === 'released') return true;
    var domain = player._eioOwnershipDomain;
    if (!domain || !player._destroyed || player._engineWedged) return false;
    if (player._teardownsInFlight > 0 || player._pendingEngineExits.size > 0) {
      player._domainReleaseDeferred = true;
      return false;
    }
    var api = facade();
    if (!api || typeof api.unregisterDomain !== 'function') return false;
    player._domainRelease.attempts += 1;
    var unregistered = null;
    try { unregistered = api.unregisterDomain(domain.domainId); }
    catch (error) {
      player._domainRelease.status = 'faulted';
      player._domainRelease.lastCode = (error && (error.code || error.message)) || 'unregister-threw';
      console.warn('[eio] shared domain unregister failed', player._domainRelease.lastCode);
      return false;
    }
    if (!unregistered || unregistered.ok !== true) {
      var code = unregistered && unregistered.code ? unregistered.code : 'EIO_DOMAIN_UNKNOWN';
      player._domainRelease.lastCode = code;
      if (code === 'EIO_DOMAIN_UNKNOWN') {
        // This realm has no entry any more (never registered here, or a retired
        // entry removed after it emptied), so the facade's own byte, counter and
        // all-slot-FREE check decides instead.
        return destroyReleasedDomainDescriptor(player, domain);
      }
      player._domainRelease.status = 'faulted';
      console.warn('[eio] shared domain was not registered at release', code);
      return false;
    }
    if (unregistered.retained === true) {
      retainDomainRelease(player, 'shared media domain retained: ownership records still live; descriptor kept');
      return false;
    }
    return destroyReleasedDomainDescriptor(player, domain);
  }

  function stopIdlePipelines(player) {
    if (!player || !player._destroyed) return Promise.resolve(false);
    if (player.core || player._engineWedged) return Promise.resolve(false);
    if (player._teardownsInFlight > 0 || player._pendingEngineExits.size > 0) return Promise.resolve(false);
    if (player._pipelinesStopped) return Promise.resolve(false);
    // The stop is asynchronous and the latch may only be set on real success.
    // A second idle callback arriving while the first stop is pending shares its
    // outcome instead of issuing a duplicate stop (or seeing a transient latch).
    if (player._pipelinesStopInFlight) return player._pipelinesStopInFlight;
    var scope = typeof globalThis !== 'undefined' ? globalThis : null;
    var Player = scope ? scope.AVPlayer : null;
    if (!Player || typeof Player.stopPipelines !== 'function') return Promise.resolve(false);
    var stopped;
    try { stopped = Player.stopPipelines(); }
    catch (error) {
      console.warn('[eio] stopping idle player pipelines failed', error && (error.message || error));
      return Promise.resolve(false);
    }
    player._pipelinesStopInFlight = Promise.resolve(stopped).then(function () {
      player._pipelinesStopped = true;
      player._pipelinesStopInFlight = null;
      return true;
    }, function (error) {
      // Pipelines stay stoppable; a failed stop must be retryable by the next
      // idle transition instead of leaving a latched "stopped" claim.
      player._pipelinesStopInFlight = null;
      console.warn('[eio] stopping idle player pipelines failed', error && (error.message || error));
      return false;
    });
    return player._pipelinesStopInFlight;
  }

  return {
    DOMAIN_RELEASE_RETRY_LIMIT: DOMAIN_RELEASE_RETRY_LIMIT,
    DOMAIN_RELEASE_RETRY_MS: DOMAIN_RELEASE_RETRY_MS,
    releaseOwnershipDomain: releaseOwnershipDomain,
    retainDomainRelease: retainDomainRelease,
    destroyReleasedDomainDescriptor: destroyReleasedDomainDescriptor,
    stopIdlePipelines: stopIdlePipelines,
  };
});
