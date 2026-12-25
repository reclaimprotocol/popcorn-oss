// enter-ec.test.mjs — Enter on the EditContext path must not delete what was typed.
//
// Event shapes CAPTURED on an Android 16 emulator, Chrome 133, Gboard. On a field
// whose key is a newline, one press of it is: keydown 'Unidentified' (229), an EMPTY
// textupdate, then keydown 'Enter' (13): 1ms apart when idle, more on a busy phone. The remote page used to
// receive Enter and, 90ms later, a Backspace nobody pressed.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { setTimeout as sleep } from 'node:timers/promises';
import { installGlobals, freshViewer, fire, fireEC, pushSignal } from './stub-dom.mjs';
import { createMockRfb, keysymsFor, BS } from './mock-rfb.mjs';

installGlobals('android-ec');

const ENTER = 0xff0d;
const RECT = { x: 0, y: 0, w: 10, h: 10 };
const PAST_DEFER_MS = 150; // the deferred backspace fires at 90ms

async function setup(tag) {
  const { proxy, rfb } = await freshViewer(createMockRfb);
  pushSignal({ editable: true, focusKey: 'f1', rect: RECT,
    hints: { tag, type: tag === 'INPUT' ? 'text' : '' }, sync: { sensitive: false, len: 0 } });
  rfb.clearKeys();
  return { proxy, rfb };
}
function unidentified(proxy, text, timeStamp) {
  fire(proxy, 'keydown', { key: 'Unidentified', keyCode: 229, timeStamp });
  proxy.editContext.text = text;
  fireEC(proxy.editContext, 'textupdate', { text, updateRangeStart: 0, updateRangeEnd: 0 });
}
function gboardEnter(proxy, t, gap = 1) {
  unidentified(proxy, '', t);
  fire(proxy, 'keydown', { key: 'Enter', keyCode: 13, timeStamp: t + gap });
}

for (const tag of ['INPUT', 'TEXTAREA']) {
  test(`Gboard Enter sends no Backspace (${tag})`, async () => {
    const { proxy, rfb } = await setup(tag);
    unidentified(proxy, 'h', 1000);
    unidentified(proxy, 'e', 1100);
    gboardEnter(proxy, 1200);
    await sleep(PAST_DEFER_MS);
    assert.deepEqual(rfb.tapped(), [...keysymsFor('he'), ENTER]);
  });

  test(`a real Backspace right after Enter still deletes (${tag})`, async () => {
    const { proxy, rfb } = await setup(tag);
    unidentified(proxy, 'h', 1000);
    gboardEnter(proxy, 1100);
    fire(proxy, 'keydown', { key: 'Backspace', keyCode: 8, timeStamp: 1150 });
    await sleep(PAST_DEFER_MS);
    assert.deepEqual(rfb.tapped(), [...keysymsFor('h'), ENTER, BS]);
  });
}

test('an ambiguous delete right after Enter still deletes', async () => {
  const { proxy, rfb } = await setup('TEXTAREA');
  gboardEnter(proxy, 1000);
  unidentified(proxy, '', 1060);
  await sleep(PAST_DEFER_MS);
  assert.deepEqual(rfb.tapped(), [ENTER, BS]);
});

test('a busy phone that splits the two halves of Enter loses nothing', async () => {
  // Seen on the emulator: the halves arrived far enough apart that a time limit
  // took the first one for a delete and submitted a shortened username.
  const { proxy, rfb } = await setup('INPUT');
  unidentified(proxy, 'h', 1000);
  gboardEnter(proxy, 1100, 60);
  await sleep(PAST_DEFER_MS);
  assert.deepEqual(rfb.tapped(), [...keysymsFor('h'), ENTER]);
});

test('a real Backspace key still pending at Enter goes out once, ahead of it', async () => {
  const { proxy, rfb } = await setup('INPUT');
  proxy.editContext.text = 'he'; // the IME still holds the word
  fire(proxy, 'keydown', { key: 'Backspace', keyCode: 8 });
  fire(proxy, 'keydown', { key: 'Enter', keyCode: 13 });
  await sleep(PAST_DEFER_MS);
  assert.deepEqual(rfb.tapped(), [BS, ENTER]);
});

test('a keydown-only delete with no Enter still reaches the remote', async () => {
  const { proxy, rfb } = await setup('INPUT');
  unidentified(proxy, '', 1000);
  await sleep(PAST_DEFER_MS);
  assert.deepEqual(rfb.tapped(), [BS]);
});
