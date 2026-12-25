// liveness.js — notice that the pixel stream is dead while its socket still says OPEN.
//
// After a silent network change (Wi-Fi to cellular, a NAT rebind) no close event
// arrives for minutes. A still page sends no bytes either, so silence alone proves
// nothing. When the RFB socket has been quiet for a while, ask the server to resend
// one pixel (an ordinary, non-incremental FramebufferUpdateRequest): a live link
// must answer. Any received byte counts as the answer, so a slow link that is still
// busy delivering a large frame is alive by definition.
import { linkRtt } from './latency.js';
import { dbg } from './diag.js';

const TICK_MS = 500;
const QUIET_MS = 3000;        // silence before asking
const ASK_NOW_QUIET_MS = 300; // the same, once something hints at a network change
const MIN_WAIT_MS = 5000;
const MAX_WAIT_MS = 20000;
const UNKNOWN_WAIT_MS = 8000; // no round trip measured yet
const SUSPENDED_MS = 2500;    // timers stopped this long: the page was frozen
const HEALTHY_MS = 60000;

// Four round trips plus a fixed allowance for a radio stall or a busy pod.
export function answerWaitMs(rtt) {
  if (!(rtt > 0)) return UNKNOWN_WAIT_MS;
  return Math.min(MAX_WAIT_MS, Math.max(MIN_WAIT_MS, 4 * rtt + 3000));
}

// getRfb: the connected RFB or null. onDead: replace the connection.
export function createLiveness({ getRfb, onDead, now = () => performance.now(), isHidden = () => document.hidden }) {
  let watched = null, lastRx = 0, askedAt = 0, lastTick = 0, ownRtt = 0, hinted = false;
  let strikes = 0, lastDeadAt = 0;

  function watch(rfb) {
    watched = rfb;
    lastRx = now(); askedAt = 0; hinted = false;
    const channel = rfb._sock && rfb._sock._websocket;
    const onmessage = channel && channel.onmessage; // noVNC bound its own at attach time
    if (typeof onmessage !== 'function') { watched = null; return; }
    channel.onmessage = function (event) {
      if (watched === rfb) {
        lastRx = now();
        if (askedAt) {
          const took = lastRx - askedAt;
          ownRtt = ownRtt ? ownRtt * 0.7 + took * 0.3 : took;
          askedAt = 0;
        }
      }
      return onmessage.call(this, event);
    };
  }

  function ask(rfb) {
    try {
      rfb.constructor.messages.fbUpdateRequest(rfb._sock, false, 0, 0, 1, 1);
      askedAt = now();
      hinted = false;
    } catch (_) {}
  }

  function tick() {
    const t = now(), suspended = lastTick && t - lastTick > SUSPENDED_MS;
    lastTick = t;
    const rfb = isHidden() ? null : getRfb();
    if (!rfb) { watched = null; return; }
    if (rfb !== watched) { watch(rfb); return; }
    // Time spent frozen is not time spent waiting: messages may still be queued.
    if (suspended) { askedAt = 0; lastRx = t; hinted = true; return; }
    if (!askedAt) {
      if (t - lastRx >= (hinted ? ASK_NOW_QUIET_MS : QUIET_MS)) ask(rfb);
      return;
    }
    if (strikes && t - lastDeadAt > HEALTHY_MS) strikes = 0;
    // Back off if replacing the connection did not help: then the link is not the cause.
    const wait = Math.min(MAX_WAIT_MS, answerWaitMs(Math.max(linkRtt(), ownRtt)) * 2 ** strikes);
    if (t - askedAt < wait) return;
    dbg('rfb unanswered for ' + Math.round(t - askedAt) + 'ms (limit ' + Math.round(wait) + ') -> recycle');
    askedAt = 0;
    watched = null;
    strikes = Math.min(3, strikes + 1);
    lastDeadAt = t;
    onDead();
  }

  return {
    start: () => setInterval(tick, TICK_MS),
    tick,
    // The network or the foreground state changed: check soon, do not assume.
    hint() { hinted = true; },
  };
}
