// next-key.test.mjs — Android "Next": the label and what the key sends.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { installGlobals, freshViewer, fire, pushSignal, advanceClock } from './stub-dom.mjs';
import { createMockRfb, ENTER, TAB } from './mock-rfb.mjs';

installGlobals('android-input');

const RECT = { x: 0, y: 0, w: 10, h: 10 };
const focus = (focusKey, hints) => pushSignal({ editable: true, focusKey, rect: RECT,
  hints: { tag: 'INPUT', type: 'text', ...hints }, sync: {} });
const enter = (proxy) => fire(proxy, 'keydown', { key: 'Enter', keyCode: 13 });

test('a field with another after it shows Next and moves on', async () => {
  const { rfb, proxy } = await freshViewer(createMockRfb);
  focus('a', { type: 'email', nextField: true });
  assert.equal(proxy.getAttribute('enterkeyhint'), 'next');
  enter(proxy);
  assert.deepEqual(rfb.tapped(), [TAB]);
});

test('the last or only field still submits', async () => {
  const { rfb, proxy } = await freshViewer(createMockRfb);
  focus('a', {});
  assert.equal(proxy.getAttribute('enterkeyhint'), null);
  enter(proxy);
  assert.deepEqual(rfb.tapped(), [ENTER]);
});

test('the site hint, a search box and a textarea keep their own key', async () => {
  const { rfb, proxy } = await freshViewer(createMockRfb);
  for (const [hints, label] of [
    [{ enterKeyHint: 'go' }, 'go'], [{ type: 'search' }, 'search'], [{ tag: 'TEXTAREA' }, null],
  ]) {
    rfb.clearKeys();
    focus('f' + label, { nextField: true, ...hints });
    assert.equal(proxy.getAttribute('enterkeyhint'), label);
    enter(proxy);
    assert.deepEqual(rfb.tapped(), [ENTER]);
  }
});

test('a double press moves one field, not two', async () => {
  const { rfb, proxy } = await freshViewer(createMockRfb);
  focus('a', { nextField: true });
  enter(proxy); enter(proxy);
  assert.deepEqual(rfb.tapped(), [TAB]);
});

test('Enter typed before the new field is reported submits instead of tabbing past it', async () => {
  const { rfb, proxy } = await freshViewer(createMockRfb);
  focus('a', { nextField: true });
  enter(proxy);
  advanceClock(900);
  enter(proxy);
  assert.deepEqual(rfb.tapped(), [TAB, ENTER]);
});

test('each new field gets its own Next, then the last one submits', async () => {
  const { rfb, proxy } = await freshViewer(createMockRfb);
  focus('a', { nextField: true }); enter(proxy);
  focus('b', { nextField: true }); enter(proxy);
  focus('c', {}); enter(proxy);
  assert.deepEqual(rfb.tapped(), [TAB, TAB, ENTER]);
});

test('a form that changes under the label falls back to Enter', async () => {
  const { rfb, proxy } = await freshViewer(createMockRfb);
  focus('a', { nextField: true });
  focus('a', {});
  enter(proxy);
  assert.deepEqual(rfb.tapped(), [ENTER]);
});
