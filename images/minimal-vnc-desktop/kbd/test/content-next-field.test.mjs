// content-next-field.test.mjs — when content.js says another field follows.
// nextFieldFollows is lifted out of the shipped file and run on a stub element list.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { CONTENT_SRC } from './content-offset.mjs';

const from = CONTENT_SRC.indexOf('const TAB_STOPS');
const to = CONTENT_SRC.indexOf('function isEditable(');
assert.ok(from > 0 && to > from, 'content.js defines nextFieldFollows');
const types = CONTENT_SRC.match(/const KEYBOARD_INPUT_TYPES = new Set\(\[[^\]]*\]\);/)[0];

const FORM = {};
function node(tag, o = {}) {
  const n = {
    tagName: tag.toUpperCase(), type: tag === 'input' ? 'text' : undefined, form: FORM,
    tabIndex: tag === 'div' ? -1 : 0, readOnly: false, shadowRoot: null, w: 100, ...o,
    matches: (sel) => (sel === ':disabled' ? !!o.disabled : tag !== 'div'),
    closest: (sel) => ((sel.includes('aria-hidden') && o.ariaHidden) || (sel === '[inert]' && o.inert) ? {} : null),
    getClientRects: () => (o.hidden ? [] : [1]),
    getBoundingClientRect: () => ({ width: n.w, height: 20 }),
  };
  return n;
}
function follows(...list) {
  const document = {
    querySelectorAll: () => list,
    createTreeWalker: () => ({
      currentNode: null,
      nextNode() { return (this.currentNode = list[list.indexOf(this.currentNode) + 1] || null); },
    }),
  };
  for (const n of list) n.getRootNode = () => document;
  return new Function('document', 'getComputedStyle', types + CONTENT_SRC.slice(from, to) + 'return nextFieldFollows;')(
    document, () => ({ visibility: 'visible' }))(list[0]);
}
const input = (o) => node('input', o);

test('the next text field or select of the form counts', () => {
  assert.equal(follows(input(), node('div'), input({ type: 'password' })), true);
  assert.equal(follows(input(), node('select')), true);
});

test('a single field, or the last before the submit button, does not', () => {
  assert.equal(follows(input()), false);
  assert.equal(follows(input(), node('button'), input()), false);
});

test('fields the user cannot reach leave Enter alone', () => {
  for (const o of [{ hidden: true }, { tabIndex: -1 }, { disabled: true }, { inert: true },
    { ariaHidden: true }, { w: 1 }, { readOnly: true }, { type: 'checkbox' }]) {
    assert.equal(follows(input(), input(o)), false, JSON.stringify(o));
  }
});

test('skipped fields do not hide a real one behind them', () => {
  assert.equal(follows(input(), input({ hidden: true }), input()), true);
});

test('Tab landing on a link, another form or an unknown order is a no', () => {
  assert.equal(follows(input(), node('a'), input()), false);
  assert.equal(follows(input(), input({ form: {} })), false);
  assert.equal(follows(input(), input(), input({ tabIndex: 2 })), false);
  assert.equal(follows(input(), node('div', { shadowRoot: {} }), input()), false);
});
