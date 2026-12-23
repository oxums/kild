// One shared animation loop for every wire on the canvas (not one per edge).
// Wires step only while something moves and sleep once every point has stayed
// under ui.canvas.wire.sleep for ui.canvas.wire.sleep_frames frames. Paths are
// written straight into the DOM through each body's `render`, so a physics
// frame never touches React. The hover bubble rides on the same loop.
import { animate } from "motion/react";
import { standsFor } from "@/data/ha/parts";
import { springOf } from "@/lib/motion";
import { wireStore } from "@/live/stores";
import { rate } from "@/lib/format";
import { getSetting, subscribeSetting } from "@/settings/store";
import { project, Rope, type RopeParams } from "./rope";

export interface WireBody {
  rope: Rope;
  ax: number;
  ay: number;
  bx: number;
  by: number;
  awake: boolean;
  still: number;
  /** Has had its ends set at least once. */
  placed: boolean;
  /** Writes the current shape into the DOM. */
  render(): void;
}

export function params(): RopeParams {
  return {
    slack: getSetting("ui.canvas.wire.slack"),
    gravity: getSetting("ui.canvas.wire.gravity"),
    damping: getSetting("ui.canvas.wire.damping"),
    iterations: getSetting("ui.canvas.wire.stiffness"),
    minLength: getSetting("ui.canvas.wire.min_length"),
  };
}

/** True when ropes should be drawn as static curves (physics off or reduced motion). */
let reduced = false;
export function setReducedMotion(v: boolean) {
  reduced = v;
}
const physicsOn = () => !reduced && getSetting("ui.canvas.wire.physics");

const bodies = new Set<WireBody>();
let raf = 0;
let last = 0;

export function createBody(): WireBody {
  return {
    rope: new Rope(getSetting("ui.canvas.wire.segments")),
    ax: 0,
    ay: 0,
    bx: 0,
    by: 0,
    awake: false,
    still: 0,
    placed: false,
    render: () => {},
  };
}

export function addBody(b: WireBody) {
  bodies.add(b);
}

/** A kick that makes a settled rope swing (a wire going slack as it leaves). */
export function nudgeBody(b: WireBody, vy: number) {
  if (!physicsOn() || !b.placed) return;
  b.rope.kick(0, vy);
  b.awake = true;
  b.still = 0;
  wake();
}

export function removeBody(b: WireBody) {
  bodies.delete(b);
  unsettled.delete(b);
  if (hover?.body === b) hoverEnd();
}

/**
 * Pin the ends. The first call lays the rope out: already hanging, or (fresh
 * wires) straight with a downward kick so it swings into place.
 */
export function setEnds(b: WireBody, ax: number, ay: number, bx: number, by: number, fresh = false) {
  const moved = !b.placed || ax !== b.ax || ay !== b.ay || bx !== b.bx || by !== b.by;
  if (!moved) return;
  b.ax = ax;
  b.ay = ay;
  b.bx = bx;
  b.by = by;
  const p = params();
  if (!physicsOn()) {
    b.rope.hang(ax, ay, bx, by, p);
    b.placed = true;
    b.render();
    if (hover?.body === b) wake();
    return;
  }
  if (!b.placed) {
    b.placed = true;
    if (fresh) {
      b.rope.reset(ax, ay, bx, by, p);
      b.rope.kick(0, getSetting("ui.canvas.wire.snap_kick"));
    } else {
      b.rope.hang(ax, ay, bx, by, p);
      // Pre-settle within a per-frame budget (≈1 ms a rope); the rest show the
      // hanging curve now and settle in idle time, so mounting hundreds of wires
      // is neither a long task nor a burst of live physics.
      if (spendSettleBudget()) settleNow(b);
      else queueSettle(b);
      b.render();
      return;
    }
  }
  b.awake = true;
  b.still = 0;
  wake();
}

let budgetStart = -Infinity;
function spendSettleBudget(): boolean {
  const now = performance.now();
  if (now - budgetStart > 50) budgetStart = now; // a new frame (or burst)
  return performance.now() - budgetStart < getSetting("ui.canvas.wire.settle_budget");
}

function settleNow(b: WireBody) {
  b.rope.settle(b.ax, b.ay, b.bx, b.by, params(), getSetting("ui.canvas.wire.sleep"), 400, getSetting("ui.canvas.wire.sleep_frames"));
}

const unsettled = new Set<WireBody>();
let idleQueued = false;
const onIdle: (f: (d: { timeRemaining(): number }) => void) => void =
  typeof requestIdleCallback !== "undefined" ? (f) => requestIdleCallback(f, { timeout: 2000 }) : (f) => setTimeout(() => f({ timeRemaining: () => 8 }), 50);

function queueSettle(b: WireBody) {
  unsettled.add(b);
  if (idleQueued) return;
  idleQueued = true;
  const run = (d: { timeRemaining(): number }) => {
    for (const w of unsettled) {
      if (d.timeRemaining() < 2) break;
      unsettled.delete(w);
      // A wire that started moving (or was removed) needs no idle settle.
      if (!w.awake && bodies.has(w)) {
        settleNow(w);
        w.render();
      }
    }
    if (unsettled.size) onIdle(run);
    else idleQueued = false;
  };
  onIdle(run);
}

/** Re-lay every wire (settings changed: segments, physics on/off, slack…). */
export function relayAll() {
  const segs = getSetting("ui.canvas.wire.segments");
  for (const b of bodies) {
    if (b.rope.n !== segs + 1) b.rope = new Rope(segs);
    b.placed = false;
    setEnds(b, b.ax, b.ay, b.bx, b.by);
  }
}

// Shape settings re-lay every wire at once (live preview from the Settings screen).
for (const k of ["ui.canvas.wire.segments", "ui.canvas.wire.physics", "ui.canvas.wire.slack", "ui.canvas.wire.min_length", "ui.motion.reduce"] as const)
  subscribeSetting(k, relayAll);

function wake() {
  if (!raf && typeof requestAnimationFrame !== "undefined") raf = requestAnimationFrame(frame);
}

function frame(now: number) {
  raf = 0;
  // Cap the gap so a background tab does not integrate seconds at once.
  const dt = last ? Math.min((now - last) / 1000, 0.1) : 1 / 60;
  last = now;
  let again = false;
  const physics = physicsOn();
  if (physics) {
    const p = params();
    const sleep = getSetting("ui.canvas.wire.sleep");
    const frames = getSetting("ui.canvas.wire.sleep_frames");
    for (const b of bodies) {
      if (!b.awake) continue;
      const m = b.rope.step(dt, b.ax, b.ay, b.bx, b.by, p);
      b.render();
      if (m < sleep) {
        if (++b.still >= frames) b.awake = false;
      } else b.still = 0;
      if (b.awake) again = true;
    }
  }
  if (stepBubble(dt)) again = true;
  if (again) raf = requestAnimationFrame(frame);
  else last = 0;
}

// ---------------------------------------------------------------- hover bubble
//
// Semantics (owner decision): the numbers are relative to the endpoint
// nearest the cursor. Orange = traffic out of that service, green = traffic
// into it; each arrow points toward the service receiving that flow. The
// near end switches only past the middle plus ui.canvas.bubble.end_hysteresis,
// so the bubble doesn't flicker at the midpoint.

export interface BubbleEls {
  /** Positioned in world coordinates (inside the viewport layer). */
  root: HTMLElement;
  /** Scaled in/out with a spring. */
  inner: HTMLElement;
  /** The values row; its direction flips so each value faces the service it flows to. */
  row: HTMLElement;
  /** Why the wire exists ("References REDIS_URL", "Traffic, last 2 min ago"). */
  reason: HTMLElement;
  outValue: HTMLElement;
  inValue: HTMLElement;
  outArrow: HTMLElement;
  inArrow: HTMLElement;
}

interface Hover {
  body: WireBody;
  /** `source` sits at the rope's a end, `target` at its b end. */
  source: string;
  target: string;
  /** Which end the values are relative to. */
  near: "a" | "b";
  cx: number;
  cy: number;
  x: number;
  y: number;
  outAngle: number;
  inAngle: number;
  /** The out group (value going to the far service) sits on the bubble's left. */
  outLeft: boolean | null;
  first: boolean;
  timer: ReturnType<typeof setInterval> | undefined;
  why: () => string;
}

let els: BubbleEls | null = null;
let hover: Hover | null = null;
let getZoom: () => number = () => 1;
let nameOf: (id: string) => string = (id) => id;
let shown = false;

export function mountBubble(e: BubbleEls | null, zoom: () => number, names?: (id: string) => string) {
  els = e;
  getZoom = zoom;
  if (names) nameOf = names;
}

export function hoveredWire(): { source: string; target: string } | null {
  return hover ? { source: hover.source, target: hover.target } : null;
}

export function hoverStart(body: WireBody, source: string, target: string, cx: number, cy: number, why: () => string = () => "") {
  if (hover?.timer) clearInterval(hover.timer);
  const t = project(body.rope.x, body.rope.y, cx, cy, body.rope.n).t;
  hover = { body, source, target, near: t <= 0.5 ? "a" : "b", cx, cy, x: cx, y: cy, outAngle: 0, inAngle: Math.PI, outLeft: null, first: true, timer: undefined, why };
  refreshValues();
  hover.timer = setInterval(refreshValues, getSetting("ui.canvas.bubble.refresh"));
  show(true);
  wake();
}

export function hoverMove(cx: number, cy: number) {
  if (!hover) return;
  hover.cx = cx;
  hover.cy = cy;
  wake();
}

export function hoverEnd() {
  if (!hover) return;
  if (hover.timer) clearInterval(hover.timer);
  hover = null;
  show(false);
}

function show(open: boolean) {
  if (!els || open === shown) return;
  shown = open;
  const reduce = reduced;
  const t = springOf("bouncy", reduce);
  if (open) els.root.style.visibility = "visible";
  void animate(
    els.inner,
    open ? { opacity: 1, scale: 1 } : { opacity: 0, scale: reduce ? 1 : 0.9 },
    open ? t : { ...t, duration: 0.15 },
  ).then(() => {
    if (!shown && els) els.root.style.visibility = "hidden";
  });
}

/** The pair as (near, far) for the current hover. */
function ends(h: Hover): [string, string] {
  return h.near === "a" ? [h.source, h.target] : [h.target, h.source];
}

/** What the bubble says, for screen readers (also the semantics, spelled out). */
export function bubbleLabel(near: string, far: string, out: string, inn: string): string {
  return `Traffic relative to ${near}: ${out} out to ${far} (orange), ${inn} in from ${far} (green). Arrows point at the service receiving each flow.`;
}

/** What flows between two cards. A group's card stands for its hidden parts too. */
function flow(near: string, far: string) {
  let sum: { fromAtoB: number; fromBtoA: number } | undefined;
  for (const a of standsFor(near))
    for (const b of standsFor(far)) {
      const v = wireStore.get(a, b);
      if (v) sum = { fromAtoB: (sum?.fromAtoB ?? 0) + v.fromAtoB, fromBtoA: (sum?.fromBtoA ?? 0) + v.fromBtoA };
    }
  return sum;
}

function refreshValues() {
  if (!hover || !els) return;
  const [near, far] = ends(hover);
  const v = flow(near, far);
  const out = v ? rate(v.fromAtoB) : "–";
  const inn = v ? rate(v.fromBtoA) : "–";
  els.outValue.textContent = out;
  els.inValue.textContent = inn;
  const why = hover.why();
  els.reason.textContent = why;
  els.reason.hidden = !why;
  els.root.setAttribute("aria-label", `${bubbleLabel(nameOf(near), nameOf(far), out, inn)}${why ? ` ${why}.` : ""}`);
}

const TAU = Math.PI * 2;
function lerpAngle(a: number, b: number, k: number) {
  let d = (b - a) % TAU;
  if (d > Math.PI) d -= TAU;
  if (d < -Math.PI) d += TAU;
  return a + d * k;
}

/** Moves the bubble one frame towards the cursor's projection on the rope. Returns true while still moving. */
function stepBubble(dt: number): boolean {
  if (!hover || !els) return false;
  const r = hover.body.rope;
  const p = project(r.x, r.y, hover.cx, hover.cy, r.n);
  const hyst = getSetting("ui.canvas.bubble.end_hysteresis");
  const near = hover.near === "a" ? (p.t > 0.5 + hyst ? "b" : "a") : p.t < 0.5 - hyst ? "a" : "b";
  if (near !== hover.near) {
    hover.near = near;
    refreshValues();
  }
  const b = hover.body;
  const [nx, ny, fx, fy] = near === "a" ? [b.ax, b.ay, b.bx, b.by] : [b.bx, b.by, b.ax, b.ay];
  // Out flows to the far service, in flows to the near one: each arrow points at its receiver.
  const outA = Math.atan2(fy - p.y, fx - p.x);
  const inA = Math.atan2(ny - p.y, nx - p.x);
  const follow = getSetting("ui.canvas.bubble.follow");
  // Frame-rate independent exponential smoothing.
  const k = hover.first || reduced ? 1 : 1 - Math.pow(1 - follow, dt * 60);
  hover.first = false;
  hover.x += (p.x - hover.x) * k;
  hover.y += (p.y - hover.y) * k;
  hover.outAngle = lerpAngle(hover.outAngle, outA, k);
  hover.inAngle = lerpAngle(hover.inAngle, inA, k);
  const z = getZoom() || 1;
  els.root.style.transform = `translate(${hover.x}px, ${hover.y}px) scale(${1 / z})`;
  // Each value sits on the side of the bubble facing the service it flows to, arrow on the outer edge
  // (design: `← 5mb/s  2mb/s ↗`). A small dead zone stops a near-vertical wire from flipping back and forth.
  const dx = fx - nx;
  const outLeft = hover.outLeft === null || Math.abs(dx) > getSetting("ui.canvas.bubble.side_deadzone") ? dx < 0 : hover.outLeft;
  if (outLeft !== hover.outLeft) {
    hover.outLeft = outLeft;
    els.row.style.flexDirection = outLeft ? "row" : "row-reverse";
    els.outValue.style.textAlign = outLeft ? "left" : "right";
    els.inValue.style.textAlign = outLeft ? "right" : "left";
  }
  els.outArrow.style.transform = `rotate(${hover.outAngle}rad)`;
  els.inArrow.style.transform = `rotate(${hover.inAngle}rad)`;
  const moving =
    Math.abs(p.x - hover.x) > 0.05 ||
    Math.abs(p.y - hover.y) > 0.05 ||
    Math.abs(lerpAngle(hover.outAngle, outA, 1) - hover.outAngle) > 0.002 ||
    Math.abs(lerpAngle(hover.inAngle, inA, 1) - hover.inAngle) > 0.002;
  return moving;
}

/** Re-place the bubble after a zoom (its counter-scale depends on zoom). */
export function nudgeBubble() {
  if (hover) wake();
}

// ---------------------------------------------------------------- anchors

export interface Box {
  x: number;
  y: number;
  w: number;
  h: number;
}

/**
 * Where a wire attaches to two cards: the facing sides, at mid-height (or the
 * facing top/bottom edges when the cards are stacked). Inset a little so the
 * rope tucks under the card.
 */
export function anchors(a: Box, b: Box, inset = 3): { ax: number; ay: number; bx: number; by: number } {
  const acx = a.x + a.w / 2;
  const acy = a.y + a.h / 2;
  const bcx = b.x + b.w / 2;
  const bcy = b.y + b.h / 2;
  const gapX = Math.max(b.x - (a.x + a.w), a.x - (b.x + b.w));
  const gapY = Math.max(b.y - (a.y + a.h), a.y - (b.y + b.h));
  if (gapX >= gapY || gapX > 0) {
    const right = bcx >= acx;
    return {
      ax: right ? a.x + a.w - inset : a.x + inset,
      ay: acy,
      bx: right ? b.x + inset : b.x + b.w - inset,
      by: bcy,
    };
  }
  const down = bcy >= acy;
  return {
    ax: acx,
    ay: down ? a.y + a.h - inset : a.y + inset,
    bx: bcx,
    by: down ? b.y + inset : b.y + b.h - inset,
  };
}
