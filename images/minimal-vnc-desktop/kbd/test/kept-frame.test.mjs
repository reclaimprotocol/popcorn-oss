// The last picture stays up across a reconnect and input aimed at it is swallowed.
import { test, beforeEach } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

let clock = 0, timers = [], handlers = {};
function node(tag) {
  return { tag, style: {}, children: [], parent: null, width: 0, height: 0, drawn: null,
    setAttribute() {}, get firstChild() { return this.children[0] || null; },
    appendChild(c) { c.parent = this; this.children.push(c); return c; },
    remove() { if (this.parent) this.parent.children = this.parent.children.filter((c) => c !== this); this.parent = null; },
    contains(t) { return t === this || this.children.some((c) => c.contains(t)); },
    getContext() { return { drawImage: (src) => { this.drawn = src; } }; } };
}
const body = node('body');
globalThis.location = { search: '', pathname: '/', host: 'x', protocol: 'http:' };
let cover = false;
globalThis.document = { body, createElement: node, getElementById: (id) => (id === '__pcn_cover' && cover ? {} : null) };
globalThis.window = { addEventListener: (type, fn) => { handlers[type] = fn; }, location: globalThis.location };
globalThis.window.window = globalThis.window; globalThis.window.top = globalThis.window;
globalThis.setTimeout = (fn, ms) => { timers.push({ fn, at: clock + ms }); return timers.at(-1); };
globalThis.clearTimeout = (t) => { timers = timers.filter((x) => x !== t); };
const advance = (ms) => { clock += ms; for (const t of timers.filter((x) => x.at <= clock)) { clearTimeout(t); t.fn(); } };

const { createKeptFrame, KEEP_MAX_MS } = await import('../kept-frame.js');

function setup() {
  body.children = []; timers = []; handlers = {}; clock = 0;
  const canvas = { width: 390, height: 844, getBoundingClientRect: () => ({ left: 3, top: -20, width: 780, height: 1688 }) };
  const screen = { canvas, querySelector() { return this.canvas; }, contains(t) { return t === this.canvas; } };
  return { canvas, screen, keep: createKeptFrame({ screen, now: () => clock }) };
}
const shown = () => body.children.find((c) => c.id === 'kept-frame');
function fire(type, target) {
  let stopped = 0, prevented = 0;
  handlers[type]({ target, cancelable: true, stopImmediatePropagation: () => stopped++, preventDefault: () => prevented++ });
  return stopped === 1 && prevented === 1;
}

test('the picture stays exactly where it was, dimmed, and goes when fresh pixels arrive', () => {
  const { keep, canvas } = setup();
  keep.capture();
  const copy = shown().firstChild;
  assert.equal(copy.drawn, canvas);
  assert.match(copy.style.cssText, /opacity:\.7;left:3px;top:-20px;width:780px;height:1688px/);
  keep.release('first-frame');
  assert.equal(shown(), undefined);
  assert.equal(copy.width, 0, 'pixels are released');
});

test('the picture outlasts the opaque resize cover of the new connection, within a limit', () => {
  const { keep } = setup();
  cover = true; keep.capture(); keep.release('first-frame');
  for (let i = 0; i < 20; i++) advance(50);
  assert.ok(shown());
  cover = false; advance(50);
  assert.equal(shown(), undefined);
  cover = true; keep.capture(); keep.release('first-frame');
  for (let i = 0; i < 121; i++) advance(50);
  assert.equal(shown(), undefined, 'a stuck cover cannot block taps for ever');
  cover = false;
});

test('taps on the old picture, stream and keyboard proxy are blocked; viewer controls are not', () => {
  const { keep, canvas } = setup();
  assert.equal(fire('touchstart', canvas), false, 'nothing is blocked without a kept picture');
  keep.capture();
  for (const type of ['touchstart', 'touchend', 'mousedown', 'click', 'wheel']) {
    assert.ok(fire(type, shown()), type);
    assert.ok(fire(type, canvas), type + ' on the new, not yet painted canvas');
  }
  assert.ok(fire('touchstart', { classList: { contains: (c) => c === 'mobile-proxy-input' } }));
  assert.equal(fire('click', { classList: { contains: () => false } }), false);
  keep.drop('x');
  assert.equal(fire('touchstart', canvas), false);
});

test('a flapping reconnect keeps the first picture and its deadline', () => {
  const { keep, screen, canvas } = setup();
  keep.capture();
  advance(20000);
  screen.canvas = { ...canvas };
  keep.capture();
  assert.equal(shown().firstChild.drawn, canvas);
  assert.equal(keep.remainingMs(), KEEP_MAX_MS - 20000);
  advance(10000);
  assert.equal(shown(), undefined, 'an unreachable session does not keep its last picture');
  assert.equal(keep.remainingMs(), 0);
});

test('no canvas or an empty one keeps nothing', () => {
  const { keep, screen } = setup();
  screen.canvas = null; keep.capture();
  screen.canvas = { width: 0, height: 0 }; keep.capture();
  assert.equal(shown(), undefined);
});

// Viewer boundary: when to capture and when a connection counts as painted.
const source = readFileSync(new URL('../../viewer.js', import.meta.url), 'utf8');
function viewer({ reconnect = true } = {}) {
  const start = source.indexOf('function installKeptFrame(instance) {'), end = source.indexOf('function markFirstPaint', start);
  assert.ok(start >= 0 && end > start, 'viewer keeps the frame');
  const log = [];
  const api = new Function('keptFrame', 'window', 'reconnect', `let rfb, connected = false, intentionalDisconnect = false, rfbConnection = 0;
    ${source.slice(start, end)}
    return { install: installKeptFrame, notePainted, connect(i) { rfb = i; connected = true; rfbConnection++; }, down() { connected = false; }, end() { intentionalDisconnect = true; } };`)(
    { capture: () => log.push('capture'), release: (r) => log.push('release ' + r) }, { setTimeout: globalThis.setTimeout }, reconnect);
  const make = () => { const i = { _disconnect: () => log.push('detach'), _handleDataRect: () => true, _framebufferUpdate: () => true }; api.install(i); return i; };
  return { api, log, make };
}

test('captured before noVNC detaches the canvas, only from a painted connection that will reconnect', () => {
  const { api, log, make } = viewer();
  const a = make(); api.connect(a);
  a._disconnect(); assert.deepEqual(log.splice(0), ['detach'], 'never painted');
  api.connect(a); api.notePainted(2, 'first-frame'); log.length = 0;
  a._disconnect(); assert.deepEqual(log.splice(0), ['capture', 'detach']);
  api.end(); a._disconnect(); assert.deepEqual(log.splice(0), ['detach'], 'the session ended');
  const off = viewer({ reconnect: false }); const b = off.make(); off.api.connect(b); off.api.notePainted(1, 'x'); off.log.length = 0;
  b._disconnect(); assert.deepEqual(off.log, ['detach']);
});

test('a page the first-frame check cannot see still counts as painted, but a size-only update does not', () => {
  const { api, log, make } = viewer(); timers = []; clock = 0;
  const a = make(); api.connect(a);
  a._framebufferUpdate(); advance(5000); assert.deepEqual(log, []);
  a._handleDataRect(); a._framebufferUpdate(); assert.deepEqual(log, []);
  advance(1000); assert.deepEqual(log, ['release update']);
});

test('the embedder learns how long the picture stays, and a final disconnect drops it', () => {
  assert.match(source, /if \(!willReconnect\) keptFrame\.drop\('ended'\)/);
  assert.match(source, /'POPCORN_DISCONNECT', \{[^}]*keptFrameMs: keptFrame\.remainingMs\(\)/);
});
