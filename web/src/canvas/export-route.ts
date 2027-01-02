// Wires of the exported picture: right-angled, around every card (D452). Pure.
// The usual recipe for object-avoiding orthogonal connectors (Wybrow, Marriott
// and Stuckey, "Orthogonal Connector Routing", GD 2009; libavoid): interesting
// lines beside and between the obstacles make a small grid, a shortest path
// with a price on every bend runs over it, and wires that ended up on one
// another are nudged apart. Wires of one `net` share their way instead and read
// as a tree with one trunk.
import type { Pt, Rect } from "./engine/math";

export interface RouteWire {
  from: Rect;
  to: Rect;
  /** Wires of one net may run on top of each other (all into one database, all from the Internet). */
  net: string;
  /** Leaves `from` at the bottom only (the Internet node above everything). */
  down?: boolean;
}

/** Closest a wire comes to a card that is not its own. */
export const CLEAR = 10;
const LANE = 7; // between two wires side by side
const BESIDE = 22; // the grid lines along a card: outside the border of a group around it (its padding is 12)
const BEND = 60; // a bend costs as much as this many px
const SHARED = 0.6; // price per px on a way its own net already takes
const CROWDED = 2; // …and on one another net takes, or right along the border of a group

// Directions: right, down, left, up.
const DX = [1, 0, -1, 0] as const;
const DY = [0, 1, 0, -1] as const;

const uniq = (v: number[]) => [...new Set(v.map((x) => Math.round(x * 2) / 2))].sort((a, b) => a - b);

/** Grid coordinates on one axis: beside and through the middle of every box, and halfway between neighbours too close for that. */
function lines(boxes: readonly Rect[], pos: "x" | "y", size: "w" | "h", clear: number): number[] {
  const out: number[] = [];
  const starts = uniq(boxes.map((b) => b[pos]));
  for (const b of boxes) {
    const end = b[pos] + b[size];
    out.push(b[pos] - BESIDE, end + BESIDE, b[pos] + b[size] / 2);
    const next = starts.find((s) => s > end);
    if (next !== undefined && next - end < 2 * BESIDE + clear) out.push((end + next) / 2);
  }
  return uniq(out);
}

/** Ways for all wires, in their order; null where there is none (cards that touch). `frames` may be crossed; `clear`: how close to a card. */
export function route(obstacles: readonly Rect[], wires: readonly RouteWire[], frames: readonly Rect[] = [], clear = CLEAR): (Pt[] | null)[] {
  const all = [...obstacles, ...wires.flatMap((w) => [w.from, w.to])];
  const boxes = [...new Map(all.map((b) => [`${b.x} ${b.y} ${b.w} ${b.h}`, b])).values()];
  const xs = lines(boxes, "x", "w", clear);
  const ys = lines(boxes, "y", "h", clear);
  const nx = xs.length;
  const ny = ys.length;
  const xi = new Map(xs.map((v, i) => [v, i]));
  const yi = new Map(ys.map((v, i) => [v, i]));
  // Blocked steps: h from (i, j) to the right, v from (i, j) down.
  const h = new Uint8Array(nx * ny);
  const v = new Uint8Array(nx * ny);
  const at = (i: number, j: number) => j * nx + i;
  const inside = (p: number, a: number, len: number) => p > a - clear && p < a + len + clear;
  for (const b of boxes) {
    for (let j = 0; j < ny; j++) if (inside(ys[j]!, b.y, b.h)) for (let i = 0; i + 1 < nx; i++) if (xs[i + 1]! > b.x - clear && xs[i]! < b.x + b.w + clear) h[at(i, j)] = 1;
    for (let i = 0; i < nx; i++) if (inside(xs[i]!, b.x, b.w)) for (let j = 0; j + 1 < ny; j++) if (ys[j + 1]! > b.y - clear && ys[j]! < b.y + b.h + clear) v[at(i, j)] = 1;
  }
  // Steps along the border of a frame, where the wire and the border would blur into one.
  const rim = new Uint8Array(nx * ny * 2); // step (node * 2 + vertical)
  const near = (p: number, a: number, len: number) => Math.min(Math.abs(p - a), Math.abs(p - a - len)) < 6;
  for (const f of frames) {
    for (let j = 0; j < ny; j++) if (near(ys[j]!, f.y, f.h)) for (let i = 0; i + 1 < nx; i++) if (xs[i]! < f.x + f.w && xs[i + 1]! > f.x) rim[at(i, j) * 2] = 1;
    for (let i = 0; i < nx; i++) if (near(xs[i]!, f.x, f.w)) for (let j = 0; j + 1 < ny; j++) if (ys[j]! < f.y + f.h && ys[j + 1]! > f.y) rim[at(i, j) * 2 + 1] = 1;
  }

  /** From the middle of a side straight out to the first grid point clear of every box. */
  const ports = (r: Rect, down?: boolean) => {
    const out: { p: Pt; node: number; dir: number }[] = [];
    for (let d = 0; d < 4; d++) {
      if (down && d !== 1) continue;
      const p = { x: r.x + (r.w / 2) * (1 + DX[d]!), y: r.y + (r.h / 2) * (1 + DY[d]!) };
      const axis = DX[d] ? xs : ys;
      const start = DX[d] ? p.x : p.y;
      const sign = DX[d]! + DY[d]!;
      const free = axis.filter((c) => (c - start) * sign >= clear);
      const c = sign > 0 ? free[0] : free.at(-1);
      const i = DX[d] ? xs.indexOf(c!) : xi.get(Math.round(p.x * 2) / 2);
      const j = DX[d] ? yi.get(Math.round(p.y * 2) / 2) : ys.indexOf(c!);
      if (c === undefined || i === undefined || j === undefined || i < 0 || j < 0) continue;
      if (boxes.some((b) => inside(xs[i]!, b.x, b.w) && inside(ys[j]!, b.y, b.h))) continue;
      out.push({ p, node: at(i, j), dir: d });
    }
    return out;
  };

  const used = new Map<number, Set<string>>(); // step → the nets on it
  const taken = new Uint8Array(nx * ny * 2); // …and whether there is one: quicker to ask
  const known = new Set<string>();
  const cost = new Float64Array(nx * ny * 4);
  const back = new Int32Array(nx * ny * 4);
  const one = (w: RouteWire): Pt[] | null => {
    const starts = ports(w.from, w.down);
    const ends = ports(w.to);
    if (!starts.length || !ends.length) return null;
    const goal = new Map(ends.map((e) => [e.node, e]));
    // Never more than the rest really costs: the straight distance, and a bend unless an end lies dead ahead.
    const least = known.has(w.net) ? SHARED : 1;
    const guess = (n: number, d: number) => {
      const x = xs[n % nx]!;
      const y = ys[(n / nx) | 0]!;
      let best = Infinity;
      for (const e of ends) {
        const dx = xs[e.node % nx]! - x;
        const dy = ys[(e.node / nx) | 0]! - y;
        const ahead = d & 1 ? !dx && dy * DY[d]! >= 0 : !dy && dx * DX[d]! >= 0;
        best = Math.min(best, (Math.abs(dx) + Math.abs(dy)) * least + (ahead ? 0 : BEND));
      }
      return best;
    };
    cost.fill(Infinity);
    const heap = new Heap();
    for (const s of starts) {
      const k = s.node * 4 + s.dir;
      cost[k] = 0;
      back[k] = -1;
      heap.push(guess(s.node, s.dir), k);
    }
    let end = -1;
    let endCost = Infinity;
    while (heap.size) {
      const [f, k] = heap.pop();
      if (f >= endCost) break;
      const n = k >> 2;
      const d = k & 3;
      const c = cost[k]!;
      if (f > c + guess(n, d) + 1e-6) continue; // an older, dearer entry
      const e = goal.get(n);
      if (e) {
        // Turning right round at the port is no way in.
        const turn = (d - (e.dir ^ 2) + 4) % 4;
        const total = c + (turn === 0 ? 0 : BEND);
        if (turn !== 2 && total < endCost) {
          endCost = total;
          end = k;
        }
      }
      const i = n % nx;
      const j = (n / nx) | 0;
      for (let t = 0; t < 4; t++) {
        if (t === (d ^ 2)) continue;
        const ii = i + DX[t]!;
        const jj = j + DY[t]!;
        if (ii < 0 || jj < 0 || ii >= nx || jj >= ny) continue;
        const m = at(ii, jj);
        const step = t === 0 || t === 1 ? n : m; // the step's left or upper end
        const vertical = t & 1;
        if ((vertical ? v : h)[step]) continue;
        const nets = taken[step * 2 + vertical] ? used.get(step * 2 + vertical) : undefined;
        const price = (!nets ? 1 : nets.has(w.net) ? SHARED : CROWDED) * (rim[step * 2 + vertical] ? CROWDED : 1);
        const next = c + (Math.abs(xs[ii]! - xs[i]!) + Math.abs(ys[jj]! - ys[j]!)) * price + (t === d ? 0 : BEND);
        const q = m * 4 + t;
        if (next < cost[q]! - 1e-9) {
          cost[q] = next;
          back[q] = k;
          heap.push(next + guess(m, t), q);
        }
      }
    }
    if (end < 0) return null;
    const pts: Pt[] = [goal.get(end >> 2)!.p];
    let first = end;
    for (let k = end; k >= 0; k = back[k]!) {
      const n = k >> 2;
      pts.push({ x: xs[n % nx]!, y: ys[(n / nx) | 0]! });
      const p = back[k]!;
      if (p >= 0) {
        const a = Math.min(n, p >> 2);
        const key = a * 2 + (Math.abs(n - (p >> 2)) === 1 ? 0 : 1);
        const nets = used.get(key);
        if (nets) nets.add(w.net);
        else used.set(key, new Set([w.net]));
        taken[key] = 1;
      }
      first = k;
    }
    known.add(w.net);
    pts.push(starts.find((s) => s.node * 4 + s.dir === first)!.p);
    return straighten(pts.reverse());
  };

  // Short ones first: they have the least choice.
  const far = (w: RouteWire) => Math.abs(w.from.x + w.from.w / 2 - w.to.x - w.to.w / 2) + Math.abs(w.from.y + w.from.h / 2 - w.to.y - w.to.h / 2);
  const out: (Pt[] | null)[] = wires.map(() => null);
  for (const i of wires.map((_, k) => k).sort((a, b) => far(wires[a]!) - far(wires[b]!))) out[i] = one(wires[i]!);
  return nudge(out, wires.map((w) => w.net), Math.max(0, clear - 3));
}

/** Drops points in the middle of a straight line. */
function straighten(p: Pt[]): Pt[] {
  const out: Pt[] = [];
  for (const q of p) {
    const a = out.at(-1);
    const b = out.at(-2);
    if (a && a.x === q.x && a.y === q.y) continue;
    if (a && b && ((a.x === b.x && a.x === q.x) || (a.y === b.y && a.y === q.y))) out.pop();
    out.push(q);
  }
  return out;
}

/** Moves lines of different nets that lie on one another side by side; at most `spread`, so they stay clear of the cards. */
function nudge(paths: (Pt[] | null)[], nets: string[], spread: number): (Pt[] | null)[] {
  const out = paths.map((p) => p?.map((q) => ({ ...q })) ?? null);
  for (const [along, across] of [
    ["x", "y"],
    ["y", "x"],
  ] as const) {
    const segs: { a: Pt; b: Pt; at: number; lo: number; hi: number; net: string; from: number }[] = [];
    paths.forEach((p, k) => {
      for (let i = 0; p && i + 1 < p.length; i++) {
        const a = p[i]!;
        const b = p[i + 1]!;
        if (a[across] !== b[across]) continue;
        // Where the line comes from and goes to, across: lines from above lie above, which saves crossings.
        const side = (p[i - 1] ?? a)[across] + (p[i + 2] ?? b)[across] - 2 * a[across];
        segs.push({ a: out[k]![i]!, b: out[k]![i + 1]!, at: a[across], lo: Math.min(a[along], b[along]), hi: Math.max(a[along], b[along]), net: nets[k]!, from: side });
      }
    });
    segs.sort((a, b) => a.at - b.at || a.lo - b.lo);
    for (let i = 0; i < segs.length; ) {
      let j = i + 1;
      let hi = segs[i]!.hi;
      while (j < segs.length && segs[j]!.at === segs[i]!.at && segs[j]!.lo <= hi) hi = Math.max(hi, segs[j++]!.hi);
      const group = segs.slice(i, j);
      const lanes = new Map<string, number[]>();
      for (const s of group) lanes.set(s.net, [...(lanes.get(s.net) ?? []), s.from]);
      const order = [...lanes].map(([net, f]) => [net, f.reduce((a, b) => a + b, 0) / f.length] as const).sort((a, b) => a[1] - b[1]);
      const gap = Math.min(LANE, (2 * spread) / Math.max(1, order.length - 1));
      const lane = new Map(order.map(([net], k) => [net, (k - (order.length - 1) / 2) * gap]));
      for (const s of group) s.a[across] = s.b[across] = s.at + lane.get(s.net)!;
      i = j;
    }
  }
  return out;
}

/** A binary heap of (priority, value). */
class Heap {
  private p: number[] = [];
  private v: number[] = [];
  get size() {
    return this.p.length;
  }
  push(p: number, v: number) {
    let i = this.p.length;
    while (i) {
      const up = (i - 1) >> 1;
      if (this.p[up]! <= p) break;
      this.p[i] = this.p[up]!;
      this.v[i] = this.v[up]!;
      i = up;
    }
    this.p[i] = p;
    this.v[i] = v;
  }
  pop(): [number, number] {
    const top: [number, number] = [this.p[0]!, this.v[0]!];
    const p = this.p.pop()!;
    const v = this.v.pop()!;
    const n = this.p.length;
    if (n) {
      let i = 0;
      for (let c = 1; c < n; c = 2 * i + 1) {
        if (c + 1 < n && this.p[c + 1]! < this.p[c]!) c++;
        if (this.p[c]! >= p) break;
        this.p[i] = this.p[c]!;
        this.v[i] = this.v[c]!;
        i = c;
      }
      this.p[i] = p;
      this.v[i] = v;
    }
    return top;
  }
}
