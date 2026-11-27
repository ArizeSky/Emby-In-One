/*!
 * EIO request fault number (UMD).
 *
 * `internal/backend/middleware.go: loggingMiddleware` stamps every response with
 * `X-Eio-Trace-Id`, a locally generated, non-authorizing correlation id. It is
 * 24 lowercase hex characters (12 random bytes). When the server's own random
 * source fails, the header value is the literal `unavailable`, which must never
 * be shown or copied as if it were a real number.
 *
 * This module is the only place that turns a Fetch Response into a displayable
 * fault number, and its rules are deliberately narrow:
 *   - only the exact `X-Eio-Trace-Id` header is read;
 *   - the value must be exactly 24 lowercase hex characters;
 *   - a missing header, a non-string value, a header getter that throws and the
 *     `unavailable` sentinel all normalize to '' — the error card then keeps its
 *     generic message and shows no copy action;
 *   - nothing is generated client-side: the number is only useful when it
 *     matches a server log entry, so a made-up id would be worse than none.
 *
 * Exposed as `window.EIORequestTrace` (or `globalThis` outside a browser) and as
 * `module.exports`, the same UMD style as the other web modules. It has no
 * dependencies and never touches storage, routing, the DOM, the network or logs.
 */
(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = api;
  }
  if (root && typeof root === 'object') {
    root.EIORequestTrace = api;
  }
}(
  typeof window !== 'undefined'
    ? window
    : (typeof globalThis !== 'undefined' ? globalThis : (typeof self !== 'undefined' ? self : this)),
  function () {
    'use strict';

    var HEADER = 'X-Eio-Trace-Id';
    // Frozen server format: 12 random bytes printed as lowercase hex.
    var TRACE_PATTERN = /^[0-9a-f]{24}$/;

    /** Returns the frozen server id, or '' for anything that is not one. */
    function normalize(value) {
      return typeof value === 'string' && TRACE_PATTERN.test(value) ? value : '';
    }

    /**
     * Reads the fault number of one Fetch Response. Never throws: a Response-like
     * object without headers, a headers.get that throws and an exotic value all
     * degrade to '' so an error card can always render.
     */
    function extract(response) {
      if (!response || typeof response !== 'object') return '';
      var headers = response.headers;
      if (!headers || typeof headers.get !== 'function') return '';
      try {
        return normalize(headers.get(HEADER));
      } catch (error) {
        return '';
      }
    }

    return Object.freeze({
      HEADER: HEADER,
      normalize: normalize,
      extract: extract
    });
  }
));
