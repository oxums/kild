// Auto-layout: a small layered (Sugiyama-style) layout. Dependencies sit in the
// left columns, the services that use them to their right; each column is
// ordered by the barycentre of its neighbours in the previous column to
// reduce crossings, then centred on the current layout's centre.

export interface LayoutInput {
  id: string;
  /** Ids this node references (its dependencies). */
  refs: string[];
  /** Current position, used for stable ordering and to keep the layout centred. */
  x: number;
  y: number;
  h: number;
}

export function layered(nodes: LayoutInput[], w: number, gapX: number, gapY: number): Record<string, { x: number; y: number }> {
  if (!nodes.length) return {};
  const ids = new Set(nodes.map((n) => n.id));
  const byId = new Map(nodes.map((n) => [n.id, n]));
  // Column = longest dependency chain below the node (cycles are cut by the visit guard).
  const col = new Map<string, number>();
  const visiting = new Set<string>();
  const depth = (id: string): number => {
    const known = col.get(id);
    if (known != null) return known;
    if (visiting.has(id)) return 0;
    visiting.add(id);
    let d = 0;
    for (const r of byId.get(id)!.refs) if (ids.has(r) && r !== id) d = Math.max(d, depth(r) + 1);
    visiting.delete(id);
    col.set(id, d);
    return d;
  };
  for (const n of nodes) depth(n.id);

  const columns: LayoutInput[][] = [];
  for (const n of nodes) (columns[col.get(n.id)!] ??= []).push(n);
  const dense = columns.filter(Boolean);
  const order = new Map<string, number>();
  dense.forEach((c, ci) => {
    if (ci === 0) c.sort((a, b) => a.y - b.y || a.x - b.x);
    else {
      // Barycentre of the dependencies in earlier columns; unconnected keep their vertical order.
      const bary = (n: LayoutInput) => {
        const ks = n.refs.map((r) => order.get(r)).filter((k): k is number => k != null);
        return ks.length ? ks.reduce((s, k) => s + k, 0) / ks.length : Infinity;
      };
      c.sort((a, b) => bary(a) - bary(b) || a.y - b.y);
    }
    c.forEach((n, i) => order.set(n.id, i));
  });

  const cx = nodes.reduce((s, n) => s + n.x, 0) / nodes.length;
  const cy = nodes.reduce((s, n) => s + n.y + n.h / 2, 0) / nodes.length;
  const totalW = dense.length * w + (dense.length - 1) * gapX;
  const out: Record<string, { x: number; y: number }> = {};
  dense.forEach((c, ci) => {
    const totalH = c.reduce((s, n) => s + n.h, 0) + (c.length - 1) * gapY;
    let y = cy - totalH / 2;
    const x = cx - totalW / 2 + ci * (w + gapX) + w / 2;
    for (const n of c) {
      out[n.id] = { x: Math.round(x - w / 2), y: Math.round(y) };
      y += n.h + gapY;
    }
  });
  return out;
}

/**
 * Cards stacked on top of each other: each one within `within` px (on both axes) of a spot an
 * earlier card holds is pushed right by `step` until its spot is free. Earlier items stay put.
 * Returns only the cards that move.
 */
export function unstack(items: readonly { id: string; x: number; y: number }[], step: number, within: number): Record<string, { x: number; y: number }> {
  const out: Record<string, { x: number; y: number }> = {};
  if (within <= 0 || step <= 0) return out;
  const taken: { x: number; y: number }[] = [];
  const near = (p: { x: number; y: number }) => taken.some((t) => Math.abs(t.x - p.x) < within && Math.abs(t.y - p.y) < within);
  for (const it of items) {
    let p = { x: it.x, y: it.y };
    if (near(p)) {
      do p = { x: p.x + step, y: p.y };
      while (near(p));
      out[it.id] = p;
    }
    taken.push(p);
  }
  return out;
}
