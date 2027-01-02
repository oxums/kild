// The canvas engine's state, outside React. Positions, sizes, selection and
// the viewport live here; React components and the wire loop subscribe to
// the exact channel they draw from ("pos:<id>", "sel:<id>", "vp"…), so a
// drag frame writes a few transforms and never re-renders the node list.
import { useSyncExternalStore } from "react";
import { type Pt, type Rect, type Vp, screenToWorld } from "./math";

type Listener = () => void;

export class CanvasStore {
  vp: Vp = { x: 0, y: 0, zoom: 1 };
  /** Canvas element size in CSS pixels. */
  size = { w: 0, h: 0 };
  /** Canvas element's top-left in client coordinates (refreshed on pointer down and resize). */
  origin = { x: 0, y: 0 };
  ids: string[] = [];
  readonly pos = new Map<string, Pt>();
  /** Measured size of each mounted node (card + its attachment tabs). */
  readonly dims = new Map<string, { w: number; h: number }>();
  selected = new Set<string>();
  dragging = new Set<string>();
  /** Where cards moved by an animation (auto-layout, undo) will stop; the cache must not snap them back mid-flight. */
  readonly heading = new Map<string, Pt>();
  focused: string | null = null;
  /** The card a dragged card would be dropped onto (a volume onto a service), highlighted. */
  dropTarget: string | null = null;
  /** Where the next added service lands (set by the canvas context menu). */
  placeAt: Pt | null = null;
  /** The pointer is interacting (pan, zoom, drag): wire hit areas and culling can relax. */
  moving = false;
  /** Default node size until a node is measured. */
  defaultSize = { w: 216, h: 108 };
  /** Height of the card part (wires attach to it, not to the attachment tabs). */
  cardHeight = 108;

  /** The groups' boxes as they are this frame, for the minimap; "box" is emitted when one moves. */
  readonly boxes = new Map<string, () => { rect: Rect; color: string }>();

  private listeners = new Map<string, Set<Listener>>();

  on(channel: string, f: Listener): () => void {
    let s = this.listeners.get(channel);
    if (!s) this.listeners.set(channel, (s = new Set()));
    s.add(f);
    return () => {
      s.delete(f);
      if (!s.size) this.listeners.delete(channel);
    };
  }

  emit(channel: string) {
    const s = this.listeners.get(channel);
    if (s) for (const f of [...s]) f();
  }

  // ---- a card's state changed colour: the dots around it follow (DotLayer)

  private lights = new Set<(id: string, was: string, is: string) => void>();

  onLight(f: (id: string, was: string, is: string) => void): () => void {
    this.lights.add(f);
    return () => this.lights.delete(f);
  }

  /** `was` and `is` name theme colours (`--color-<name>`). */
  light(id: string, was: string, is: string) {
    for (const f of this.lights) f(id, was, is);
  }

  // ---- geometry setters (methods, so React code never assigns store fields directly)

  setOrigin(x: number, y: number) {
    this.origin = { x, y };
  }

  setSize(w: number, h: number) {
    this.size = { w, h };
    this.emit("size");
  }

  setNodeSize(w: number, cardH: number) {
    this.defaultSize = { w, h: cardH + (this.defaultSize.h - this.cardHeight) };
    this.cardHeight = cardH;
    this.emit("pos");
  }

  setPlaceAt(p: Pt | null) {
    this.placeAt = p;
  }

  /** The point to place the next new service at, consumed once. */
  takePlaceAt(): Pt | null {
    const p = this.placeAt;
    this.placeAt = null;
    return p;
  }

  // ---- viewport

  setVp(vp: Vp) {
    if (vp.x === this.vp.x && vp.y === this.vp.y && vp.zoom === this.vp.zoom) return;
    this.vp = vp;
    this.emit("vp");
  }

  toWorld(clientX: number, clientY: number): Pt {
    return screenToWorld(this.vp, { x: clientX - this.origin.x, y: clientY - this.origin.y });
  }

  // ---- nodes

  setIds(ids: string[]) {
    if (ids.length === this.ids.length && ids.every((id, i) => id === this.ids[i])) return;
    const keep = new Set(ids);
    // Only cards: a closed group has a place too. One that goes in mid-flight does not fly on, or it would have a place again.
    for (const id of this.ids) {
      if (keep.has(id)) continue;
      this.pos.delete(id);
      this.heading.delete(id);
    }
    this.ids = ids;
    this.emit("ids");
  }

  setPos(id: string, p: Pt) {
    const cur = this.pos.get(id);
    if (cur && cur.x === p.x && cur.y === p.y) return;
    this.pos.set(id, p);
    this.emit(`pos:${id}`);
    this.emit("pos");
  }

  setDims(id: string, d: { w: number; h: number }) {
    const cur = this.dims.get(id);
    if (cur && cur.w === d.w && cur.h === d.h) return;
    this.dims.set(id, d);
    this.emit(`pos:${id}`);
    this.emit("pos");
  }

  /** The whole node's world rect. */
  rect(id: string): Rect | undefined {
    const p = this.pos.get(id);
    if (!p) return undefined;
    const d = this.dims.get(id) ?? this.defaultSize;
    return { x: p.x, y: p.y, w: d.w, h: d.h };
  }

  /** The card's world rect, without the attachment tabs: where wires attach. */
  cardRect(id: string): Rect | undefined {
    const r = this.rect(id);
    return r && { ...r, h: Math.min(r.h, this.cardHeight) };
  }

  *rects(skip?: Set<string>): Iterable<{ id: string; rect: Rect }> {
    for (const id of this.ids) {
      if (skip?.has(id)) continue;
      const rect = this.rect(id);
      if (rect) yield { id, rect };
    }
  }

  /** Where the nodes are, or where they are flying to. */
  resting(): { id: string; rect: Rect }[] {
    return [...this.rects()].map((n) => ({ id: n.id, rect: { ...n.rect, ...this.heading.get(n.id) } }));
  }

  // ---- selection, drag, focus, drop target

  setSelected(ids: Iterable<string>) {
    const next = new Set(ids);
    const prev = this.selected;
    if (next.size === prev.size && [...next].every((id) => prev.has(id))) return;
    this.selected = next;
    for (const id of prev) if (!next.has(id)) this.emit(`sel:${id}`);
    for (const id of next) if (!prev.has(id)) this.emit(`sel:${id}`);
    this.emit("sel");
  }

  setDragging(ids: Iterable<string>) {
    const prev = this.dragging;
    this.dragging = new Set(ids);
    for (const id of ids) this.heading.delete(id);
    for (const id of new Set([...prev, ...this.dragging])) this.emit(`drag:${id}`);
  }

  setFocused(id: string | null) {
    if (this.focused === id) return;
    this.focused = id;
    this.emit("focus");
  }

  setDropTarget(id: string | null) {
    const before = this.dropTarget;
    if (before === id) return;
    this.dropTarget = id;
    if (before) this.emit(`target:${before}`);
    if (id) this.emit(`target:${id}`);
  }
}

/** Subscribe a component to one boolean derived from the store. */
export function useStoreValue<T>(store: CanvasStore, channel: string, get: () => T): T {
  return useSyncExternalStore(
    (f) => store.on(channel, f),
    get,
    get,
  );
}
