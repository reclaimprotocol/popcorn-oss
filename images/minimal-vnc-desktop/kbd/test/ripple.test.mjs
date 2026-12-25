// ripple.test.mjs — the local tap highlight: shown for a tap, never for a scroll,
// and visible on a white page.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { installGlobals, createdElements } from './stub-dom.mjs';

installGlobals('ios', { search: '?magnify=1' });
globalThis.requestAnimationFrame = globalThis.requestAnimationFrame || ((fn) => setTimeout(fn, 0));
const { pressTapRipple, moveTapRipple, releaseTapRipple, cancelTapRipple,
        PRESS_DELAY_MS, PRESS_SLOP_PX } = await import('../ripple.js');

const ripples = () => createdElements.filter((e) => /border-radius:50%/.test(e.style.cssText || ''));
const wait = (ms) => new Promise((r) => setTimeout(r, ms));
const count = async (fn) => { const n = ripples().length; await fn(); return ripples().length - n; };

test('a quick tap shows one ripple, on release', async () => {
  assert.equal(await count(async () => {
    pressTapRipple(50, 60); releaseTapRipple(); await wait(PRESS_DELAY_MS + 30);
  }), 1);
});

test('a held press shows one ripple without waiting for release', async () => {
  assert.equal(await count(async () => {
    pressTapRipple(50, 60); await wait(PRESS_DELAY_MS + 30);
  }), 1);
  assert.equal(await count(() => releaseTapRipple()), 0, 'release does not repeat it');
});

test('a scroll or a cancelled touch shows none', async () => {
  assert.equal(await count(async () => {
    pressTapRipple(50, 60); moveTapRipple(50, 60 - PRESS_SLOP_PX - 1); releaseTapRipple();
    pressTapRipple(50, 60); cancelTapRipple(); await wait(PRESS_DELAY_MS + 30);
  }), 0);
});

test('a finger wobble inside the slop is still a tap', async () => {
  assert.equal(await count(() => {
    pressTapRipple(50, 60); moveTapRipple(50 + PRESS_SLOP_PX, 60); releaseTapRipple();
  }), 1);
});

test('the fill is darker than white and lighter than black', () => {
  const [, r, g, b, a] = ripples()[0].style.cssText.match(/rgba\((\d+),(\d+),(\d+),([.\d]+)\)/).map(Number);
  for (const c of [r, g, b]) assert.ok(c * a > 30 && 255 - (255 * (1 - a) + c * a) > 30);
});
