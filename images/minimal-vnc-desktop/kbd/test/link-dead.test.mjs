// linkDead(): the keyboard and touch sockets still say OPEN on a dead link, and their
// close handshake can never finish. They must be replaced without waiting for it.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { installGlobals, freshViewer } from './stub-dom.mjs';
import { createMockRfb } from './mock-rfb.mjs';
installGlobals('ios', { search: '?magnify=1' });
test('both side channels are redialled at once and old callbacks are ignored', async () => {
  const Real = globalThis.WebSocket, made = [];
  globalThis.WebSocket = new Proxy(Real, { construct(T, args) { const s = new T(...args); made.push(s); s.path = String(args[0]).replace(/.*\//, ''); return s; } });
  await freshViewer(createMockRfb);
  for (const s of made) { s.readyState = 1; s.close = function () { this.closed = true; this.readyState = 2; }; s.onopen?.(); }
  const before = made.length;
  assert.deepEqual(made.map((s) => s.path).sort(), ['input', 'kbd']);
  globalThis.window.PopcornKbd.linkDead();
  assert.ok(made.slice(0, before).every((s) => s.closed && !s.onclose));
  assert.deepEqual(made.slice(before).map((s) => s.path).sort(), ['input', 'kbd']);
});
