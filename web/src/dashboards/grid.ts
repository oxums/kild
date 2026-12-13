// The 12-column dashboard grid (core/monitors GridColumns), Grafana's model:
// panels have x, y, w, h in grid cells and the grid has negative gravity, so
// panels float up into empty space (react-grid-layout's vertical compaction).
// Moving or resizing a panel pushes the panels it lands on down, then
// everything compacts again.
import type { Panel } from "./types";

export const COLS = 12;
export const MAX_H = 12;

type Box = Pick<Panel, "x" | "y" | "w" | "h">;

export const collides = (a: Box, b: Box) => a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;

export const bottom = (ps: Box[]) => ps.reduce((m, p) => Math.max(m, p.y + p.h), 0);

const byPos = <T extends Box>(a: T, b: T) => a.y - b.y || a.x - b.x;

/** Keeps a box inside the grid. */
export function clampBox<T extends Box>(p: T): T {
  const w = Math.min(COLS, Math.max(1, Math.round(p.w)));
  const h = Math.min(MAX_H, Math.max(1, Math.round(p.h)));
  return { ...p, w, h, x: Math.min(COLS - w, Math.max(0, Math.round(p.x))), y: Math.max(0, Math.round(p.y)) };
}

/** Floats every panel up as far as it goes, top to bottom. Returns new objects in position order. */
export function compact<T extends Box>(panels: T[]): T[] {
  const placed: T[] = [];
  for (const p of [...panels].sort(byPos)) {
    const q = { ...p };
    while (q.y > 0 && !placed.some((o) => collides({ ...q, y: q.y - 1 }, o))) q.y--;
    // Overlapping input (bad data): push down until free.
    while (placed.some((o) => collides(q, o))) q.y++;
    placed.push(q);
  }
  return placed.sort(byPos);
}

/**
 * Puts panel `id` at the given box, pushes whatever it covers down, then
 * compacts. The moved panel wins the spot it was dropped on.
 */
export function moveTo<T extends Panel>(panels: T[], id: string, box: Partial<Box>): T[] {
  const cur = panels.find((p) => p.id === id);
  if (!cur) return panels;
  const moved = clampBox({ ...cur, ...box });
  const placed: T[] = [moved];
  for (const p of panels.filter((x) => x.id !== id).sort(byPos)) {
    const q = { ...p };
    // A panel that sat above the drop point hops over it instead (dragging down past a panel swaps them).
    if (collides(q, moved) && q.y < moved.y) {
      const up = { ...q, y: moved.y - q.h };
      if (up.y >= 0 && !placed.some((o) => collides(up, o))) q.y = up.y;
    }
    while (placed.some((o) => collides(q, o))) {
      const hit = placed.filter((o) => collides(q, o));
      q.y = Math.max(...hit.map((o) => o.y + o.h));
    }
    placed.push(q);
  }
  return compact(placed);
}

/** The first free top-left spot for a w×h panel, scanning rows top to bottom. */
export function firstFree(panels: Box[], w: number, h: number): { x: number; y: number } {
  const ww = Math.min(COLS, Math.max(1, w));
  for (let y = 0; y <= bottom(panels); y++)
    for (let x = 0; x + ww <= COLS; x++) if (!panels.some((p) => collides({ x, y, w: ww, h }, p))) return { x, y };
  return { x: 0, y: bottom(panels) };
}

/** Pointer offset in px → whole grid cells, given one column's width and one row's height (gaps included). */
export function cellsFrom(dx: number, dy: number, colW: number, rowH: number) {
  return { dx: Math.round(dx / colW), dy: Math.round(dy / rowH) };
}
