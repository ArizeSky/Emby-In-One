/* Emby-in-One Web client — PWA install entry (J).
 *
 * Shows the browser's own install flow only where the browser offers one.
 * Chromium fires beforeinstallprompt once the manifest satisfies its
 * installability checks. That event is captured here and replayed from a user
 * click on the install entry, which is the only time browsers accept prompt().
 * Safari and Firefox never fire the event and have no scriptable install call,
 * so this module shows no button there instead of a control that could not
 * install anything.
 *
 * The visible state lives on <html> (class eio-pwa-installable) rather than on
 * the buttons: Vue owns the topbar and mobile menu DOM, so a re-render can
 * replace the buttons at any moment. CSS keys off the root class and the click
 * is handled by delegation, which keeps the entry working across re-renders.
 * The buttons live in the markup so the entry sits beside the user menu (and
 * in the mobile menu, where the desktop topbar is hidden).
 *
 * Nothing is persisted: the deferred prompt is memory-only and is dropped once
 * it has been used, the user dismisses it, or the app is installed. No token,
 * account or other credential is read or written.
 */
(function () {
  'use strict';

  var INSTALLABLE_CLASS = 'eio-pwa-installable';
  var BUTTON_SELECTOR = '[data-eio-install]';
  var root = document.documentElement;
  var deferredPrompt = null;
  var installed = false;

  function standaloneQuery() {
    if (typeof window.matchMedia !== 'function') return null;
    try {
      return window.matchMedia('(display-mode: standalone)');
    } catch (e) {
      return null;
    }
  }

  var standalone = standaloneQuery();

  function isStandalone() {
    return standalone != null && standalone.matches === true;
  }

  function update() {
    if (installed || isStandalone() || !deferredPrompt) {
      root.classList.remove(INSTALLABLE_CLASS);
      return;
    }
    root.classList.add(INSTALLABLE_CLASS);
  }

  if (standalone) {
    var onDisplayModeChange = function () { update(); };
    if (typeof standalone.addEventListener === 'function') {
      standalone.addEventListener('change', onDisplayModeChange);
    } else if (typeof standalone.addListener === 'function') {
      // Older WebKit exposes only the deprecated listener API.
      standalone.addListener(onDisplayModeChange);
    }
  }

  window.addEventListener('beforeinstallprompt', function (event) {
    // The browser would otherwise fire its own prompt at a moment of its
    // choosing; keep it for the button instead.
    event.preventDefault();
    deferredPrompt = event;
    update();
  });

  window.addEventListener('appinstalled', function () {
    installed = true;
    deferredPrompt = null;
    update();
  });

  function promptInstall() {
    if (!deferredPrompt) return;
    var prompt = deferredPrompt;
    deferredPrompt = null; // a captured event can be prompted once
    update();
    try {
      prompt.prompt();
      if (prompt.userChoice && typeof prompt.userChoice.then === 'function') {
        prompt.userChoice.then(function () {
          // A dismissed prompt leaves the app uninstalled. Do not re-show here:
          // the browser fires beforeinstallprompt again if it still considers
          // the app installable, and that event re-enables the entry.
          update();
        }, function () { update(); });
      }
    } catch (e) {
      // An engine can reject a stale or already-consumed event. Keep the capture
      // and re-enable the entry instead of hiding it until the next page load;
      // a browser that really cannot prompt will simply reject it again.
      deferredPrompt = prompt;
      update();
    }
  }

  // Delegated capture-phase click: works for buttons Vue mounts later and
  // keeps the click away from surrounding menu handlers.
  document.addEventListener('click', function (event) {
    var target = event.target;
    if (!target || typeof target.closest !== 'function') return;
    var button = target.closest(BUTTON_SELECTOR);
    if (!button) return;
    event.preventDefault();
    event.stopPropagation();
    promptInstall();
  }, true);

  update();
})();
