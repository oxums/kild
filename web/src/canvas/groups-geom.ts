// Canvas group geometry, pure (D152). Membership is not stored: a card is in a
// group when its centre is inside the box, the way Figma sections adopt what
// lies inside their footprint and tldraw frames take shapes dropped into
// them. Where boxes overlap, the smallest box under the point wins (it is the
// one drawn on top). Moving a box carries its cards and the boxes wholly
// inside it; resizing never moves anything.
import { union, type Pt, type Rect } from "./engine/math";

export const centre = (r: Rect): Pt => ({ x: r.x + r.w / 2, y: r.y + r.h / 2 });
const inside = (p: Pt, r: Rect) => p.x >= r.x && p.x <= r.x + r.w && p.y >= r.y && p.y <= r.y + r.h;
/** The group a point falls in: the smallest box containing it. */
export function groupAt<G extends Rect & { id: string }>(p: Pt, groups: Iterable<G>): G | undefined {
  let best: G | undefined;
  for (const g of groups) if (inside(p, g) && (!best || g.w * g.h < best.w * best.h)) best = g;
  return best;
}

const smaller = (a: Rect & { id: string }, b: Rect & { id: string }) => a.w * a.h < b.w * b.h || (a.w * a.h === b.w * b.h && a.id < b.id);

/**
 * What belongs to a group: the cards whose centre is inside it, the smaller groups whose centre is,
 * and whatever belongs to those. By the centre for both, so an inner group is nudged about in its
 * outer one like a card, and the outer frame follows.
 */
export function carried(g: Rect & { id: string }, cards: Iterable<{ id: string; rect: Rect }>, groups: Iterable<Rect & { id: string }>): { cards: string[]; groups: string[] } {
  const boxes = [g];
  for (const o of [...groups].sort((a, b) => (smaller(a, b) ? 1 : -1))) if (o.id !== g.id && smaller(o, g) && boxes.some((b) => inside(centre(o), b))) boxes.push(o);
  const out = [];
  for (const c of cards) if (boxes.some((b) => inside(centre(c.rect), b))) out.push(c.id);
  return { cards: out, groups: boxes.slice(1).map((o) => o.id) };
}

/** A box around the cards: `pad` on every side, plus the header's height on top. Rounded to whole units. */
export function fitAround(rects: Rect[], pad: number, header: number): Rect | null {
  const u = union(rects);
  if (!u) return null;
  const x = Math.floor(u.x - pad);
  const y = Math.floor(u.y - pad - header);
  return { x, y, w: Math.ceil(u.x + u.w + pad) - x, h: Math.ceil(u.y + u.h + pad) - y };
}

const hits = (a: Rect, b: Rect) => a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;

/** What lies in a box: how many cards, and the rects of these and of the boxes inside. */
export interface Contents {
  count: number;
  rects: Rect[];
}

/**
 * The boxes as they are drawn, with an even margin around their contents: an edge that is too tight
 * moves out, one that is too loose by `reach` or less closes in. Room for more than that was left on
 * purpose and stays. An edge only moves out where nothing foreign is in the way, so who belongs to
 * whom stays the same. At a `reach` of 0 every box is drawn as stored.
 */
export function evenBoxes<G extends Rect & { id: string }>(groups: readonly G[], cards: readonly { id: string; rect: Rect }[], pad: number, header: number, reach: number): (G & { contents: Contents })[] {
  const done = new Map<string, G & { contents: Contents }>();
  const has = new Map(groups.map((g) => [g.id, carried(g, cards, groups)]));
  // Inner boxes first: the ones around them close in on these as they are drawn.
  for (const g of [...groups].sort((a, b) => (smaller(a, b) ? -1 : 1))) {
    const c = has.get(g.id)!;
    const mine = new Set(c.cards);
    const contents = { count: mine.size, rects: [...cards.filter((x) => mine.has(x.id)).map((x) => x.rect), ...c.groups.map((id) => done.get(id)!)] };
    const fit = fitAround(contents.rects, pad, header);
    if (!fit || !reach) {
      done.set(g.id, { ...g, contents });
      continue;
    }
    const make = (e: number[]): Rect => ({ x: e[0]!, y: e[1]!, w: e[2]! - e[0]!, h: e[3]! - e[1]! });
    const even = [fit.x, fit.y, fit.x + fit.w, fit.y + fit.h];
    const out = (i: number, was: number) => (i < 2 ? even[i]! < was : even[i]! > was);
    // Closing in never meets anything; moving out asks edge by edge what comes to lie inside.
    let edges = [g.x, g.y, g.x + g.w, g.y + g.h].map((was, i) => (!out(i, was) && Math.abs(was - even[i]!) <= reach ? even[i]! : was));
    const foreign = [
      ...cards.filter((x) => !mine.has(x.id)).map((x) => x.rect),
      ...groups.filter((o) => o.id !== g.id && !c.groups.includes(o.id) && !has.get(o.id)!.groups.includes(g.id)).flatMap((o) => [o, done.get(o.id) ?? o]),
    ];
    for (const i of even.keys()) {
      if (!out(i, edges[i]!)) continue;
      const next = edges.with(i, even[i]!);
      const [was, box] = [make(edges), make(next)];
      if (!foreign.some((o) => (hits(o, box) && !hits(o, was)) || (inside(centre(o), box) && !inside(centre(o), was)))) edges = next;
    }
    done.set(g.id, { ...g, ...make(edges), contents });
  }
  return groups.map((g) => done.get(g.id)!);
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
