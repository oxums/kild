// Submenu "safe triangle" (pointer-intent zone). While a submenu is open and
// the pointer leaves its trigger row, the region between the exit point and the
// submenu's near edge is safe: moving through it (diagonally across sibling
// rows) keeps the submenu open instead of switching to the row underneath.
// Origin: Amazon's mega-dropdown, described by Ben Kamens
// (https://bjk5.com/post/44698559168/breaking-down-amazons-mega-dropdown) and
// used by macOS menus, Radix ("pointer grace") and Floating UI's safePolygon.

export interface Pt {
  x: number;
  y: number;
}
export interface Box {
  left: number;
  top: number;
  right: number;
  bottom: number;
}

/** Signed area test; points on an edge count as inside. */
export function pointInTriangle(p: Pt, a: Pt, b: Pt, c: Pt): boolean {
  const d1 = (p.x - b.x) * (a.y - b.y) - (a.x - b.x) * (p.y - b.y);
  const d2 = (p.x - c.x) * (b.y - c.y) - (b.x - c.x) * (p.y - c.y);
  const d3 = (p.x - a.x) * (c.y - a.y) - (c.x - a.x) * (p.y - a.y);
  const neg = d1 < 0 || d2 < 0 || d3 < 0;
  const pos = d1 > 0 || d2 > 0 || d3 > 0;
  return !(neg && pos);
}

/**
 * The safe triangle: apex at the exit point (nudged `slack` px away from the
 * submenu, so jitter right at the exit still counts) and the base along the
 * submenu's near edge, padded vertically by `pad`.
 */
export function safeTriangle(exit: Pt, sub: Box, slack = 4, pad = 6): [Pt, Pt, Pt] {
  const toRight = sub.left >= exit.x;
  const edgeX = toRight ? sub.left : sub.right;
  const apex = { x: exit.x + (toRight ? -slack : slack), y: exit.y };
  return [apex, { x: edgeX, y: sub.top - pad }, { x: edgeX, y: sub.bottom + pad }];
}

export function inBox(p: Pt, b: Box): boolean {
  return p.x >= b.left && p.x <= b.right && p.y >= b.top && p.y <= b.bottom;
}

/** True when the pointer should keep the submenu open: inside the submenu or inside the triangle towards it. */
export function inSafeZone(exit: Pt, cursor: Pt, sub: Box): boolean {
  if (inBox(cursor, sub)) return true;
  const [a, b, c] = safeTriangle(exit, sub);
  return pointInTriangle(cursor, a, b, c);
}
