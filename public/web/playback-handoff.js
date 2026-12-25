/*!
 * EIO external playback handoff controller (UMD).
 *
 * Exposed as `window.EIOPlaybackHandoff` (or `globalThis` outside a browser)
 * and as `module.exports`. This is the browser-side half of plan §A2: the
 * server (server-side work package A1) issues a short-lived, resource-scoped
 * ticket via `POST /eio/handoff/v1/Items/{itemId}` and returns a same-origin
 * `MediaPath`. The controller owns nothing but that ticket's UI state:
 *
 *   - request state machine: idle -> loading -> ready | error, with a single
 *     generation counter. Opening another item/version, closing the panel or
 *     leaving the page bumps the generation and aborts the in-flight request,
 *     so a late response can never replace a newer ticket;
 *   - the issued `MediaPath` is resolved with `new URL(MediaPath, origin)` and
 *     validated (http(s), exact same origin, `/eio/handoff/v1/Media/` prefix,
 *     one non-empty `api_key`, no fragment/userinfo) before it becomes visible;
 *   - the media address is only ever handed to the user or to an allowed
 *     external scheme. This module never fetches it, never reports playback
 *     state, never guesses a position and writes nothing to client storage,
 *     the router, telemetry or logs;
 *   - expiry: `OpenBefore` is the server-side pending-activation deadline, not
 *     the link's final lifetime. It only bounds handing an unopened ticket out
 *     again: past that deadline the UI asks for a fresh link instead of reusing
 *     one whose activation this page cannot observe. Revocation is deliberately
 *     exempt (see the revocation bullet);
 *   - fault number: the injected request function's errors may already carry a
 *     validated `traceId` (app.js `api()` reads X-Eio-Trace-Id); the controller
 *     keeps that field on its own error state instead of dropping it. It is not
 *     rendered here — the player error card owns that presentation;
 *   - revocation: the 201 `LinkId` is an independent opaque handle. `revoke()`
 *     DELETEs exactly that link for this session (pending/success/error), after
 *     which the link is never opened or copied again; a server that does not
 *     return a LinkId keeps the previous open/copy behavior without a revoke
 *     action. The effect starts at the external player's next media request, so
 *     a response already being written is not interrupted;
 *   - copy with a selectable-link fallback, and the frozen multi-client launch
 *     table from `player-launch-schemes.js` (IINA / Infuse / VLC / PotPlayer /
 *     MPV, platform-scoped). PotPlayer takes the absolute media address
 *     as issued; every other scheme encodes it exactly once. A scheme
 *     outside that table is never built or launched.
 *
 * 语义约束（审查 F：已激活的外放链接仍需可撤销）：`OpenBefore` 是 pending TTL，
 * 已激活票据由服务端的活动窗口与 8 小时绝对期限约束，二者不可混用。因此只要
 * 本会话持有已验证的 `LinkId`，撤销就不因 `OpenBefore` 过期而拒绝，最终以服务端
 * 终态为准（204 成功、404 视为已失效/已清理）；`isExpired()` 只用于未打开链接的
 * 提示与过期展示。
 *
 * The module is dependency-injected for tests: `api`, `ref`, platform,
 * location, clipboard, opener and clock can all be replaced.
 */
(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = api;
  }
  if (root && typeof root === 'object') {
    root.EIOPlaybackHandoff = api;
  }
}(
  typeof window !== 'undefined'
    ? window
    : (typeof globalThis !== 'undefined' ? globalThis : (typeof self !== 'undefined' ? self : this)),
  function () {
    'use strict';

    var STATUS = Object.freeze({
      IDLE: 'idle',
      LOADING: 'loading',
      READY: 'ready',
      ERROR: 'error'
    });

    var PLATFORM = Object.freeze({
      IOS: 'ios',
      MACOS: 'macos',
      WINDOWS: 'windows',
      LINUX: 'linux',
      OTHER: 'other'
    });

    // Fixed contract of the A1 server endpoints. The issue call is a POST; the
    // issued media address is a plain GET target that this module never issues
    // itself (the browser or the external player does).
    var ISSUE_PREFIX = '/eio/handoff/v1/Items/';
    var MEDIA_PREFIX = '/eio/handoff/v1/Media/';
    var LINK_PREFIX = '/eio/handoff/v1/Links/';
    var ISSUE_METHOD = 'POST';
    var MEDIA_METHOD = 'GET';
    var REVOKE_METHOD = 'DELETE';

    // The server's LinkId is an opaque random value printed as lowercase hex
    // (16 random bytes in the current backend). Only that frozen shape becomes a
    // revocation handle: anything else is treated as an older server without
    // revocation, so open/copy keep working and no DELETE is attempted.
    var LINK_ID_PATTERN = /^[0-9a-f]{16,128}$/;

    var REVOKE = Object.freeze({
      IDLE: '',
      PENDING: 'pending',
      SUCCESS: 'success',
      ERROR: 'error'
    });

    // Scheme allow-table lives in player-launch-schemes.js (loaded first by
    // web.html, or injected through `deps.launchSchemes` in tests). Without it
    // only copy/refresh/revoke remain available; nothing launches.
    function launchSchemesApi() {
      var scope = typeof window !== 'undefined'
        ? window
        : (typeof globalThis !== 'undefined' ? globalThis : null);
      var api = scope ? scope.EIOPlayerLaunchSchemes : null;
      return api && typeof api.listSchemes === 'function' && typeof api.buildScheme === 'function'
        ? api
        : null;
    }

    function isObject(value) {
      return value !== null && typeof value === 'object';
    }

    function text(value) {
      return typeof value === 'string' ? value : (value == null ? '' : String(value));
    }

    function normalizePlatform(value) {
      var name = text(value).toLowerCase();
      if (!name) return null;
      if (name === 'macos' || name === 'mac' || name === 'darwin' || name === 'osx' || name === 'macintosh') {
        return PLATFORM.MACOS;
      }
      if (name === 'ios' || name === 'ipados' || name === 'iphone' || name === 'ipad') {
        return PLATFORM.IOS;
      }
      if (name === 'windows' || name === 'win' || name === 'win32' || name === 'win64') {
        return PLATFORM.WINDOWS;
      }
      if (name === 'linux' || name === 'x11') return PLATFORM.LINUX;
      return PLATFORM.OTHER;
    }

    // The probe (including iPadOS desktop-UAs) belongs to the shared schemes
    // module; without it no platform is claimed, so no launch entry is shown.
    function detectPlatform(nav) {
      var api = launchSchemesApi();
      return api && typeof api.detectPlatform === 'function'
        ? api.detectPlatform(nav)
        : PLATFORM.OTHER;
    }

    function readOrigin(locationObject) {
      var candidate = isObject(locationObject) ? locationObject : null;
      if (!candidate && typeof location !== 'undefined' && isObject(location)) candidate = location;
      if (!candidate || typeof candidate.origin !== 'string') return '';
      try {
        var parsed = new URL(candidate.origin);
        if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return '';
        return parsed.origin;
      } catch (error) {
        return '';
      }
    }

    function readNavigator(nav) {
      if (nav !== undefined) return nav;
      return typeof navigator !== 'undefined' && isObject(navigator) ? navigator : null;
    }

    // Browsers expose navigator.clipboard on HTTPS and localhost only; a site
    // opened over plain HTTP still copies through a temporary selection.
    function legacyWriteText(value) {
      var area = document.createElement('textarea');
      var focused = document.activeElement;
      area.value = value;
      area.setAttribute('readonly', '');
      area.style.position = 'fixed';
      area.style.opacity = '0';
      document.body.appendChild(area);
      var copied = false;
      try {
        area.select();
        copied = document.execCommand('copy');
      } finally {
        area.remove();
        if (focused && typeof focused.focus === 'function') focused.focus({ preventScroll: true });
      }
      return copied ? Promise.resolve() : Promise.reject(new Error('copy refused'));
    }

    function defaultClipboard(nav) {
      if (nav && isObject(nav.clipboard) && typeof nav.clipboard.writeText === 'function') return nav.clipboard;
      return typeof document !== 'undefined' && typeof document.execCommand === 'function'
        ? { writeText: legacyWriteText }
        : null;
    }

    function defaultOpen(url) {
      // Launching an external scheme is not an application route change: the
      // browser hands the address to the OS and keeps this page where it is.
      if (typeof window !== 'undefined' && isObject(window) && isObject(window.location)
          && typeof window.location.assign === 'function') {
        window.location.assign(url);
      }
    }

    function clockValue(now) {
      var value = typeof now === 'function' ? Number(now()) : NaN;
      return Number.isFinite(value) ? value : Date.now();
    }

    function parseTime(value) {
      if (typeof value !== 'string' || !value) return null;
      var parsed = Date.parse(value);
      return Number.isFinite(parsed) ? parsed : null;
    }

    function formatClock(milliseconds) {
      var date = new Date(milliseconds);
      var pad = function (part) { return part < 10 ? '0' + part : '' + part; };
      return pad(date.getHours()) + ':' + pad(date.getMinutes()) + ':' + pad(date.getSeconds());
    }

    function failed(message) {
      return { ok: false, message: message };
    }

    // Validates the A1 issue response. Returns the absolute GET address or a
    // safe user-facing message; never echoes the raw response, ticket or URL.
    function validateIssueResponse(payload, origin, requestedMediaSourceId) {
      if (!isObject(payload)) return failed('外部播放链接不可用，请稍后重试');
      if (!origin) return failed('当前页面地址不可用，无法生成外部播放链接');
      var mediaPath = typeof payload.MediaPath === 'string' ? payload.MediaPath : '';
      if (!mediaPath) return failed('外部播放链接不可用，请稍后重试');
      // A same-origin path only: protocol-relative (//host), absolute URLs and
      // Windows separators would leave the site's origin or path contract.
      if (mediaPath.charAt(0) !== '/' || mediaPath.charAt(1) === '/' || mediaPath.indexOf('\\') !== -1) {
        return failed('外部播放链接无效：仅接受站内相对地址');
      }
      // Reject dot segments in the raw string: the URL parser resolves them, so
      // a post-parse check would no longer see the traversal spelling.
      if (/%2e/i.test(mediaPath) || mediaPath.indexOf('/../') !== -1 || mediaPath.indexOf('/./') !== -1) {
        return failed('外部播放链接路径无效');
      }
      var url;
      try {
        url = new URL(mediaPath, origin);
      } catch (error) {
        return failed('外部播放链接无效');
      }
      // Method convention: the ticket is a single-file GET target. Anything
      // else (another protocol, credentials, fragment) is not a media address.
      if (url.protocol !== 'http:' && url.protocol !== 'https:') {
        return failed('外部播放链接无效：协议不受支持');
      }
      if (url.origin !== origin) return failed('外部播放链接必须与当前站点同源');
      if (url.username || url.password) return failed('外部播放链接无效');
      if (url.hash) return failed('外部播放链接无效');
      if (url.pathname.indexOf(MEDIA_PREFIX) !== 0) {
        return failed('外部播放链接路径无效');
      }
      // Encoded dot segments would let the string form pass the prefix check
      // while the served path is something else.
      if (/%2e/i.test(url.pathname)) return failed('外部播放链接路径无效');
      var keys = url.searchParams.getAll('api_key');
      if (keys.length !== 1 || !keys[0] || !/\S/.test(keys[0])) {
        return failed('外部播放链接缺少凭据，请重试');
      }
      var echoed = payload.MediaSourceId == null ? null : text(payload.MediaSourceId);
      if (requestedMediaSourceId && echoed && echoed !== requestedMediaSourceId) {
        return failed('外部播放版本与请求不一致，请重试');
      }
      var mediaSourceId = echoed || requestedMediaSourceId || null;
      if (!mediaSourceId) return failed('外部播放未返回可用版本');
      // The revocation handle is validated here, once: an older server returns
      // no LinkId and a future/unknown value is simply not revocable. It is
      // never derived from MediaPath, the ticket or the item id.
      var linkId = typeof payload.LinkId === 'string' && LINK_ID_PATTERN.test(payload.LinkId)
        ? payload.LinkId : '';
      return {
        ok: true,
        absoluteUrl: url.href,
        mediaSourceId: mediaSourceId,
        openBefore: parseTime(payload.OpenBefore),
        linkId: linkId,
        method: MEDIA_METHOD
      };
    }

    function messageForError(error) {
      var status = error && typeof error.status === 'number' ? error.status : 0;
      if (status === 401) return '登录状态已失效，请重新登录';
      if (status === 403) return '当前账号无权使用外部播放';
      if (status === 404) return '外部播放功能不可用（服务端未启用）';
      if (status === 429) return '外部播放占用已满，请稍后重试';
      if (status === 502 || status === 503) return '暂时无法准备外部播放，请稍后重试';
      return '无法生成外部播放链接，请稍后重试';
    }

    // The injected api() already validated the response header; re-check the
    // frozen shape here so this module never displays or forwards anything else.
    function requestTraceId(value) {
      if (typeof value !== 'string' || !value) return '';
      var scope = typeof window !== 'undefined'
        ? window
        : (typeof globalThis !== 'undefined' ? globalThis : null);
      var trace = scope ? scope.EIORequestTrace : null;
      if (!trace || typeof trace.normalize !== 'function') return '';
      return trace.normalize(value);
    }

    // Revoke failures never echo a server body. A 404 is terminal here: the link
    // is unknown to this session already (expired, pruned or another session's),
    // so retrying cannot make it revocable again.
    function messageForRevokeError(error) {
      var status = error && typeof error.status === 'number' ? error.status : 0;
      if (status === 401) return '登录状态已失效，请重新登录后再撤销';
      if (status === 403) return '当前账号无权撤销该链接';
      if (status === 429 || status >= 500) return '暂时无法撤销链接，请稍后重试';
      return '无法撤销链接，请稍后重试';
    }

    /**
     * @param {{
     *   api: Function,
     *   ref?: Function,
     *   computed?: Function,
     *   platform?: string,
     *   navigator?: Object,
     *   location?: Object,
     *   clipboard?: Object|null,
     *   open?: Function,
     *   now?: Function,
     *   getAccountKey?: Function
     * }} deps
     */
    function create(deps) {
      if (!isObject(deps) || typeof deps.api !== 'function') {
        throw new TypeError('EIOPlaybackHandoff.create requires an api() function');
      }
      var api = deps.api;
      var refFactory = typeof deps.ref === 'function' ? deps.ref : function (value) { return { value: value }; };
      var origin = readOrigin(deps.location);
      var nav = readNavigator(deps.navigator);
      var platform = normalizePlatform(deps.platform) || detectPlatform(nav);
      var launchSchemes = isObject(deps.launchSchemes) ? deps.launchSchemes : launchSchemesApi();
      var clipboard = deps.clipboard !== undefined ? deps.clipboard : defaultClipboard(nav);
      var opener = typeof deps.open === 'function' ? deps.open : defaultOpen;
      var now = typeof deps.now === 'function' ? deps.now : Date.now;
      var getAccountKey = typeof deps.getAccountKey === 'function' ? deps.getAccountKey : function () { return ''; };

      var state = {
        status: refFactory(STATUS.IDLE),
        panel: refFactory(null),            // null | 'detail' | 'player'
        error: refFactory(''),
        guidance: refFactory(''),
        link: refFactory(''),
        itemId: refFactory(null),
        mediaSourceId: refFactory(null),
        openBefore: refFactory(null),
        linkId: refFactory(''),             // validated revocation handle, '' if none
        revokeState: refFactory(REVOKE.IDLE), // '' | pending | success | error
        revokeError: refFactory(''),
        traceId: refFactory(''),            // preserved server fault number, '' if none
        copyState: refFactory(''),          // '' | 'copied' | 'unavailable'
        notice: refFactory(''),
        launchedScheme: refFactory('')
      };

      var disposed = false;
      var generation = 0;
      var abortController = null;
      var revokeController = null;
      var pendingContext = null;            // { itemId, mediaSourceId, panel }
      var issuedMethod = MEDIA_METHOD;

      // Every new link generation (issue/refresh/close/error) drops the previous
      // link's handle and any revoke UI binding: a late revoke response can then
      // never mark the newer link as revoked.
      function clearLink() {
        cancelRevoke();
        state.link.value = '';
        state.openBefore.value = null;
        state.linkId.value = '';
        state.revokeState.value = REVOKE.IDLE;
        state.revokeError.value = '';
        state.traceId.value = '';
        state.copyState.value = '';
        state.launchedScheme.value = '';
        issuedMethod = MEDIA_METHOD;
      }

      function clearNotice() { state.notice.value = ''; }

      function cancelRequest() {
        if (abortController) {
          try { abortController.abort(); } catch (error) { /* already aborted */ }
          abortController = null;
        }
      }

      function cancelRevoke() {
        if (revokeController) {
          try { revokeController.abort(); } catch (error) { /* already aborted */ }
          revokeController = null;
        }
      }

      function revokedLink() { return state.revokeState.value === REVOKE.SUCCESS; }

      function setStatus(status) { state.status.value = status; }

      function applyError(message, traceId) {
        cancelRequest();
        clearLink();
        state.error.value = message;
        state.traceId.value = requestTraceId(traceId);
        state.guidance.value = '';
        setStatus(STATUS.ERROR);
      }

      // `OpenBefore` 只是「首次打开期限」（pending TTL）。本页不会去取流，无法
      // 确认外部播放器是否已经激活票据，所以超过该期限后只把链接当作未打开的
      // 票据，不再分发并要求刷新；已激活链接的真实期限由服务端活跃窗口与绝对
      // 期限决定。撤销不能使用本判断，否则首次打开期限过后就无法停用仍在活动
      // 的链接（审查 F）。
      function isExpired() {
        var deadline = state.openBefore.value;
        if (deadline == null) return false;
        return clockValue(now) >= deadline;
      }

      function allowedSchemes() {
        return launchSchemes && typeof launchSchemes.listSchemes === 'function'
          ? launchSchemes.listSchemes(platform)
          : [];
      }

      function buildSchemeUrl(schemeId) {
        if (state.status.value !== STATUS.READY || !state.link.value) return '';
        // 未打开的链接过了首次打开期限就不再构造唤起地址；这只影响分发，不影响撤销。
        if (revokedLink() || isExpired()) return '';
        if (!launchSchemes || typeof launchSchemes.buildScheme !== 'function') return '';
        return launchSchemes.buildScheme(schemeId, platform, state.link.value) || '';
      }

      function issue(context) {
        cancelRequest();
        var requestGeneration = ++generation;
        var accountKey = text(getAccountKey());
        var mediaSourceId = context.mediaSourceId || null;
        pendingContext = {
          itemId: context.itemId,
          mediaSourceId: mediaSourceId,
          panel: context.panel
        };
        state.itemId.value = context.itemId;
        state.mediaSourceId.value = mediaSourceId;
        state.error.value = '';
        state.guidance.value = '';
        clearNotice();
        // A new context never keeps showing the previous version's address.
        clearLink();
        setStatus(STATUS.LOADING);

        var controller = typeof AbortController === 'function' ? new AbortController() : null;
        abortController = controller;
        var body = mediaSourceId ? { MediaSourceId: mediaSourceId } : {};
        var request;
        try {
          request = api(ISSUE_PREFIX + encodeURIComponent(context.itemId), {
            method: ISSUE_METHOD,
            body: JSON.stringify(body),
            signal: controller ? controller.signal : undefined
          });
        } catch (error) {
          if (requestGeneration !== generation) return Promise.resolve();
          applyError(messageForError(error), error && error.traceId);
          return Promise.resolve();
        }
        return Promise.resolve(request).then(function (payload) {
          if (disposed || requestGeneration !== generation) return;
          abortController = null;
          // The account must be the same one the request was issued for: a
          // login switch mid-flight cannot surface the old account's ticket.
          if (text(getAccountKey()) !== accountKey) {
            applyError('登录账号已变化，请重新打开外部播放器');
            return;
          }
          var validated = validateIssueResponse(payload, origin, mediaSourceId);
          if (!validated.ok) {
            applyError(validated.message);
            return;
          }
          state.link.value = validated.absoluteUrl;
          state.mediaSourceId.value = validated.mediaSourceId;
          state.openBefore.value = validated.openBefore;
          state.linkId.value = validated.linkId;
          state.revokeState.value = REVOKE.IDLE;
          state.revokeError.value = '';
          issuedMethod = validated.method;
          state.copyState.value = '';
          state.notice.value = '';
          setStatus(STATUS.READY);
        }, function (error) {
          if (disposed || requestGeneration !== generation) return;
          abortController = null;
          if (error && error.name === 'AbortError') return;
          applyError(messageForError(error), error && error.traceId);
        });
      }

      /**
       * Opens the panel for one context and requests a ticket. A context
       * without an explicit item (series container, nothing playing) only
       * shows guidance and never issues a ticket.
       */
      function open(context) {
        if (disposed) return Promise.resolve();
        var source = isObject(context) ? context : {};
        var panel = source.panel === 'detail' ? 'detail' : 'player';
        var itemId = text(source.itemId);
        var mediaSourceId = text(source.mediaSourceId) || null;
        var guidance = typeof source.guidance === 'string' ? source.guidance : '';
        cancelRequest();
        generation += 1;
        pendingContext = null;
        clearLink();
        clearNotice();
        state.panel.value = panel;
        state.error.value = '';
        state.guidance.value = '';
        state.itemId.value = itemId || null;
        state.mediaSourceId.value = mediaSourceId;
        if (!itemId) {
          setStatus(STATUS.IDLE);
          state.guidance.value = guidance || '当前没有可用的播放内容';
          return Promise.resolve();
        }
        if (guidance) state.guidance.value = guidance;
        return issue({
          itemId: itemId,
          mediaSourceId: mediaSourceId,
          panel: panel
        });
      }

      /** Re-requests the ticket for the context already on screen. */
      function refresh() {
        if (disposed || !pendingContext) return Promise.resolve();
        return issue(pendingContext);
      }

      function close() {
        generation += 1;
        cancelRequest();
        pendingContext = null;
        state.panel.value = null;
        state.status.value = STATUS.IDLE;
        state.error.value = '';
        state.guidance.value = '';
        state.notice.value = '';
        state.itemId.value = null;
        state.mediaSourceId.value = null;
        clearLink();
      }

      function dispose() {
        if (disposed) return;
        close();
        disposed = true;
      }

      function copyLink() {
        if (state.status.value !== STATUS.READY || !state.link.value) {
          return Promise.resolve('idle');
        }
        if (revokedLink()) {
          state.notice.value = '链接已撤销，请刷新获取新链接';
          return Promise.resolve('revoked');
        }
        if (isExpired()) {
          // 超过首次打开期限的链接按未打开的票据处理：提示刷新，不复制。
          state.notice.value = '首次打开期限已过期，请先刷新再复制';
          state.copyState.value = '';
          return Promise.resolve('expired');
        }
        var target = state.link.value;
        if (!isObject(clipboard) || typeof clipboard.writeText !== 'function') {
          state.copyState.value = 'unavailable';
          state.notice.value = '当前浏览器不允许自动复制，请手动全选下方链接';
          return Promise.resolve('unavailable');
        }
        var copied;
        try {
          copied = clipboard.writeText(target);
        } catch (error) {
          state.copyState.value = 'unavailable';
          state.notice.value = '复制失败，请手动全选下方链接';
          return Promise.resolve('unavailable');
        }
        return Promise.resolve(copied).then(function () {
          state.copyState.value = 'copied';
          state.notice.value = '链接已复制';
          return 'copied';
        }, function () {
          state.copyState.value = 'unavailable';
          state.notice.value = '复制失败，请手动全选下方链接';
          return 'unavailable';
        });
      }

      function launch(schemeId, url, notice) {
        try {
          opener(url);
        } catch (error) {
          state.notice.value = '无法唤起外部播放器，请改为复制链接';
          return false;
        }
        state.launchedScheme.value = schemeId;
        state.notice.value = notice;
        return true;
      }

      // The player reads the address from the clipboard, so it is only launched
      // once the copy succeeded and the panel still shows that same link.
      function launchThroughClipboard(schemeId, url, content) {
        var target = state.link.value;
        var refused = function () {
          if (state.link.value !== target) return false;
          state.notice.value = '浏览器不允许写入剪贴板，无法唤起；请手动复制下方链接到播放器中打开';
          return false;
        };
        if (!isObject(clipboard) || typeof clipboard.writeText !== 'function') return refused();
        var copied;
        try {
          copied = clipboard.writeText(content);
        } catch (error) {
          return refused();
        }
        return Promise.resolve(copied).then(function () {
          if (state.link.value !== target || revokedLink()) return false;
          state.copyState.value = '';
          return launch(schemeId, url, '已请求唤起外部播放器，播放地址通过剪贴板传递；网页不会上报外部播放进度');
        }, refused);
      }

      /**
       * Launches one allowed external scheme; returns whether it was launched,
       * as a promise when the address has to go through the clipboard first.
       */
      function openWith(schemeId) {
        if (state.status.value !== STATUS.READY || !state.link.value) return false;
        if (revokedLink()) {
          state.notice.value = '链接已撤销，请刷新获取新链接';
          return false;
        }
        if (isExpired()) {
          // 同上：这里只拒绝分发未打开且已过首次打开期限的链接，不影响撤销。
          state.notice.value = '首次打开期限已过期，请先刷新再打开';
          return false;
        }
        var url = buildSchemeUrl(schemeId);
        if (!url) return false;
        var content = typeof launchSchemes.clipboardText === 'function'
          ? launchSchemes.clipboardText(schemeId, platform, state.link.value)
          : null;
        if (content) return launchThroughClipboard(schemeId, url, content);
        return launch(schemeId, url, '已请求唤起外部播放器；网页不会上报外部播放进度');
      }

      function applyRevokeFailure(message, requestGeneration, targetLinkId) {
        if (disposed || requestGeneration !== generation || state.linkId.value !== targetLinkId) {
          return Promise.resolve('discarded');
        }
        revokeController = null;
        state.revokeState.value = REVOKE.ERROR;
        state.revokeError.value = message;
        state.notice.value = '';
        return Promise.resolve('error');
      }

      /**
       * 撤销当前展示的链接。只有本会话持有已验证的 LinkId 时才提供（旧服务器
       * 不返回 LinkId；404 传统语义保持）。
       *
       * 撤销不读取 OpenBefore：它只是未打开链接的 pending 期限，已激活链接在
       * 服务端按活跃窗口与 8 小时绝对期限继续有效，只有服务端知道终态。因此首次
       * 打开期限过后仍必须能停用仍在活动的链接（审查 F）。服务端 404 表示链接已
       * 不可识别/已清理/属于其他会话，按终态处理为已失效；pending/success/error
       * 是仅有的可见状态；被更新代次或新链接取代的响应一律丢弃。
       */
      function revoke() {
        if (disposed) return Promise.resolve('unavailable');
        if (state.revokeState.value === REVOKE.SUCCESS) return Promise.resolve('revoked');
        if (state.revokeState.value === REVOKE.PENDING) return Promise.resolve('pending');
        if (state.status.value !== STATUS.READY || !state.link.value) return Promise.resolve('idle');
        if (!state.linkId.value) return Promise.resolve('unavailable');
        var accountKey = text(getAccountKey());
        var targetLinkId = state.linkId.value;
        var requestGeneration = generation;
        cancelRevoke();
        var controller = typeof AbortController === 'function' ? new AbortController() : null;
        revokeController = controller;
        state.revokeState.value = REVOKE.PENDING;
        state.revokeError.value = '';
        state.notice.value = '';
        var request;
        try {
          request = api(LINK_PREFIX + encodeURIComponent(targetLinkId), {
            method: REVOKE_METHOD,
            signal: controller ? controller.signal : undefined
          });
        } catch (error) {
          return applyRevokeFailure(messageForRevokeError(error), requestGeneration, targetLinkId);
        }
        return Promise.resolve(request).then(function () {
          if (disposed || requestGeneration !== generation || state.linkId.value !== targetLinkId) {
            return 'discarded';
          }
          revokeController = null;
          if (text(getAccountKey()) !== accountKey) {
            // The revoke was sent for the previous account; never mark the new
            // session's link as revoked.
            return applyRevokeFailure('登录账号已变化，请重新登录后再撤销', requestGeneration, targetLinkId);
          }
          state.revokeState.value = REVOKE.SUCCESS;
          state.revokeError.value = '';
          state.notice.value = '已撤销：外部播放器从下一次取流请求起将失败，已开始的传输会在当前响应结束时停止';
          return REVOKE.SUCCESS;
        }, function (error) {
          if (disposed || requestGeneration !== generation || state.linkId.value !== targetLinkId) {
            return 'discarded';
          }
          if (error && error.name === 'AbortError') return 'aborted';
          // A 404 means the link is already beyond this session (expired,
          // pruned or revoked elsewhere): show it as revoked instead of
          // offering a retry that can never succeed.
          if (error && error.status === 404) {
            revokeController = null;
            state.revokeState.value = REVOKE.SUCCESS;
            state.revokeError.value = '';
            state.notice.value = '链接已失效（可能已过期或已被撤销）';
            return REVOKE.SUCCESS;
          }
          return applyRevokeFailure(messageForRevokeError(error), requestGeneration, targetLinkId);
        });
      }

      var controller = {
        get status() { return state.status.value; },
        get panel() { return state.panel.value; },
        get error() { return state.error.value; },
        get guidance() { return state.guidance.value; },
        get link() { return state.link.value; },
        get itemId() { return state.itemId.value; },
        get mediaSourceId() { return state.mediaSourceId.value; },
        get openBefore() { return state.openBefore.value; },
        get linkId() { return state.linkId.value; },
        // 是否提供撤销只看本会话是否持有已验证的 LinkId，与 OpenBefore 无关：
        // 已激活链接可能早已超过首次打开期限，但仍在服务端活跃窗口内有效。
        get revocable() {
          return state.status.value === STATUS.READY && !!state.linkId.value
            && state.revokeState.value !== REVOKE.SUCCESS;
        },
        get revoked() { return revokedLink(); },
        get revokeState() { return state.revokeState.value; },
        get revokePending() { return state.revokeState.value === REVOKE.PENDING; },
        get revokeLabel() {
          if (state.revokeState.value === REVOKE.PENDING) return '撤销中…';
          if (state.revokeState.value === REVOKE.SUCCESS) return '已撤销';
          if (state.revokeState.value === REVOKE.ERROR) return '重试撤销';
          return '撤销链接';
        },
        get revokeError() { return state.revokeError.value; },
        get traceId() { return state.traceId.value; },
        get expired() { return isExpired(); },
        get expiryText() {
          if (state.openBefore.value == null) return '';
          // 明确这是首次打开期限而不是链接的最终有效期，避免用户误以为已激活
          // 链接在此时刻必然失效（撤销仍可用）。
          return '首次打开期限 ' + formatClock(state.openBefore.value)
            + '（仅未打开的链接需在此前使用；已激活链接按服务端活跃窗口续期）';
        },
        get platform() { return platform; },
        get schemes() { return allowedSchemes(); },
        get copyState() { return state.copyState.value; },
        get copyLabel() {
          if (state.copyState.value === 'copied') return '已复制';
          if (state.copyState.value === 'unavailable') return '请手动复制';
          return '复制链接';
        },
        get notice() { return state.notice.value; },
        get mediaMethod() { return issuedMethod; },
        buildOpenUrl: buildSchemeUrl,
        open: open,
        refresh: refresh,
        close: close,
        copyLink: copyLink,
        openWith: openWith,
        revoke: revoke,
        dispose: dispose
      };
      return Object.freeze(controller);
    }

    return Object.freeze({
      create: create,
      STATUS: STATUS,
      PLATFORM: PLATFORM,
      detectPlatform: detectPlatform,
      issuePrefix: ISSUE_PREFIX,
      mediaPrefix: MEDIA_PREFIX,
      linkPrefix: LINK_PREFIX,
      issueMethod: ISSUE_METHOD,
      mediaMethod: MEDIA_METHOD,
      revokeMethod: REVOKE_METHOD,
      REVOKE: REVOKE
    });
  }
));
