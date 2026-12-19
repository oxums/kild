// Pure maths behind the animated sparklines (Sparklines.tsx), kept apart so it is unit-tested.
import type { MetricWindow } from "@/live/stores";

/** A value moving from `from` to `to` over `dur` ms from `start`. Retargeting starts from where it is now, so it never jumps. */
export interface Tween {
  from: number;
  to: number;
  start: number;
  dur: number;
  ease: (p: number) => number;
}

export const linear = (p: number) => p;
export const easeOutCubic = (p: number) => 1 - (1 - p) ** 3;

export function tween(v: number, ease: (p: number) => number): Tween {
  return { from: v, to: v, start: 0, dur: 0, ease };
}

export function tweenAt(tw: Tween, now: number): number {
  if (tw.dur <= 0 || now >= tw.start + tw.dur) return tw.to;
  return tw.from + (tw.to - tw.from) * tw.ease(Math.max(0, (now - tw.start) / tw.dur));
}

export const tweenDone = (tw: Tween, now: number) => tw.dur <= 0 || now >= tw.start + tw.dur;

/** Sends the tween to `to` from its current value; `dur` 0 snaps. A no-op when it already heads there. */
export function retarget(tw: Tween, to: number, now: number, dur: number) {
  if (tw.to === to) return;
  tw.from = dur > 0 ? tweenAt(tw, now) : to;
  tw.to = to;
  tw.start = now;
  tw.dur = dur;
}

/**
 * One frame of exponential easing toward `target`: about 98% of the way after `dur` ms whatever
 * the frame rate, and retargetable mid-flight without a velocity jump. Lands on `target` once within `eps`.
 */
export function approach(cur: number, target: number, dt: number, dur: number, eps: number): number {
  if (dur <= 0 || !Number.isFinite(cur)) return target;
  const next = cur + (target - cur) * (1 - Math.exp((-4 * dt) / dur));
  return Math.abs(target - next) <= eps ? target : next;
}

/**
 * Time-aligned buckets: sample t goes to bucket floor(t / size). A bucket's value is the mean
 * of its samples and its time is its newest sample's, so a finished bucket never moves or
 * changes and only the newest one tracks the live edge (no wobble as samples arrive).
 * Samples older than `from` are skipped. Returns how many buckets were written.
 */
export function bucketize(w: MetricWindow, col: Float32Array, size: number, from: number, ts: Float64Array, vs: Float32Array): number {
  let n = 0;
  let id = NaN;
  let sum = 0;
  let c = 0;
  for (let k = 0; k < w.count; k++) {
    const i = w.at(k);
    const t = w.t[i]!;
    if (t < from) continue;
    const b = Math.floor(t / size);
    if (b !== id) {
      if (c) vs[n - 1] = sum / c;
      if (n === ts.length) return n;
      id = b;
      sum = 0;
      c = 0;
      n++;
    }
    sum += col[i]!;
    c++;
    ts[n - 1] = t;
  }
  if (c) vs[n - 1] = sum / c;
  return n;
}

/** The y range to show: min and max, or a band centred on the value when the line is flat. */
export function targetRange(vs: Float32Array, n: number): [number, number] {
  let lo = Infinity;
  let hi = -Infinity;
  for (let k = 0; k < n; k++) {
    lo = Math.min(lo, vs[k]!);
    hi = Math.max(hi, vs[k]!);
  }
  if (hi - lo > Math.abs(hi) * 1e-3 + 1e-9) return [lo, hi];
  const mid = (lo + hi) / 2;
  const h = Math.max(Math.abs(mid), 1e-9);
  return [mid - h, mid + h];
}

/** x of a sample at time t when `head` sits at the right edge x1 and `win` ms spans x0..x1. */
export const xAt = (t: number, head: number, win: number, x0: number, x1: number) => x1 - ((head - t) / win) * (x1 - x0);
