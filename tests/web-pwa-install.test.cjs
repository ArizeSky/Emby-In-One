'use strict';
/* J install increment: pwa-install.js behaviour and the web.html/manifest
 * wiring. No browser is available in this environment, so the script is loaded
 * in a VM with a minimal document/window: the tests pin the observable contract
 * (capture beforeinstallprompt, prompt() from the button, hide on appinstalled
 * and display-mode standalone, no dead entry where the browser has no event)
 * and that no credential/storage is touched. */
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const ROOT = path.join(__dirname, '..');
const INSTALL_SRC = fs.readFileSync(path.join(ROOT, 'public', 'web', 'pwa-install.js'), 'utf8');
const WEB_HTML = fs.readFileSync(path.join(ROOT, 'public', 'web', 'web.html'), 'utf8');
const MANIFEST = JSON.parse(fs.readFileSync(path.join(ROOT, 'public', 'web', 'manifest.webmanifest'), 'utf8'));

function makeMedia(matches) {
  return {
    matches,
    handlers: [],
    addEventListener(type, fn) { this.handlers.push(fn); },
    set(value) { this.matches = value; this.handlers.forEach(fn => fn()); },
  };
}

function makeInstall(options = {}) {
  const windowListeners = new Map();
  const documentListeners = new Map();
  const classes = new Set();
  const storageCalls = [];
  const media = options.media || makeMedia(false);
  const context = {
    console, Promise,
    matchMedia: () => media,
    document: {
      documentElement: {
        classList: {
          add(name) { classes.add(name); },
          remove(name) { classes.delete(name); },
          contains(name) { return classes.has(name); },
        },
      },
      addEventListener(type, fn, capture) { documentListeners.set(type, { fn, capture }); },
    },
    localStorage: {
      getItem() { storageCalls.push('getItem'); return null; },
      setItem() { storageCalls.push('setItem'); },
      removeItem() { storageCalls.push('removeItem'); },
    },
    addEventListener(type, fn) { windowListeners.set(type, fn); },
  };
  context.window = context;
  vm.createContext(context);
  vm.runInContext(INSTALL_SRC, context);

  const fire = (type, event = {}) => {
    const handler = windowListeners.get(type);
    assert.ok(handler, `no ${type} listener was registered`);
    handler(event);
  };
  const click = target => {
    const entry = documentListeners.get('click');
    assert.ok(entry, 'no click listener was registered');
    const event = { target, prevented: false, stopped: false };
    event.preventDefault = () => { event.prevented = true; };
    event.stopPropagation = () => { event.stopped = true; };
    entry.fn(event);
    return event;
  };
  return { context, classes, storageCalls, media, fire, click };
}

function installButton() {
  const button = {
    closest(selector) { return selector === '[data-eio-install]' ? button : null; },
  };
  return button;
}

function unrelatedTarget() {
  return { closest() { return null; } };
}

test('install: no entry is shown before the browser offers an install prompt', () => {
  const install = makeInstall();
  assert.equal(install.classes.has('eio-pwa-installable'), false);
  const button = installButton();
  const event = install.click(button);
  assert.equal(event.prevented, true, 'the delegated click must not bubble into menu handlers');
  assert.equal(event.stopped, true);
  assert.equal(install.storageCalls.length, 0);
});

test('install: beforeinstallprompt is captured and replayed by the button once', () => {
  const install = makeInstall();
  const promptEvent = { prevented: false, prompts: 0, userChoice: Promise.resolve({ outcome: 'dismissed' }) };
  promptEvent.preventDefault = () => { promptEvent.prevented = true; };
  promptEvent.prompt = () => { promptEvent.prompts++; };

  install.fire('beforeinstallprompt', promptEvent);
  assert.equal(promptEvent.prevented, true, 'the default prompt must be deferred to the entry');
  assert.equal(install.classes.has('eio-pwa-installable'), true);

  install.click(installButton());
  assert.equal(promptEvent.prompts, 1);
  assert.equal(install.classes.has('eio-pwa-installable'), false, 'the entry hides after the prompt is used');

  install.click(installButton());
  assert.equal(promptEvent.prompts, 1, 'a captured event can only be prompted once');
  assert.equal(install.storageCalls.length, 0, 'the install entry must not persist anything');
});

test('install: appinstalled hides the entry even if a stale prompt arrives', () => {
  const install = makeInstall();
  const promptEvent = { preventDefault() {}, prompt() {} };
  install.fire('beforeinstallprompt', promptEvent);
  assert.equal(install.classes.has('eio-pwa-installable'), true);

  install.fire('appinstalled', {});
  assert.equal(install.classes.has('eio-pwa-installable'), false);

  install.fire('beforeinstallprompt', promptEvent);
  assert.equal(install.classes.has('eio-pwa-installable'), false, 'an installed app is not installable again');
});

test('install: display-mode standalone hides the entry and mode changes re-evaluate it', () => {
  const media = makeMedia(true);
  const install = makeInstall({ media });
  const promptEvent = { preventDefault() {}, prompt() {} };

  install.fire('beforeinstallprompt', promptEvent);
  assert.equal(install.classes.has('eio-pwa-installable'), false, 'an already installed app shows no entry');

  media.set(false);
  assert.equal(install.classes.has('eio-pwa-installable'), true, 'leaving standalone re-enables the captured prompt');

  media.set(true);
  assert.equal(install.classes.has('eio-pwa-installable'), false);
});

test('install: unrelated clicks do not prompt', () => {
  const install = makeInstall();
  const promptEvent = { prevented: false, prompts: 0 };
  promptEvent.preventDefault = () => { promptEvent.prevented = true; };
  promptEvent.prompt = () => { promptEvent.prompts++; };
  install.fire('beforeinstallprompt', promptEvent);

  const event = install.click(unrelatedTarget());
  assert.equal(event.prevented, false);
  assert.equal(promptEvent.prompts, 0);
});

test('manifest: id/scope/start_url stay under /web/ and every icon is a real file', () => {
  assert.equal(MANIFEST.id, '/web/');
  assert.equal(MANIFEST.scope, '/web/');
  assert.equal(MANIFEST.start_url, '/web/');
  assert.equal(MANIFEST.display, 'standalone');
  assert.match(MANIFEST.name, /\S/);
  assert.match(MANIFEST.short_name, /\S/);
  assert.match(MANIFEST.theme_color, /^#[0-9a-f]{6}$/i);
  assert.match(MANIFEST.background_color, /^#[0-9a-f]{6}$/i);

  const seen = new Set();
  for (const icon of MANIFEST.icons) {
    assert.equal(icon.type, 'image/png');
    assert.match(icon.src, /^\/web\/web\/icons\/[^/]+\.png$/);
    const file = path.join(ROOT, 'public', 'web', 'icons', path.basename(icon.src));
    const bytes = fs.readFileSync(file);
    assert.equal(bytes.subarray(0, 8).toString('hex'), '89504e470d0a1a0a', `${icon.src} is not a PNG`);
    const [width, height] = icon.sizes.split('x').map(Number);
    assert.equal(bytes.readUInt32BE(16), width);
    assert.equal(bytes.readUInt32BE(20), height);
    seen.add(`${icon.sizes}:${icon.purpose}`);
  }
  for (const want of ['192x192:any', '512x512:any', '192x192:maskable', '512x512:maskable']) {
    assert.ok(seen.has(want), `manifest is missing the ${want} icon`);
  }
});

test('web.html: manifest link, install style, buttons and script are wired', () => {
  const head = WEB_HTML.slice(0, WEB_HTML.indexOf('</head>'));
  assert.match(head, /<link rel="manifest" href="\/web\/manifest\.webmanifest">/);

  const cssAt = WEB_HTML.indexOf('/web/web/pwa-install.css?v=v1.4.4-rc6');
  const styleAt = WEB_HTML.indexOf('<link rel="stylesheet"');
  assert.ok(cssAt > styleAt, 'pwa-install.css must load after the first stylesheet');
  assert.equal((WEB_HTML.match(/data-eio-install/g) || []).length, 2, 'topbar and mobile menu entries');

  const scriptTag = '<script src="/web/web/pwa-install.js?v=v1.4.4-rc6"></script>';
  const scriptAt = WEB_HTML.indexOf(scriptTag);
  const appAt = WEB_HTML.indexOf('/web/web/app.js');
  assert.ok(scriptAt > 0, 'pwa-install.js must be loaded');
  assert.ok(appAt > scriptAt, 'pwa-install.js must load before the app boots');
});
