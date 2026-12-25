// next-key-ios.test.mjs — iOS never labels its return key "Next" by itself.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { installGlobals, freshViewer, fire, pushSignal } from './stub-dom.mjs';
import { createMockRfb, ENTER } from './mock-rfb.mjs';

installGlobals('ios');

test('iOS keeps return as Enter when another field follows', async () => {
  const { rfb, proxy } = await freshViewer(createMockRfb);
  pushSignal({ editable: true, focusKey: 'a', rect: { x: 0, y: 0, w: 10, h: 10 },
    hints: { tag: 'INPUT', type: 'text', nextField: true }, sync: {} });
  assert.equal(proxy.getAttribute('enterkeyhint'), null);
  fire(proxy, 'beforeinput', { inputType: 'insertLineBreak' });
  assert.deepEqual(rfb.tapped(), [ENTER]);
});
