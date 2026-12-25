// kept-frame.js — keep the last picture on screen, dimmed, while the pixel stream
// reconnects. noVNC removes its canvas on every disconnect, so without this a
// one-second network blip blanks the whole page.
//
// Lifetime rules:
//   * Only a connection that really painted is captured, so a failed retry can
//     never replace the picture with a blank canvas or renew its age.
//   * The picture is dropped when fresh pixels arrive, when the viewer is torn
//     down, and in any case KEEP_MAX_MS after the first disconnect. It lives only
//     in this document (one session), and is never stored or sent anywhere.
//   * While it is up it swallows pointer and touch input: a tap aimed at an old
//     picture must not land on whatever the page shows now. Keyboard input is
//     untouched, because typed keys are queued and replayed (kbd/transport.js).
import { dbg } from './diag.js';

export const KEEP_MAX_MS = 30000;
const COVER_WAIT_MS = 6000; // fit.js itself gives up after about 5 s
export const KEPT_ID = 'kept-frame';
const BLOCKED = ['touchstart', 'touchmove', 'touchend', 'touchcancel',
  'pointerdown', 'pointermove', 'pointerup', 'mousedown', 'mousemove', 'mouseup',
  'click', 'dblclick', 'contextmenu', 'wheel'];

export function createKeptFrame({ screen, now = () => performance.now() }) {
  let el = null, since = 0, timer = null;

  function drop(reason) {
    if (timer !== null) { clearTimeout(timer); timer = null; }
    if (!el) return;
    const canvas = el.firstChild;
    if (canvas) { canvas.width = 0; canvas.height = 0; } // release the pixels now
    el.remove();
    el = null;
    dbg('kept frame dropped (' + reason + ') after=' + Math.round(now() - since) + 'ms');
  }

  // Fresh pixels are in. In magnify each connection also resizes the remote behind
  // fit.js's opaque cover; wait for that cover to go, or the page would blank anyway.
  function release(reason, waited = 0) {
    if (!el) return;
    if (waited >= COVER_WAIT_MS || !document.getElementById('__pcn_cover')) { drop(reason); return; }
    const mine = el;
    setTimeout(() => { if (el === mine) release(reason, waited + 50); }, 50);
  }

  // Must run while the canvas is still laid out, i.e. before noVNC detaches it.
  function capture() {
    if (el) return; // a flapping reconnect keeps the first picture and its deadline
    const source = screen.querySelector('canvas');
    if (!source || !source.width || !source.height) return;
    const r = source.getBoundingClientRect();
    if (!r.width || !r.height) return;
    try {
      const copy = document.createElement('canvas');
      copy.width = source.width;
      copy.height = source.height;
      copy.getContext('2d').drawImage(source, 0, 0);
      copy.style.cssText = 'position:absolute;opacity:.7;left:' + r.left + 'px;top:' + r.top +
        'px;width:' + r.width + 'px;height:' + r.height + 'px';
      el = document.createElement('div');
      el.id = KEPT_ID;
      el.setAttribute('aria-hidden', 'true');
      // Above the stream and fit.js's resize cover, below every viewer control.
      el.style.cssText = 'position:fixed;inset:0;overflow:hidden;background:#111;z-index:2147483645;touch-action:none';
      el.appendChild(copy);
      document.body.appendChild(el);
    } catch (_) { el = null; return; }
    since = now();
    timer = setTimeout(() => { timer = null; drop('expired'); }, KEEP_MAX_MS);
    dbg('kept frame shown');
  }

  // Window capture runs before the document-level listeners in kbd/tap.js.
  function block(event) {
    if (!el) return;
    const t = event.target;
    // The keyboard proxy sits over the remote field, so a tap on it is a page tap.
    const onPage = t === el || el.contains(t) || screen.contains(t) ||
      !!(t && t.classList && t.classList.contains('mobile-proxy-input'));
    if (!onPage) return; // viewer controls stay live
    event.stopImmediatePropagation();
    if (event.cancelable) event.preventDefault(); // also keeps the soft keyboard up
  }
  for (const type of BLOCKED) window.addEventListener(type, block, { capture: true, passive: false });

  return {
    capture, drop, release,
    // What the embedder may rely on: how long the old picture will still be shown.
    remainingMs: () => (el ? Math.max(0, Math.round(KEEP_MAX_MS - (now() - since))) : 0),
  };
}
