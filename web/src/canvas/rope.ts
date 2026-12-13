// Slack-rope physics for canvas wires. Position-based: Verlet integration plus
// iterated distance constraints (Jakobsen, "Advanced Character Physics", GDC
// 2001; Müller et al., "Position Based Dynamics", 2007). Endpoints are pinned
// to the nodes; everything in between hangs, swings and settles. Pure module:
// no DOM, no React, so it is unit-tested in rope.test.ts.

export interface RopeParams {
  /** Rope length relative to the straight distance between its ends (≥ 1). */
  slack: number;
  /** px/s², downwards. */
  gravity: number;
  /** Fraction of velocity lost per step (0..1). */
  damping: number;
  /** Constraint relaxation passes per step (stiffness). */
  iterations: number;
  /** Shortest rope length, so very close nodes still get a hanging loop. */
  minLength: number;
}

/** Longest step integrated at once; bigger frame gaps are split, then capped. */
const MAX_STEP = 1 / 60;
const MAX_SUBSTEPS = 4;

export class Rope {
  readonly n: number;
  readonly x: Float64Array;
  readonly y: Float64Array;
  private px: Float64Array;
  private py: Float64Array;

  /** `segments` links, so `segments + 1` points. */
  constructor(segments: number) {
    this.n = Math.max(2, Math.floor(segments)) + 1;
    this.x = new Float64Array(this.n);
    this.y = new Float64Array(this.n);
    this.px = new Float64Array(this.n);
    this.py = new Float64Array(this.n);
  }

  /** Lay the rope straight between the ends, at rest. */
  reset(ax: number, ay: number, bx: number, by: number, p?: RopeParams) {
    // Ends on the same spot: a straight line is a degenerate 1-D chain that folds on itself.
    if (p && Math.hypot(bx - ax, by - ay) < 1) return this.hang(ax, ay, bx, by, p);
    const last = this.n - 1;
    for (let i = 0; i <= last; i++) {
      const t = i / last;
      this.x[i] = this.px[i] = ax + (bx - ax) * t;
      this.y[i] = this.py[i] = ay + (by - ay) * t;
    }
  }

  /** Static hanging shape (a parabola approximating the catenary), used when physics is off. */
  hang(ax: number, ay: number, bx: number, by: number, p: RopeParams) {
    const d = Math.hypot(bx - ax, by - ay);
    const len = Math.max(d * p.slack, p.minLength);
    // Sag of a shallow parabola with arc length len over span d: s ≈ sqrt(3/8 · d · (len − d)).
    const sag = Math.sqrt(Math.max(0, (3 / 8) * Math.max(d, 1) * (len - d)));
    // Very close ends: open the curve sideways into a loop so it has room to hang.
    const loop = d < len / 2 ? (len - d) / (2 * Math.PI) : 0;
    const last = this.n - 1;
    for (let i = 0; i <= last; i++) {
      const t = i / last;
      this.x[i] = this.px[i] = ax + (bx - ax) * t + loop * Math.sin(2 * Math.PI * t);
      this.y[i] = this.py[i] = ay + (by - ay) * t + 4 * sag * t * (1 - t);
    }
  }

  /** Add a velocity (px/s) to the free points, e.g. a kick when a wire attaches. */
  kick(vx: number, vy: number, dt = MAX_STEP) {
    const last = this.n - 1;
    for (let i = 1; i < last; i++) {
      const w = Math.sin((Math.PI * i) / last); // strongest in the middle
      this.px[i] = this.px[i]! - vx * dt * w;
      this.py[i] = this.py[i]! - vy * dt * w;
    }
  }

  /**
   * Advance by dt seconds with the ends pinned at a and b. Returns the largest
   * distance any point moved, which the caller uses to decide when to sleep.
   */
  step(dt: number, ax: number, ay: number, bx: number, by: number, p: RopeParams): number {
    if (!(dt > 0) || !Number.isFinite(dt)) dt = MAX_STEP;
    const steps = Math.min(MAX_SUBSTEPS, Math.ceil(dt / MAX_STEP));
    const h = Math.min(dt / steps, MAX_STEP);
    const last = this.n - 1;
    const d = Math.hypot(bx - ax, by - ay);
    const total = Math.max(d * Math.max(1, p.slack), p.minLength, 1e-3);
    const rest = total / last;
    // A point may not travel further than the whole rope in one step: keeps
    // teleporting endpoints from injecting unbounded energy.
    const vmax = total;
    const keep = 1 - Math.min(Math.max(p.damping, 0), 1);
    const g = p.gravity * h * h;
    const iters = Math.max(1, Math.floor(p.iterations));
    let moved = 0;

    // Remember where we started to measure the displacement of the whole frame.
    const sx = this.x.slice();
    const sy = this.y.slice();

    for (let s = 0; s < steps; s++) {
      for (let i = 1; i < last; i++) {
        const x = this.x[i]!;
        const y = this.y[i]!;
        let vx = (x - this.px[i]!) * keep;
        let vy = (y - this.py[i]!) * keep;
        const v = Math.hypot(vx, vy);
        if (v > vmax) {
          vx *= vmax / v;
          vy *= vmax / v;
        }
        this.px[i] = x;
        this.py[i] = y;
        this.x[i] = x + vx;
        this.y[i] = y + vy + g;
      }
      this.x[0] = this.px[0] = ax;
      this.y[0] = this.py[0] = ay;
      this.x[last] = this.px[last] = bx;
      this.y[last] = this.py[last] = by;

      for (let k = 0; k < iters; k++) {
        for (let i = 0; i < last; i++) {
          const j = i + 1;
          const dx = this.x[j]! - this.x[i]!;
          const dy = this.y[j]! - this.y[i]!;
          const len = Math.hypot(dx, dy);
          if (len < 1e-9) continue;
          const diff = (len - rest) / len;
          // Pinned ends have infinite mass: the free neighbour takes the whole correction.
          const wi = i === 0 ? 0 : 1;
          const wj = j === last ? 0 : 1;
          const w = wi + wj;
          if (w === 0) continue;
          const ci = (wi / w) * diff;
          const cj = (wj / w) * diff;
          this.x[i] = this.x[i]! + dx * ci;
          this.y[i] = this.y[i]! + dy * ci;
          this.x[j] = this.x[j]! - dx * cj;
          this.y[j] = this.y[j]! - dy * cj;
        }
      }
    }

    for (let i = 0; i <= last; i++) {
      const xi = this.x[i]!;
      const yi = this.y[i]!;
      if (!Number.isFinite(xi) || !Number.isFinite(yi)) {
        // Numerical blow-up (should not happen, but never draw NaN): start over hanging.
        this.hang(ax, ay, bx, by, p);
        return Infinity;
      }
      if (i > 0 && i < last) moved = Math.max(moved, Math.abs(xi - sx[i]!), Math.abs(yi - sy[i]!));
    }
    return moved;
  }

  /** Run until still (or `maxSteps`), for wires that should appear already hanging. */
  settle(ax: number, ay: number, bx: number, by: number, p: RopeParams, threshold: number, maxSteps = 600, frames = 20) {
    let still = 0;
    for (let s = 0; s < maxSteps; s++) {
      still = this.step(MAX_STEP, ax, ay, bx, by, p) < threshold ? still + 1 : 0;
      if (still >= frames) return s;
    }
    return maxSteps;
  }

  length(): number {
    let l = 0;
    for (let i = 1; i < this.n; i++) l += Math.hypot(this.x[i]! - this.x[i - 1]!, this.y[i]! - this.y[i - 1]!);
    return l;
  }
}

const r1 = (v: number) => Math.round(v * 10) / 10;

/** Smooth SVG path through the rope's points (quadratic curves through segment midpoints). */
export function ropePath(xs: ArrayLike<number>, ys: ArrayLike<number>, n = xs.length): string {
  if (n < 2) return "";
  let d = `M${r1(xs[0]!)} ${r1(ys[0]!)}`;
  if (n === 2) return `${d}L${r1(xs[1]!)} ${r1(ys[1]!)}`;
  for (let i = 1; i < n - 1; i++) {
    const mx = (xs[i]! + xs[i + 1]!) / 2;
    const my = (ys[i]! + ys[i + 1]!) / 2;
    d += `Q${r1(xs[i]!)} ${r1(ys[i]!)} ${r1(mx)} ${r1(my)}`;
  }
  return `${d}L${r1(xs[n - 1]!)} ${r1(ys[n - 1]!)}`;
}

export interface Projection {
  x: number;
  y: number;
  /** Distance from the query point. */
  dist: number;
  /** Unit tangent of the rope at the projection, pointing from a towards b. */
  tx: number;
  ty: number;
  /** Position along the rope, 0 at a, 1 at b (by point index). */
  t: number;
}

/** Closest point on the rope polyline to (px, py). */
export function project(xs: ArrayLike<number>, ys: ArrayLike<number>, px: number, py: number, n = xs.length): Projection {
  let best: Projection = { x: xs[0] ?? 0, y: ys[0] ?? 0, dist: Infinity, tx: 1, ty: 0, t: 0 };
  for (let i = 0; i < n - 1; i++) {
    const ax = xs[i]!;
    const ay = ys[i]!;
    const dx = xs[i + 1]! - ax;
    const dy = ys[i + 1]! - ay;
    const l2 = dx * dx + dy * dy;
    const u = l2 > 0 ? Math.min(1, Math.max(0, ((px - ax) * dx + (py - ay) * dy) / l2)) : 0;
    const x = ax + dx * u;
    const y = ay + dy * u;
    const dist = Math.hypot(px - x, py - y);
    if (dist < best.dist) {
      const l = Math.sqrt(l2) || 1;
      best = { x, y, dist, tx: dx / l, ty: dy / l, t: (i + u) / (n - 1) };
    }
  }
  return best;
}
