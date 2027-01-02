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

/** A group, and what it holds while it is closed: that is not decided by place. */
export type Box = Rect & { id: string; folded?: boolean; members?: string[] };

/** What is hidden in a closed group → the closed group that is seen, the outermost one. */
export function insideClosed(groups: readonly Box[]): Map<string, string> {
  const at = new Map<string, string>();
  for (const g of groups) if (g.folded) for (const id of g.members ?? []) if (id !== g.id) at.set(id, g.id);
  // Two that name each other (closed by two people at once) would both be nowhere: one of them is seen.
  for (const g of groups) {
    const way = new Set<string>();
    let up = at.get(g.id);
    while (up && up !== g.id && !way.has(up)) {
      way.add(up);
      up = at.get(up);
    }
    if (up === g.id) at.delete(g.id);
  }
  const out = new Map<string, string>();
  for (const id of at.keys()) {
    let top = at.get(id)!;
    while (at.has(top)) top = at.get(top)!;
    out.set(id, top);
  }
  return out;
}

const smaller = (a: Rect & { id: string }, b: Rect & { id: string }) => a.w * a.h < b.w * b.h || (a.w * a.h === b.w * b.h && a.id < b.id);

/**
 * What belongs to a group: the cards whose centre is inside it, the smaller groups whose centre is,
 * and whatever belongs to those. By the centre for both, so an inner group is nudged about in its
 * outer one like a card, and the outer frame follows.
 */
export function carried(g: Box, cards: Iterable<{ id: string; rect: Rect }>, groups: Iterable<Box>): { cards: string[]; groups: string[] } {
  if (g.folded) return { cards: [], groups: [] }; // what lies on a closed folder is not in it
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

/** What lies in a box: its cards, and the rects of these and of the boxes inside. */
export interface Contents {
  count: number;
  cards: string[];
  groups: string[];
  rects: Rect[];
}

/**
 * The boxes as they are drawn, with an even margin around their contents: an edge that is too tight
 * moves out, one that is too loose by `reach` or less closes in. Room for more than that was left on
 * purpose and stays. An edge only moves out where nothing foreign is in the way, so who belongs to
 * whom stays the same. At a `reach` of 0 every box is drawn as stored.
 */
export function evenBoxes<G extends Box>(groups: readonly G[], cards: readonly { id: string; rect: Rect }[], pad: number, header: number, reach: number): (G & { contents: Contents })[] {
  const done = new Map<string, G & { contents: Contents }>();
  const has = new Map(groups.map((g) => [g.id, carried(g, cards, groups)]));
  // Inner boxes first: the ones around them close in on these as they are drawn.
  for (const g of [...groups].sort((a, b) => (smaller(a, b) ? -1 : 1))) {
    const c = has.get(g.id)!;
    const mine = new Set(c.cards);
    const contents = { count: mine.size, cards: c.cards, groups: c.groups, rects: [...cards.filter((x) => mine.has(x.id)).map((x) => x.rect), ...c.groups.map((id) => done.get(id)!)] };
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

/** The box whose middle is in which: the smallest larger one. Nothing is in a closed one by its place. */
const parentOf = <G extends Box>(b: Box, boxes: readonly G[]) => groupAt(centre(b), boxes.filter((o) => o.id !== b.id && !o.folded && smaller(b, o)));

/**
 * Moves aside what stands where `box` opens, and what these then meet, each to the right or down,
 * whichever is shorter. What merely stands close stays. `snap`: by whole steps of the grid.
 * `inWay`: what of it has to make way for the box itself; not given, all it touches.
 */
export function pushAside(box: Rect, others: readonly (Rect & { id: string })[], gap: number, snap: number, inWay: (o: Rect) => boolean = () => true): Map<string, Pt> {
  const moved: (Rect & { id: string; down?: boolean })[] = [{ ...box, id: "" }];
  const rest = others.map((o) => ({ ...o }) as (typeof moved)[number]);
  // The ones that moved first push the later ones and never the other way round, so this ends.
  for (let i = 0; i < moved.length; i++) {
    const by = moved[i]!;
    for (const o of rest) {
      const at = moved.indexOf(o);
      if (o === by || (at >= 0 && at < i) || !hits(by, o) || (!i && !inWay(o))) continue;
      const [dx, dy] = [by.x + by.w + gap - o.x, by.y + by.h + gap - o.y].map((d) => Math.ceil(d / snap) * snap) as [number, number];
      o.down ??= i ? by.down : dy < dx;
      if (o.down) o.y += dy;
      else o.x += dx;
      if (at >= 0) moved.splice(at, 1); // it may meet others now: again, after all before it
      moved.push(o);
    }
  }
  return new Map(moved.slice(1).map((o) => [o.id, { x: o.x, y: o.y }]));
}

/**
 * What moves so that the group `id` can take `open`: whatever stands there, cards and whole groups,
 * level by level. A group around it grows with it and then needs room itself. `held`: what comes back in it.
 * A card that only reaches over the edge, clear of these, may have done so before it closed: it stays.
 */
export function roomFor<G extends Box>(id: string, open: Rect, cards: readonly { id: string; rect: Rect }[], boxes: readonly G[], o: { gap: number; snap: number; pad: number; header: number; held?: readonly Rect[] }): { cards: Record<string, Pt>; groups: Record<string, Rect> } {
  const out: { cards: Record<string, Pt>; groups: Record<string, Rect> } = { cards: {}, groups: {} };
  const asBox = (r: Rect): Rect => ({ x: r.x, y: r.y, w: r.w, h: r.h });
  const shown = boxes.filter((b) => !b.folded);
  let cur = boxes.find((b) => b.id === id);
  let need = asBox(open);
  while (cur) {
    const me: G = cur;
    const parent = parentOf(me, boxes);
    const units = [...cards.filter((c) => groupAt(centre(c.rect), shown)?.id === parent?.id).map((c) => ({ ...c.rect, id: c.id })), ...boxes.filter((b) => b.id !== me.id && parentOf(b, boxes)?.id === parent?.id).map((b) => ({ ...asBox(b), id: b.id }))];
    const { held } = o;
    const to = pushAside(need, units, o.gap, o.snap, me.id === id && held ? (u) => inside(centre(u), open) || held.some((r) => hits(r, u)) : undefined);
    for (const [k, p] of to) {
      const b = boxes.find((x) => x.id === k);
      if (!b) {
        out.cards[k] = p;
        continue;
      }
      const [dx, dy] = [p.x - b.x, p.y - b.y];
      const c = carried(b, cards, boxes);
      out.groups[k] = { ...asBox(b), ...p };
      for (const x of c.cards) {
        const r = cards.find((y) => y.id === x)!.rect;
        out.cards[x] = { x: r.x + dx, y: r.y + dy };
      }
      for (const x of c.groups) {
        const r = boxes.find((y) => y.id === x)!;
        out.groups[x] = { ...asBox(r), x: r.x + dx, y: r.y + dy };
      }
    }
    if (!parent) break;
    const grown = union([parent, fitAround([need, ...units.map((u) => ({ ...asBox(u), ...to.get(u.id) }))], o.pad, o.header)!])!;
    if (grown.x === parent.x && grown.y === parent.y && grown.w === parent.w && grown.h === parent.h) break;
    out.groups[parent.id] = need = asBox(grown);
    cur = parent;
  }
  return out;
}

/** A free place for a card in a box: beside or below one that is there, as far up as possible, else under them all. */
export function freeSpot(box: Rect, there: readonly Rect[], size: { w: number; h: number }, pad: number, header: number): Rect {
  const [x0, y0] = [box.x + pad, box.y + pad + header];
  const fits = [{ x: x0, y: y0 }, ...there.flatMap((r) => [{ x: r.x + r.w + pad, y: r.y }, { x: r.x, y: r.y + r.h + pad }])]
    .map((p) => ({ ...p, ...size }))
    .filter((r) => r.x >= x0 && r.y >= y0 && r.x + r.w <= box.x + box.w - pad && r.y + r.h <= box.y + box.h - pad && !there.some((t) => hits(t, r)))
    .sort((a, b) => a.y - b.y || a.x - b.x);
  return fits[0] ?? { x: x0, y: Math.max(y0, ...there.map((r) => r.y + r.h + pad)), ...size };
}

/** Which edges a resize drags. */
export interface Edges {
  l?: boolean;
  r?: boolean;
  t?: boolean;
  b?: boolean;
}

/**
 * `start` resized by dragging `edges` by (dx, dy); the opposite edges stay put and the box never gets smaller than `min`.
 * With `snap` an edge stands `pad` outside the grid (the top one `header` more), where it also stands around cards on it.
 */
export function resize(start: Rect, edges: Edges, dx: number, dy: number, min: { w: number; h: number }, snap = 0, pad = 0, header = 0): Rect {
  const s = (v: number, out: number) => (snap ? Math.round((v - out) / snap) * snap + out : v);
  let { x, y } = start;
  let r = start.x + start.w;
  let b = start.y + start.h;
  if (edges.l) x = Math.min(s(start.x + dx, -pad), r - min.w);
  if (edges.r) r = Math.max(s(r + dx, pad), x + min.w);
  if (edges.t) y = Math.min(s(start.y + dy, -pad - header), b - min.h);
  if (edges.b) b = Math.max(s(b + dy, pad), y + min.h);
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

/**
 * The look of a folder, all of it in one place. Its corners follow from the cards beside and inside it:
 * the tab's are a card's own, the body's run parallel to the card in them (card + the room around it).
 */
export const FOLDER = {
  /** Before the name and after the last thing on the tab, and between what stands on it. */
  inset: 14,
  gap: 8,
  /** The bend from the tab into the body, as a part of a card's corner (10 px at 16). */
  bend: 10 / 16,
  /** There is always a straight piece between the tab's corner and that bend, or the two melt into an S. */
  straight: 4,
  /** A tile of a closed folder is a small card: its corners, as a part of a card's. */
  tile: 12 / 16,
  tileGap: 8,
};

export interface Corners {
  tab: number;
  bend: number;
  body: number;
}

/** `inner`: the corner of what stands in the body, a card's or a tile's. */
export function corners(card: number, inner: number, pad: number, strip: number): Corners {
  const bend = card * FOLDER.bend;
  const fit = Math.min(1, Math.max(0, strip - FOLDER.straight) / (card + bend || 1));
  return { tab: card * fit, bend: bend * fit, body: inner && inner + pad };
}

/**
 * The outline of a folder as an SVG path: a tab `strip` high and the body below it. `up`: how much higher
 * the tab reaches, zoomed out; its corners stay and its straight side grows.
 */
export function folderPath({ w, h, strip, tab, up = 0, c }: { w: number; h: number; strip: number; tab: number; up?: number; c: Corners }): string {
  const R = Math.max(0, Math.min(c.body, w / 2, (h - strip) / 2));
  const end = Math.max(2 * c.tab, Math.min(tab, w - R - c.bend));
  const n = (v: number) => Math.round(v * 100) / 100;
  const arc = (r: number, x: number, y: number, sweep: 0 | 1 = 1) => `A${n(r)} ${n(r)} 0 0 ${sweep} ${n(x)} ${n(y)}`;
  return (
    `M0 ${n(c.tab - up)}${arc(c.tab, c.tab, -up)}H${n(end - c.tab)}${arc(c.tab, end, c.tab - up)}V${n(strip - c.bend)}${arc(c.bend, end + c.bend, strip, 0)}` +
    `H${n(w - R)}${arc(R, w, strip + R)}V${n(h - R)}${arc(R, w - R, h)}H${n(R)}${arc(R, 0, h - R)}Z`
  );
}
