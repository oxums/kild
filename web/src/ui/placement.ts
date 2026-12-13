// Viewport-aware placement for menus: at a point (context menus) or against a
// rect (dropdowns, submenus). Flips to the other side when there is no room,
// then shifts to stay inside the viewport. Returns the transform origin so the
// popup scales out of the click point / trigger.

export type Side = "top" | "bottom" | "left" | "right";
export type Align = "start" | "center" | "end";
export type Anchor =
  | { kind: "point"; x: number; y: number }
  | { kind: "rect"; rect: { left: number; top: number; right: number; bottom: number }; side: Side; align: Align; gap: number; alignOffset?: number };

export interface Placed {
  x: number;
  y: number;
  originX: number;
  originY: number;
  maxHeight: number;
  /** Final side for rect anchors (after flipping). */
  side?: Side;
}

const clamp = (v: number, lo: number, hi: number) => Math.max(lo, Math.min(v, Math.max(lo, hi)));

export function place(w: number, h: number, a: Anchor, vw: number, vh: number, pad = 8): Placed {
  const maxHeight = vh - pad * 2;
  const hh = Math.min(h, maxHeight);
  if (a.kind === "point") {
    let x = a.x;
    let y = a.y;
    if (x + w > vw - pad && a.x - w >= pad) x = a.x - w;
    if (y + hh > vh - pad && a.y - hh >= pad) y = a.y - hh;
    x = clamp(x, pad, vw - pad - w);
    y = clamp(y, pad, vh - pad - hh);
    return { x, y, originX: clamp(a.x - x, 0, w), originY: clamp(a.y - y, 0, hh), maxHeight };
  }
  const r = a.rect;
  const off = a.alignOffset ?? 0;
  let side = a.side;
  let x: number;
  let y: number;
  if (side === "left" || side === "right") {
    const right = r.right + a.gap;
    const left = r.left - a.gap - w;
    if (side === "right" && right + w > vw - pad && left >= pad) side = "left";
    else if (side === "left" && left < pad && right + w <= vw - pad) side = "right";
    x = side === "right" ? right : left;
    y = a.align === "end" ? r.bottom - hh - off : a.align === "center" ? (r.top + r.bottom - hh) / 2 : r.top + off;
  } else {
    const below = r.bottom + a.gap;
    const above = r.top - a.gap - hh;
    if (side === "bottom" && below + hh > vh - pad && above >= pad) side = "top";
    else if (side === "top" && above < pad && below + hh <= vh - pad) side = "bottom";
    y = side === "bottom" ? below : above;
    x = a.align === "end" ? r.right - w - off : a.align === "center" ? (r.left + r.right - w) / 2 : r.left + off;
  }
  x = clamp(x, pad, vw - pad - w);
  y = clamp(y, pad, vh - pad - hh);
  const originX = side === "right" ? 0 : side === "left" ? w : clamp((r.left + r.right) / 2 - x, 0, w);
  const originY = side === "bottom" ? 0 : side === "top" ? hh : clamp((r.top + r.bottom) / 2 - y, 0, hh);
  return { x, y, originX, originY, maxHeight, side };
}
