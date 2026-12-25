/* Emby-In-One shared pipeline and ownership-domain lifecycle. */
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
    player._domainReleased?.();
    player._domainReleased = null;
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

  // The page uses one AVPlayer at a time. Hold the shared pipelines through
  // retries and teardown. Vendor Workers have independent release registries,
  // so the next player may start only after the last generation's Workers exit.
  var pipelineOwner = null;
  var pipelineStop = null;

  async function acquirePipelines(player, generation) {
    if (pipelineStop) await pipelineStop;
    player._checkAlive();
    if (player._engineGeneration !== generation) return;
    if (pipelineOwner && pipelineOwner !== player) {
      var error = new Error('Previous player still owns the shared pipelines');
      error.code = 'EIO_PIPELINES_BUSY';
      throw error;
    }
    pipelineOwner = player;
  }

  function stopIdlePipelines(player) {
    if (pipelineOwner !== player || !player._destroyed || player.core || player._engineWedged ||
        player._teardownsInFlight > 0 || player._pendingEngineExits.size > 0) return Promise.resolve();
    if (!player._eioOwnershipDomain) {
      pipelineOwner = null;
      return Promise.resolve();
    }
    if (pipelineStop) return pipelineStop;
    pipelineStop = Promise.resolve().then(function () {
      return globalThis.AVPlayer.stopPipelines();
    }).then(function () {
      pipelineOwner = null;
      pipelineStop = null;
    }, function (error) {
      // Keep ownership on failure. Only the old player may retry stopping.
      pipelineStop = null;
      throw error;
    });
    return pipelineStop;
  }

  return {
    DOMAIN_RELEASE_RETRY_LIMIT: DOMAIN_RELEASE_RETRY_LIMIT,
    DOMAIN_RELEASE_RETRY_MS: DOMAIN_RELEASE_RETRY_MS,
    releaseOwnershipDomain: releaseOwnershipDomain,
    retainDomainRelease: retainDomainRelease,
    destroyReleasedDomainDescriptor: destroyReleasedDomainDescriptor,
    acquirePipelines: acquirePipelines,
    stopIdlePipelines: stopIdlePipelines,
  };
});
