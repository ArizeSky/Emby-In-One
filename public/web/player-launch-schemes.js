/*!
 * EIO external player launch schemes (UMD).
 *
 * Exposed as `window.EIOPlayerLaunchSchemes` (or `globalThis` outside a
 * browser) and as `module.exports`. This is the frozen, platform-scoped table
 * of community URL schemes used by the external playback handoff panel:
 *
 *   macOS         IINA, Infuse, MPV
 *   iOS / iPadOS  Infuse, VLC
 *   Windows       PotPlayer, MPV
 *   Linux         MPV (desktop Linux; Android/ChromeOS/Chromecast are "other")
 *   anything else no direct launch (copy the ticket link instead)
 *
 * Only the absolute, already-validated ticket address is passed in. Query-style
 * schemes (`?url=`) and mpv's own `mpv://` protocol encode it exactly once;
 * PotPlayer is told to read the address from the clipboard, which the
 * controller fills with `clipboardText()` first. An unknown scheme id or an unsupported platform yields `null`, so
 * the controller can keep refusing anything outside this table.
 *
 * Platform detection is intentionally tiny and dependency-free: an iPadOS 13+
 * browser sends a desktop "MacIntel" user agent, and only the touch count can
 * tell it apart from a real Mac. This module is a pure helper with no DOM,
 * network, storage or timing access.
 */
(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module !== null && module.exports) {
    module.exports = api;
  }
  if (root && typeof root === 'object') {
    root.EIOPlayerLaunchSchemes = api;
  }
}(
  typeof window !== 'undefined'
    ? window
    : (typeof globalThis !== 'undefined' ? globalThis : (typeof self !== 'undefined' ? self : this)),
  function () {
    'use strict';

    var PLATFORM = Object.freeze({
      IOS: 'ios',
      MACOS: 'macos',
      WINDOWS: 'windows',
      LINUX: 'linux',
      OTHER: 'other'
    });

    function encode(value) {
      return encodeURIComponent(value);
    }

    var SCHEMES = Object.freeze({
      iina: Object.freeze({
        id: 'iina',
        label: 'IINA',
        platforms: Object.freeze([PLATFORM.MACOS]),
        build: function (url) { return 'iina://open?url=' + encode(url); }
      }),
      infuse: Object.freeze({
        id: 'infuse',
        label: 'Infuse',
        platforms: Object.freeze([PLATFORM.MACOS, PLATFORM.IOS]),
        build: function (url) { return 'infuse://x-callback-url/play?url=' + encode(url); }
      }),
      vlc: Object.freeze({
        id: 'vlc',
        label: 'VLC',
        platforms: Object.freeze([PLATFORM.IOS]),
        build: function (url) { return 'vlc-x-callback://x-callback-url/stream?url=' + encode(url); }
      }),
      potplayer: Object.freeze({
        id: 'potplayer',
        label: 'PotPlayer',
        platforms: Object.freeze([PLATFORM.WINDOWS]),
        // The address cannot travel in the link itself. Browsers parse
        // `potplayer://https://host` as host "https" with an empty port and drop
        // the colon (`https//host`), while PotPlayer only strips `potplayer://`
        // and tries to open `potplayer:https://host` as a file name. So the
        // link carries PotPlayer's own `/current /clipboard` switches and the
        // address goes through the clipboard.
        clipboard: function (url) { return 'potplayer://' + url; },
        build: function () { return 'potplayer:///current/clipboard'; }
      }),
      mpv: Object.freeze({
        id: 'mpv',
        label: 'MPV',
        platforms: Object.freeze([PLATFORM.MACOS, PLATFORM.WINDOWS, PLATFORM.LINUX]),
        // mpv's own protocol: it strips `mpv://` and unescapes the rest once
        // (demux_mpv.c, 0.41+). An unencoded URL would lose its colon in the
        // browser, see PotPlayer above.
        build: function (url) { return 'mpv://' + encode(url); }
      })
    });

    // Display order: per platform this yields the vendor-specific player first
    // and MPV last (macOS IINA/Infuse/MPV, iOS Infuse/VLC, Windows PotPlayer/
    // MPV, Linux MPV).
    var ORDER = Object.freeze(['iina', 'infuse', 'vlc', 'potplayer', 'mpv']);

    function isObject(value) {
      return value !== null && typeof value === 'object';
    }

    function listSchemes(platform) {
      var list = [];
      for (var index = 0; index < ORDER.length; index += 1) {
        var scheme = SCHEMES[ORDER[index]];
        if (scheme.platforms.indexOf(platform) === -1) continue;
        list.push(Object.freeze({ id: scheme.id, label: scheme.label }));
      }
      return Object.freeze(list);
    }

    // `absoluteTicketUrl` is the controller-validated same-origin ticket URL.
    // The http(s) shape check keeps a malformed value from being pasted into a
    // raw `scheme://` launch string; callers never pass anything else.
    function resolveScheme(id, platform, absoluteTicketUrl) {
      var scheme = typeof id === 'string' && Object.prototype.hasOwnProperty.call(SCHEMES, id)
        ? SCHEMES[id]
        : null;
      if (!scheme || scheme.platforms.indexOf(platform) === -1) return null;
      if (typeof absoluteTicketUrl !== 'string' || !/^https?:\/\/\S+$/i.test(absoluteTicketUrl)) {
        return null;
      }
      return scheme;
    }

    function buildScheme(id, platform, absoluteTicketUrl) {
      var scheme = resolveScheme(id, platform, absoluteTicketUrl);
      return scheme ? scheme.build(absoluteTicketUrl) : null;
    }

    // Text the clipboard must hold before the launch address is opened, or null
    // when the launch address already carries the media URL.
    function clipboardText(id, platform, absoluteTicketUrl) {
      var scheme = resolveScheme(id, platform, absoluteTicketUrl);
      return scheme && scheme.clipboard ? scheme.clipboard(absoluteTicketUrl) : null;
    }

    // Pure navigator probe kept separate so the UI can be tested with an
    // injected object instead of a real browser. Order matters: iPadOS desktop
    // mode must be checked before the macOS UA pattern, and iPhone/iPad/iPod
    // before the macOS "like Mac OS X" substring.
    function detectPlatform(navigatorLike) {
      var parts = [];
      var platformName = '';
      var maxTouchPoints = 0;
      if (isObject(navigatorLike)) {
        if (typeof navigatorLike.platform === 'string') {
          platformName = navigatorLike.platform;
          parts.push(platformName);
        }
        if (typeof navigatorLike.userAgent === 'string') parts.push(navigatorLike.userAgent);
        if (typeof navigatorLike.vendor === 'string') parts.push(navigatorLike.vendor);
        if (typeof navigatorLike.maxTouchPoints === 'number') maxTouchPoints = navigatorLike.maxTouchPoints;
      }
      if (/mac/i.test(platformName) && maxTouchPoints > 1) return PLATFORM.IOS;
      var probe = parts.join(' ');
      if (/iphone|ipad|ipod/i.test(probe)) return PLATFORM.IOS;
      if (/macintosh|mac os x|macos/i.test(probe)) return PLATFORM.MACOS;
      if (/windows|win32|win64/i.test(probe)) return PLATFORM.WINDOWS;
      // Android, ChromeOS and Chromecast all advertise "Linux"/"X11" in their
      // user agent but cannot open a desktop mpv:// handler: keep them on the
      // copy-only "other" path instead of offering a launch that cannot work.
      if (/\b(android|cros|crkey)\b/i.test(probe)) return PLATFORM.OTHER;
      if (/linux|x11/i.test(probe)) return PLATFORM.LINUX;
      return PLATFORM.OTHER;
    }

    return Object.freeze({
      PLATFORM: PLATFORM,
      SCHEMES: SCHEMES,
      ORDER: ORDER,
      listSchemes: listSchemes,
      buildScheme: buildScheme,
      clipboardText: clipboardText,
      detectPlatform: detectPlatform
    });
  }
));
