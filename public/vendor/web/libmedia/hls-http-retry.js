"use strict";
(self.webpackChunkAVPlayer=self.webpackChunkAVPlayer||[]).push([[90215],{
90215:(module,exports,__webpack_require__)=>{
/*! Bounded HLS HTTP retry: Retry-After aware 429/503 backoff, terminal 401/403. */
(function (root, factory) {
  'use strict';
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = factory();
  } else {
    root.EIOHlsHttpRetry = factory();
  }
})(typeof globalThis !== 'undefined' ? globalThis : this, function () {
  'use strict';

  var DEFAULT_MAX_RETRIES = 3;
  var DEFAULT_BUDGET_MS = 15000;
  var BASE_DELAY_MS = 500;
  var MAX_DELAY_MS = 8000;
  var MAX_RETRIEVABLE = 8;
  var MAX_BUDGET_MS = 120000;
  var RETRYABLE = { 429: true, 503: true };
  var TERMINAL = { 401: true, 403: true };

  function now() {
    return typeof performance === 'object' && performance && typeof performance.now === 'function'
      ? performance.now() : Date.now();
  }

  function abortError() {
    if (typeof DOMException === 'function') return new DOMException('HLS request cancelled', 'AbortError');
    var error = new Error('HLS request cancelled');
    error.name = 'AbortError';
    return error;
  }

  /**
   * RFC 9110 Retry-After: delta-seconds or an HTTP-date. Returns milliseconds
   * from `reference` (defaults to the wall clock, which HTTP-dates require), or
   * null when the value is absent/malformed. A past date means "retry now".
   */
  function parseRetryAfterMs(value, reference) {
    if (typeof value !== 'string') return null;
    var text = value.trim();
    if (!text || text.length > 128) return null;
    if (/^[0-9]+$/.test(text)) {
      var seconds = Number(text);
      return Number.isFinite(seconds) ? seconds * 1000 : null;
    }
    var at = Date.parse(text);
    if (!Number.isFinite(at)) return null;
    var from = typeof reference === 'number' && Number.isFinite(reference) ? reference : Date.now();
    return Math.max(0, at - from);
  }

  function httpError(kind, status, retryAfterMs) {
    // Status only: the URL, headers and response body never enter the error.
    var error = new Error('HLS HTTP ' + (status || 'network') + ' (' + kind + ')');
    error.name = 'HlsHttpError';
    error.kind = kind;
    error.status = status || 0;
    error.retryable = false;
    error.hlsTerminal = true;
    if (typeof retryAfterMs === 'number') error.retryAfterMs = retryAfterMs;
    return error;
  }

  /** Abortable timer: a cancelled request must not keep a backoff timer alive. */
  function delay(ms, signal) {
    var waitMs = Math.max(0, Number(ms) || 0);
    return new Promise(function (resolve, reject) {
      if (signal && signal.aborted) {
        reject(abortError());
        return;
      }
      var timer = setTimeout(function () {
        finish();
        resolve();
      }, waitMs);
      function onAbort() {
        clearTimeout(timer);
        finish();
        reject(abortError());
      }
      function finish() {
        if (signal) signal.removeEventListener('abort', onAbort);
      }
      if (signal) signal.addEventListener('abort', onAbort, { once: true });
    });
  }

  function discard(response) {
    if (!response || !response.body || typeof response.body.cancel !== 'function') return Promise.resolve();
    try {
      return Promise.resolve(response.body.cancel()).catch(function () {});
    } catch (error) {
      return Promise.resolve();
    }
  }

  /**
   * @param {string} url
   * @param {RequestInit} [init]
   * @param {{signal?: AbortSignal, maxRetries?: number, budgetMs?: number}} [options]
   * @returns {Promise<Response>} resolves a response the caller may consume;
   *   429/503 honour Retry-After, other 5xx and transport failures use bounded
   *   exponential backoff inside `budgetMs`, 401/403 reject once without retry,
   *   and an abort rejects immediately with an AbortError.
   */
  function fetchWithRetry(url, init, options) {
    var settings = options || {};
    var signal = settings.signal || null;
    var maxRetries = Number.isSafeInteger(settings.maxRetries) && settings.maxRetries >= 0
      ? Math.min(settings.maxRetries, MAX_RETRIEVABLE) : DEFAULT_MAX_RETRIES;
    var budgetMs = Number.isFinite(settings.budgetMs) && settings.budgetMs > 0
      ? Math.min(settings.budgetMs, MAX_BUDGET_MS) : DEFAULT_BUDGET_MS;
    var startedAt = now();
    var retries = 0;
    var request = {};
    if (init) {
      for (var key in init) {
        if (Object.prototype.hasOwnProperty.call(init, key)) request[key] = init[key];
      }
    }
    if (signal) request.signal = signal;

    function remaining() {
      return budgetMs - (now() - startedAt);
    }

    function retry(response, status, cause) {
      var retryAfter = null;
      // Retry-After is defined for throttling; a stray header on another 5xx
      // must not stretch the bounded backoff beyond its budget.
      if ((status === 429 || status === 503) && response && response.headers
        && typeof response.headers.get === 'function') {
        retryAfter = parseRetryAfterMs(response.headers.get('Retry-After'));
      }
      var waitMs = retryAfter == null
        ? Math.min(BASE_DELAY_MS * Math.pow(2, retries), MAX_DELAY_MS) : retryAfter;
      if (retries >= maxRetries || waitMs > remaining()) {
        return discard(response).then(function () {
          var error = httpError(status ? 'exhausted' : 'network', status, retryAfter);
          if (cause) error.cause = cause;
          throw error;
        });
      }
      retries += 1;
      return discard(response).then(function () { return delay(waitMs, signal); }).then(attempt);
    }

    function attempt() {
      if (signal && signal.aborted) return Promise.reject(abortError());
      return fetch(url, request).then(function (response) {
        var status = response.status;
        if (TERMINAL[status]) {
          return discard(response).then(function () { throw httpError('terminal', status); });
        }
        if (RETRYABLE[status] || (status >= 500 && status <= 599)) return retry(response, status, null);
        return response;
      }, function (error) {
        if (error && error.name === 'AbortError') throw error;
        return retry(null, 0, error);
      });
    }

    return attempt();
  }

  return Object.freeze({
    fetchWithRetry: fetchWithRetry,
    parseRetryAfterMs: parseRetryAfterMs,
    delay: delay,
    DEFAULT_MAX_RETRIES: DEFAULT_MAX_RETRIES,
    DEFAULT_BUDGET_MS: DEFAULT_BUDGET_MS,
  });
});
}}]);
