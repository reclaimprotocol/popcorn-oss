// A dead pixel stream is replaced; a slow, busy, still or frozen one is not.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
globalThis.location = { search: '', pathname: '/', host: 'x', protocol: 'http:' };
globalThis.document = { hidden: false };
globalThis.window = globalThis;
const { createLiveness, answerWaitMs } = await import('../liveness.js');

// rtt: answer delay in ms, or null for a black hole.
function rig(rtt) {
  const s = { t: 0, rtt, asks: 0, deaths: [], hidden: false, inbox: [] };
  class Rfb { constructor() { this._sock = { _websocket: { onmessage() {} } }; } }
  Rfb.messages = { fbUpdateRequest(sock, incremental, x, y, w, h) {
    assert.deepEqual([incremental, x, y, w, h], [false, 0, 0, 1, 1]);
    s.asks++;
    if (s.rtt !== null) s.inbox.push({ at: s.t + s.rtt, sock });
  } };
  s.rfb = new Rfb();
  s.live = createLiveness({ getRfb: () => s.rfb, now: () => s.t, isHidden: () => s.hidden,
    onDead: () => { s.deaths.push(s.t); s.rfb = new Rfb(); } });
  s.receive = () => s.rfb._sock._websocket.onmessage({ data: new ArrayBuffer(1) });
  s.run = (ms, each) => { for (const end = s.t + ms; s.t < end;) {
    s.t += 100;
    for (const m of s.inbox.filter((x) => x.at <= s.t)) { s.inbox = s.inbox.filter((x) => x !== m); m.sock._websocket.onmessage({}); }
    if (each) each();
    if (s.t % 500 === 0) s.live.tick();
  } };
  return s;
}

test('the wait scales with the measured round trip', () => {
  assert.equal(answerWaitMs(0), 8000);
  assert.equal(answerWaitMs(50), 5000);
  assert.equal(answerWaitMs(800), 6200);
  assert.equal(answerWaitMs(60000), 20000);
});

test('a still page on a healthy slow link is asked, answers, and is never replaced', () => {
  for (const rtt of [20, 800, 3000]) {
    const s = rig(rtt); s.run(300000);
    assert.ok(s.asks > 20); assert.deepEqual(s.deaths, []);
  }
});

test('a silent black hole is replaced within 10 s, sooner after a network hint', () => {
  const s = rig(50); s.run(30000); s.rtt = null; s.inbox = [];
  const from = s.t; s.run(10000);
  assert.equal(s.deaths.length, 1); assert.ok(s.deaths[0] - from <= 9000, String(s.deaths[0] - from));
  const h = rig(50); h.run(30000); h.rtt = null; h.inbox = []; h.live.hint();
  const at = h.t; h.run(10000); assert.ok(h.deaths[0] - at <= 6500, String(h.deaths[0] - at));
});

test('bytes of a large frame count as an answer even when the answer itself is stuck behind it', () => {
  const s = rig(60000); let n = 0;
  s.run(60000, () => { if (++n % 40 === 0) s.receive(); }); // one chunk every 4 s
  assert.deepEqual(s.deaths, []);
});

test('a frozen or hidden page is asked again instead of being judged on time it did not run', () => {
  const s = rig(50); s.run(10000); s.rtt = 400; s.run(3500);
  s.t += 120000; s.live.tick(); assert.deepEqual(s.deaths, []);
  s.run(5000); assert.deepEqual(s.deaths, []);
  const h = rig(null); h.hidden = true; h.run(60000); assert.equal(h.asks, 0); assert.deepEqual(h.deaths, []);
});

test('replacing the connection backs off when it does not help', () => {
  const s = rig(null); s.run(120000);
  const gaps = s.deaths.slice(1).map((t, i) => t - s.deaths[i]);
  assert.ok(gaps[0] >= 16000 && s.deaths.length <= 7, JSON.stringify(s.deaths));
});

// kbd side channels: a dead OPEN socket is replaced at once, not after its close handshake.
test('viewer replaces every channel and skips the close handshake', () => {
  const viewer = readFileSync(new URL('../../viewer.js', import.meta.url), 'utf8');
  const start = viewer.indexOf('const liveness = createLiveness({'), end = viewer.indexOf('liveness.start();', start);
  assert.ok(start > 0 && end > start);
  const calls = [];
  const deps = new Function('createLiveness', 'window', 'rfb', 'connected', 'reconnect', viewer.slice(start, end) + 'return liveness;')(
    (d) => d, { PopcornKbd: { linkDead: () => calls.push('side') } }, { _fail: () => calls.push('rfb') }, true, true);
  deps.onDead();
  assert.deepEqual(calls, ['side', 'rfb']);
  assert.match(viewer, /if \(connected\) \{ liveness\.hint\(\); return; \}/);
});
