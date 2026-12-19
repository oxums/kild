// Canvas group geometry, pure (D152). Membership is not stored: a card is in a
// group when its centre is inside the box, the way Figma sections adopt what
// lies inside their footprint and tldraw frames take shapes dropped into
// them. Where boxes overlap, the smallest box under the point wins (it is the
// one drawn on top). Moving a box carries its cards and the boxes wholly
// inside it; resizing never moves anything.
import { union, type Pt, type Rect } from "./engine/math";

export const centre = (r: Rect): Pt => ({ x: r.x + r.w / 2, y: r.y + r.h / 2 });
const inside = (p: Pt, r: Rect) => p.x >= r.x && p.x <= r.x + r.w && p.y >= r.y && p.y <= r.y + r.h;
const within = (a: Rect, b: Rect) => a.x >= b.x && a.y >= b.y && a.x + a.w <= b.x + b.w && a.y + a.h <= b.y + b.h;

/** The group a point falls in: the smallest box containing it. */
export function groupAt<G extends Rect & { id: string }>(p: Pt, groups: Iterable<G>): G | undefined {
  let best: G | undefined;
  for (const g of groups) if (inside(p, g) && (!best || g.w * g.h < best.w * best.h)) best = g;
  return best;
}

/** What moves with a group: the cards whose centre is inside it and the groups wholly inside it. */
export function carried(g: Rect & { id: string }, cards: Iterable<{ id: string; rect: Rect }>, groups: Iterable<Rect & { id: string }>): { cards: string[]; groups: string[] } {
  const out = { cards: [] as string[], groups: [] as string[] };
  for (const c of cards) if (inside(centre(c.rect), g)) out.cards.push(c.id);
  for (const o of groups) if (o.id !== g.id && within(o, g)) out.groups.push(o.id);
  return out;
}

/** A box around the cards: `pad` on every side, plus the header's height on top. Rounded to whole units. */
export function fitAround(rects: Rect[], pad: number, header: number): Rect | null {
  const u = union(rects);
  if (!u) return null;
  const x = Math.floor(u.x - pad);
  const y = Math.floor(u.y - pad - header);
  return { x, y, w: Math.ceil(u.x + u.w + pad) - x, h: Math.ceil(u.y + u.h + pad) - y };
}

/** Which edges a resize drags. */
export interface Edges {
  l?: boolean;
  r?: boolean;
  t?: boolean;
  b?: boolean;
}

/** `start` resized by dragging `edges` by (dx, dy); the opposite edges stay put and the box never gets smaller than `min`. */
export function resize(start: Rect, edges: Edges, dx: number, dy: number, min: { w: number; h: number }, snap = 0): Rect {
  const s = (v: number) => (snap ? Math.round(v / snap) * snap : v);
  let { x, y } = start;
  let r = start.x + start.w;
  let b = start.y + start.h;
  if (edges.l) x = Math.min(s(start.x + dx), r - min.w);
  if (edges.r) r = Math.max(s(r + dx), x + min.w);
  if (edges.t) y = Math.min(s(start.y + dy), b - min.h);
  if (edges.b) b = Math.max(s(b + dy), y + min.h);
  return { x, y, w: r - x, h: b - y };
}

/** The edges under a point near a box's border (`m`: grab distance in world units), or null inside. */
export function edgesAt(p: Pt, r: Rect, m: number): Edges | null {
  const e: Edges = { l: Math.abs(p.x - r.x) <= m, r: Math.abs(p.x - (r.x + r.w)) <= m, t: Math.abs(p.y - r.y) <= m, b: Math.abs(p.y - (r.y + r.h)) <= m };
  return e.l || e.r || e.t || e.b ? e : null;
}

/** The CSS cursor for a set of edges. */
export function edgeCursor(e: Edges): string {
  if ((e.l && e.t) || (e.r && e.b)) return "nwse-resize";
  if ((e.r && e.t) || (e.l && e.b)) return "nesw-resize";
  return e.l || e.r ? "ew-resize" : "ns-resize";
}
