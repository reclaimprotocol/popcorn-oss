// ripple.js — instant local tap feedback. No imports.
//
// On a 1-3s RTT link, a tap gives ZERO feedback until the remote's hover/active
// pixels round-trip, so users tap again (double-activations). Draw a viewer-side
// ripple at the touch point — purely local — so the UI feels alive regardless of
// network.
//
// Like a native tap highlight it belongs to a TAP: a press shows it after a short
// hold or on release, and a finger that starts to scroll never does. Mid-grey, so
// it is visible on both white and dark pages.
export const PRESS_DELAY_MS = 80;
export const PRESS_SLOP_PX = 10;

let press = null; // { x, y, timer } — a touch that has not shown its ripple yet

/** Finger down: show the ripple if it is still there after PRESS_DELAY_MS. */
export function pressTapRipple(x, y) {
  cancelTapRipple();
  press = { x, y, timer: setTimeout(releaseTapRipple, PRESS_DELAY_MS) };
}

/** Finger moved: past the slop this is a scroll, so show nothing. */
export function moveTapRipple(x, y) {
  if (press && (Math.abs(x - press.x) > PRESS_SLOP_PX || Math.abs(y - press.y) > PRESS_SLOP_PX)) cancelTapRipple();
}

/** Finger up (or the hold elapsed): show the ripple now if it is still pending. */
export function releaseTapRipple() {
  if (!press) return;
  const { x, y } = press;
  cancelTapRipple();
  showTapRipple(x, y);
}

export function cancelTapRipple() {
  if (press) clearTimeout(press.timer);
  press = null;
}

export function showTapRipple(x, y) {
  let d;
  try {
    d = document.createElement('div');
    d.style.cssText = 'position:fixed;left:' + (x - 22) + 'px;top:' + (y - 22) + 'px;' +
      'width:44px;height:44px;border-radius:50%;background:rgba(128,128,128,.4);' +
      'pointer-events:none;z-index:2147483646;transform:scale(.35);opacity:.85;' +
      'transition:transform .32s cubic-bezier(.22,.61,.36,1),opacity .32s ease-out;';
    document.body.appendChild(d);
    requestAnimationFrame(() => {
      if (!d) return;
      d.style.transform = 'scale(1)';
      d.style.opacity = '0';
    });
    setTimeout(() => { if (d && d.parentNode) d.parentNode.removeChild(d); }, 360);
  } catch (_) { if (d && d.parentNode) d.parentNode.removeChild(d); }
}
