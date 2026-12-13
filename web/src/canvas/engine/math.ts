// Pure canvas math: viewport transforms, wheel normalisation, marquee
// hit-testing, grid snapping and smart alignment guides. No DOM, no React:
// unit-tested in math.test.ts.
//
// Viewport convention (same as React Flow / tldraw): screen = world · zoom + (x, y),
// with screen coordinates relative to the canvas element's top-left.

export interface Pt {
  x: number;
  y: number;
}
export interface Rect {
  x: number;
  y: number;
  w: number;
  h: number;
}
export interface Vp {
  x: number;
  y: number;
  zoom: number;
}

export const clamp = (v: number, lo: number, hi: number) => Math.min(hi, Math.max(lo, v));

export function screenToWorld(vp: Vp, p: Pt): Pt {
  return { x: (p.x - vp.x) / vp.zoom, y: (p.y - vp.y) / vp.zoom };
}

export function worldToScreen(vp: Vp, p: Pt): Pt {
  return { x: p.x * vp.zoom + vp.x, y: p.y * vp.zoom + vp.y };
}

/** The viewport zoomed to `zoom` (clamped) keeping the world point under screen point `p` fixed. */
export function zoomAt(vp: Vp, p: Pt, zoom: number, min: number, max: number): Vp {
  const z = clamp(zoom, min, max);
  const w = screenToWorld(vp, p);
  return { x: p.x - w.x * z, y: p.y - w.y * z, zoom: z };
}

/** A viewport showing world point `c` at the centre of a `size` screen at `zoom`. */
export function centreOn(c: Pt, zoom: number, size: { w: number; h: number }): Vp {
  return { x: size.w / 2 - c.x * zoom, y: size.h / 2 - c.y * zoom, zoom };
}

/** The world point at the centre of the screen. */
export function centreOf(vp: Vp, size: { w: number; h: number }): Pt {
  return screenToWorld(vp, { x: size.w / 2, y: size.h / 2 });
}

/** Fit `r` into `size`, `pad` being the fraction of extra room around it (React Flow's semantics). */
export function fitRect(r: Rect, size: { w: number; h: number }, pad: number, min: number, max: number): Vp {
  const zx = size.w / Math.max(1, r.w * (1 + pad));
  const zy = size.h / Math.max(1, r.h * (1 + pad));
  const zoom = clamp(Math.min(zx, zy), min, max);
  return centreOn({ x: r.x + r.w / 2, y: r.y + r.h / 2 }, zoom, size);
}

/** The world rectangle visible on screen. */
export function visibleRect(vp: Vp, size: { w: number; h: number }): Rect {
  return { x: -vp.x / vp.zoom, y: -vp.y / vp.zoom, w: size.w / vp.zoom, h: size.h / vp.zoom };
}

/**
 * Interpolate two viewports for an animated move: the screen-centre point
 * travels linearly in world space and the zoom geometrically (so zooming
 * feels even at every scale; van Wijk & Nuij, "Smooth and efficient zooming
 * and panning", 2003, simplified without the arc).
 */
export function lerpVp(a: Vp, b: Vp, t: number, size: { w: number; h: number }): Vp {
  const ca = centreOf(a, size);
  const cb = centreOf(b, size);
  const zoom = a.zoom * Math.pow(b.zoom / a.zoom, t);
  return centreOn({ x: ca.x + (cb.x - ca.x) * t, y: ca.y + (cb.y - ca.y) * t }, zoom, size);
}

// ---------------------------------------------------------------- wheel

export interface WheelLike {
  deltaX: number;
  deltaY: number;
  deltaMode: number;
  shiftKey?: boolean;
}

export interface Wheel {
  /** Pixels. */
  dx: number;
  dy: number;
  /** A mouse wheel notch rather than a continuous trackpad stream. */
  discrete: boolean;
}

const LINE_PX = 16;

/**
 * Wheel deltas in pixels. DOM_DELTA_LINE (Firefox with a mouse) is ~16 px a
 * line, DOM_DELTA_PAGE a screen height. Shift+wheel on a plain mouse scrolls
 * sideways when the browser didn't already swap the axes. A notch is told
 * from a trackpad by line/page mode, or by a large integer delta on one axis
 * (Chrome and Edge report 100 per notch, ×display scale).
 */
export function normalizeWheel(e: WheelLike, pageH = 800): Wheel {
  const k = e.deltaMode === 1 ? LINE_PX : e.deltaMode === 2 ? pageH : 1;
  let dx = e.deltaX * k;
  let dy = e.deltaY * k;
  if (e.shiftKey && dx === 0) [dx, dy] = [dy, 0];
  const big = (v: number) => Number.isInteger(v) && Math.abs(v) >= 50;
  const discrete = e.deltaMode !== 0 || (dx === 0 && big(dy)) || (dy === 0 && big(dx));
  return { dx, dy, discrete };
}

/**
 * Zoom factor for one wheel event. A notch zooms by one `step`; a pinch or
 * trackpad stream zooms exponentially with its delta (tldraw/Excalidraw use
 * the same exp(-Δ·k) curve), capped per event so a stray huge delta can't jump.
 */
export function wheelZoomFactor(w: Wheel, step: number, speed: number): number {
  const d = w.dy || w.dx;
  if (d === 0) return 1;
  if (w.discrete) return Math.pow(step, -Math.sign(d) * Math.max(1, Math.round(Math.abs(d) / 100)));
  return Math.exp(-clamp(d, -100, 100) * speed);
}

// ---------------------------------------------------------------- rects and marquee

export function rectFrom(a: Pt, b: Pt): Rect {
  return { x: Math.min(a.x, b.x), y: Math.min(a.y, b.y), w: Math.abs(b.x - a.x), h: Math.abs(b.y - a.y) };
}

export function intersects(a: Rect, b: Rect): boolean {
  return a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;
}

export function contains(outer: Rect, inner: Rect): boolean {
  return inner.x >= outer.x && inner.y >= outer.y && inner.x + inner.w <= outer.x + outer.w && inner.y + inner.h <= outer.y + outer.h;
}

export function union(rs: Rect[]): Rect | null {
  if (!rs.length) return null;
  let x0 = Infinity, y0 = Infinity, x1 = -Infinity, y1 = -Infinity;
  for (const r of rs) {
    x0 = Math.min(x0, r.x);
    y0 = Math.min(y0, r.y);
    x1 = Math.max(x1, r.x + r.w);
    y1 = Math.max(y1, r.y + r.h);
  }
  return { x: x0, y: y0, w: x1 - x0, h: y1 - y0 };
}

/** Ids whose rects the marquee touches ("touch", Figma) or wholly encloses ("enclose"). */
export function marqueeHits(items: Iterable<{ id: string; rect: Rect }>, m: Rect, mode: "touch" | "enclose"): string[] {
  const out: string[] = [];
  for (const it of items) if (mode === "enclose" ? contains(m, it.rect) : intersects(m, it.rect)) out.push(it.id);
  return out;
}

// ---------------------------------------------------------------- snapping

export const snapTo = (v: number, gap: number) => (gap > 0 ? Math.round(v / gap) * gap : v);

export interface Guide {
  /** "x": a vertical line at x = at, from y = from to y = to. */
  axis: "x" | "y";
  at: number;
  from: number;
  to: number;
}

export interface Snap {
  /** Correction to add to the moving rect. */
  dx: number;
  dy: number;
  guides: Guide[];
}

const xs = (r: Rect) => [r.x, r.x + r.w / 2, r.x + r.w];
const ys = (r: Rect) => [r.y, r.y + r.h / 2, r.y + r.h];

/**
 * Smart guides: align the moving rect's edges or centre with another rect's
 * edges or centre when within `threshold` (Figma, Sketch, Keynote). Each axis
 * takes the closest candidate; every other rect aligned at that line gets a
 * guide too, spanning both rects.
 */
export function alignGuides(moving: Rect, others: Rect[], threshold: number): Snap {
  const best = { x: { d: Infinity, at: 0 }, y: { d: Infinity, at: 0 } };
  const mx = xs(moving);
  const my = ys(moving);
  for (const o of others) {
    for (const a of mx)
      for (const b of xs(o)) {
        const d = b - a;
        if (Math.abs(d) <= threshold && Math.abs(d) < Math.abs(best.x.d)) best.x = { d, at: b };
      }
    for (const a of my)
      for (const b of ys(o)) {
        const d = b - a;
        if (Math.abs(d) <= threshold && Math.abs(d) < Math.abs(best.y.d)) best.y = { d, at: b };
      }
  }
  const dx = Number.isFinite(best.x.d) ? best.x.d : 0;
  const dy = Number.isFinite(best.y.d) ? best.y.d : 0;
  const snapped = { ...moving, x: moving.x + dx, y: moving.y + dy };
  const guides: Guide[] = [];
  const eps = 0.5;
  if (Number.isFinite(best.x.d)) {
    let from = snapped.y, to = snapped.y + snapped.h;
    for (const o of others)
      if (xs(o).some((v) => Math.abs(v - best.x.at) < eps)) {
        from = Math.min(from, o.y);
        to = Math.max(to, o.y + o.h);
      }
    guides.push({ axis: "x", at: best.x.at, from, to });
  }
  if (Number.isFinite(best.y.d)) {
    let from = snapped.x, to = snapped.x + snapped.w;
    for (const o of others)
      if (ys(o).some((v) => Math.abs(v - best.y.at) < eps)) {
        from = Math.min(from, o.x);
        to = Math.max(to, o.x + o.w);
      }
    guides.push({ axis: "y", at: best.y.at, from, to });
  }
  return { dx, dy, guides };
}

/**
 * Where a dragged group lands: guides win on their axis, the grid (when on)
 * snaps the other. `rect` is the group's bounding box after the raw drag.
 */
export function snapMove(rect: Rect, others: Rect[], o: { guides: boolean; threshold: number; grid: number }): Snap {
  const g = o.guides ? alignGuides(rect, others, o.threshold) : { dx: 0, dy: 0, guides: [] };
  const hasX = g.guides.some((x) => x.axis === "x");
  const hasY = g.guides.some((x) => x.axis === "y");
  const dx = hasX ? g.dx : o.grid > 0 ? snapTo(rect.x, o.grid) - rect.x : 0;
  const dy = hasY ? g.dy : o.grid > 0 ? snapTo(rect.y, o.grid) - rect.y : 0;
  return { dx, dy, guides: g.guides };
}

// ---------------------------------------------------------------- spatial navigation

/**
 * The nearest rect in a direction from `from` (arrow-key focus moves between
 * nodes). Candidates must lie in the half-plane of the direction; distance
 * penalises sideways offset (the W3C CSS spatial-navigation draft does the same).
 */
export function nearestInDirection(from: Rect, items: { id: string; rect: Rect }[], dir: "left" | "right" | "up" | "down"): string | undefined {
  const cx = from.x + from.w / 2;
  const cy = from.y + from.h / 2;
  let best: string | undefined;
  let bestScore = Infinity;
  for (const it of items) {
    const ox = it.rect.x + it.rect.w / 2 - cx;
    const oy = it.rect.y + it.rect.h / 2 - cy;
    const main = dir === "left" ? -ox : dir === "right" ? ox : dir === "up" ? -oy : oy;
    const side = dir === "left" || dir === "right" ? Math.abs(oy) : Math.abs(ox);
    if (main <= 1) continue;
    const score = main + side * 2;
    if (score < bestScore) {
      bestScore = score;
      best = it.id;
    }
  }
  return best;
}
