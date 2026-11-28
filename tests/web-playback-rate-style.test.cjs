'use strict';
/**
 * Static markup/style contract for the player playback-rate trigger.
 *
 * This file only reads web.html and ui.css. It does not render, run a browser,
 * emulate layout, compute styles or measure contrast, so it is not browser
 * evidence and must not be described as such. Logic and app wiring stay in
 * tests/web-playback-rate-ui.test.cjs and tests/web-playback-rate-app.test.cjs.
 */
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const HTML_PATH = path.join(__dirname, '..', 'public', 'web', 'web.html');
const html = fs.readFileSync(HTML_PATH, 'utf8');

const RATE_TRIGGER_PATTERN = /<button\b[^>]*\baria-label="播放倍速"[^>]*>[\s\S]*?<\/button>/g;

function triggerElement() {
  const openers = html.match(/<button\b[^>]*\baria-label="播放倍速"[^>]*>/g) || [];
  assert.equal(openers.length, 1, 'exactly one rate trigger button is selectable by ARIA label');
  const elements = html.match(RATE_TRIGGER_PATTERN) || [];
  assert.equal(elements.length, 1, 'the rate trigger button is a complete, unambiguous element');
  return elements[0];
}

function triggerTag() {
  const tag = triggerElement().match(/^<button\b[^>]*>/);
  assert.ok(tag, 'the rate trigger opening tag exists');
  return tag[0];
}

function triggerContent() {
  const element = triggerElement();
  const opening = element.match(/^<button\b[^>]*>/);
  assert.ok(opening, 'the rate trigger opening tag exists');
  const content = element.slice(opening[0].length, -'</button>'.length);
  assert.ok(content.trim(), 'the rate trigger carries its label body');
  return content;
}

test('web.html: the rate trigger is a player text button, not a page .eio-btn', () => {
  const trigger = triggerTag();
  assert.match(trigger, /class="eio-play-btn eio-play-text-btn"/);
  assert.match(trigger, /type="button"/);
  assert.doesNotMatch(trigger, /eio-btn-sm/, 'the light page small-button class is gone');
  assert.doesNotMatch(trigger, /\beio-btn\b/, 'the page button class is gone');
});

test('web.html: disabled, busy, ARIA, click and label expressions are preserved', () => {
  const trigger = triggerTag();
  const content = triggerContent();
  // The room lock (execution ticket I2) prefixes the ordinary disabled chain: a
  // watch-party member must not change the room timeline rate locally.
  assert.match(trigger, /:disabled="roomTransportLocked \|\| !playerAlive \|\| ratePending \|\| playerUI\.busy \|\| trackBusy"/);
  assert.match(trigger, /aria-label="播放倍速"/);
  assert.match(trigger, /aria-haspopup="menu"/);
  assert.match(trigger, /aria-controls="eio-menu-rate"/);
  assert.match(trigger, /:aria-expanded="playerUI\.isMenuOpen\('rate'\) \? 'true' : 'false'"/);
  assert.match(trigger, /@click="playerUI\.toggleMenu\('rate'\)"/);
  // Pending, unconfirmed and confirmed labels stay byte-for-byte identical.
  assert.match(content, /ratePending \? '设置中…' : rateError \? '倍速未确认' : \('倍速 ' \+ playbackRate \+ '×'\)/);
});

test('web.html: the ARIA-selected rate trigger is the player text button that owns the rate menu', () => {
  const element = triggerElement();
  assert.match(element, /^<button\b/);
  assert.match(element, /class="eio-play-btn eio-play-text-btn"/);
  assert.match(element, /aria-controls="eio-menu-rate"/);
  assert.match(element, /<\/button>$/);
  assert.ok(triggerContent().includes('playbackRate'), 'the label body belongs to the rate trigger');
});

test('web.html: the player scope and the five literal rates are unchanged', () => {
  assert.match(html, /<div[^>]*v-if="navPage==='player'"[^>]*class="eio-player"/);
  assert.match(html, /v-for="rate in \[0\.5, 1, 1\.25, 1\.5, 2\]"/);
  assert.match(html, /@click="selectPlaybackRate\(rate\)"/);
  assert.match(html, /:aria-pressed="!rateError && !ratePending && rate === playbackRate \? 'true' : 'false'"/);
  assert.match(html, /v-if="!rateError && !ratePending && rate === playbackRate">✓/);
  assert.match(html, /id="eio-menu-rate" role="menu" aria-label="播放倍速"/);
});
