// The canvas surface: one element takes every pointer, wheel and gesture
// event (event delegation, pointer capture), and one inner "world" element
// carries the viewport as a single CSS transform, so panning and zooming
// are composited, never re-rendered.
//
// Input model (Figma, owner's choice; every binding is a ui.canvas.input.* setting):
//   wheel / two-finger scroll  → pan          Ctrl/⌘ + wheel, pinch → zoom at the cursor
//   Space + drag, middle drag  → pan          drag on empty canvas  → selection box
//   drag a card                → move (smart guides, grid, spring settle)
//   drag a card onto another   → drop (canDrop/onDrop: a volume onto a service attaches it)
//   click an attachment tab    → select the tab on its own ([data-select-id] inside a card)
// Wires are never drawn by hand (D42): no connect gesture.
// References: tldraw's useGestureEvents / normalizeWheel, Excalidraw's wheel
// handling, MDN "Pointer events" + setPointerCapture, WebKit's gesturechange
// for Safari pinch, React Flow's autoPanOnNodeDrag.
import { useEffect, useLayoutEffect, useRef, type MouseEvent as ReactMouseEvent, type ReactNode } from "react";
import { getSetting, useSetting } from "@/settings/store";
import { cameraTarget, fling, glideTo, stopCamera } from "./camera";
import { marqueeHits, normalizeWheel, rectFrom, snapMove, union, wheelZoomFactor, zoomAt, type Guide, type Pt, type Rect } from "./math";
import type { CanvasStore } from "./store";

export interface SurfaceProps {
  store: CanvasStore;
  reduce: boolean;
  /** Commit a selection made by clicking or with the selection box. */
  onSelect(ids: string[]): void;
  onOpen(id: string): void;
  onNodeMenu(e: ReactMouseEvent, id: string): void;
  onPaneMenu(e: ReactMouseEvent, at: Pt): void;
  /** A drag ended: where the cards landed and where they started (for undo). */
  onMoved(after: Record<string, Pt>, before: Record<string, Pt>): void;
  /** Whether a single dragged card can be dropped onto another (highlighted while over it). */
  canDrop?(dragged: string, over: string): boolean;
  /** A dragged card was released over a card canDrop accepted. Its position is left unchanged. */
  onDrop?(dragged: string, over: string): void;
  /** In the world layer, under the cards (wires). */
  underlay: ReactNode;
  /** In the world layer (cards). */
  children: ReactNode;
  /** In the world layer, above the cards (traffic bubble). */
  overlay?: ReactNode;
  /** Screen space, above everything (minimap, empty state). */
  hud?: ReactNode;
  className?: string;
}

type Gesture =
  | { kind: "pan"; pointer: number; lastX: number; lastY: number; samples: { t: number; x: number; y: number }[]; travel?: number; clearOnClick?: boolean }
  | { kind: "marquee"; pointer: number; sx: number; sy: number; base: Set<string>; moved: boolean }
  /** `sub`: the attachment tab pressed inside card `id` (it is what gets selected; dragging moves the card). */
  | { kind: "press"; pointer: number; id: string; sub?: string; sx: number; sy: number; toggled: boolean }
  | { kind: "drag"; pointer: number; ids: string[]; start: Map<string, Pt>; startW: Pt; box: Rect };

const isTyping = (t: EventTarget | null) => {
  const el = t as HTMLElement | null;
  return !!el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName));
};
const INTERACTIVE = "input,textarea,select,button,a,[data-nodrag]";

const inRect = (p: Pt, r: Rect) => p.x >= r.x && p.x <= r.x + r.w && p.y >= r.y && p.y <= r.y + r.h;

export function Surface(props: SurfaceProps) {
  const { store } = props;
  const root = useRef<HTMLDivElement>(null);
  const world = useRef<HTMLDivElement>(null);
  const grid = useRef<HTMLDivElement>(null);
  const marquee = useRef<HTMLDivElement>(null);
  const guides = useRef<SVGPathElement>(null);
  const gesture = useRef<Gesture | null>(null);
  const space = useRef(false);
  const latest = useRef(props);
  useLayoutEffect(() => {
    latest.current = props;
  });
  const gap = useSetting("ui.canvas.grid_gap");
  const dot = useSetting("ui.canvas.grid_dot");
  const gridMin = useSetting("ui.canvas.grid_min_px");

  // ---- viewport → DOM: one transform on the world, the grid follows
  useLayoutEffect(() => {
    let idle: ReturnType<typeof setTimeout> | undefined;
    const apply = () => {
      const { x, y, zoom } = store.vp;
      const w = world.current!;
      w.style.transform = `translate(${x}px, ${y}px) scale(${zoom})`;
      // Promote the layer only while moving; dropping it afterwards re-rasters text sharp at the new zoom.
      w.style.willChange = "transform";
      clearTimeout(idle);
      idle = setTimeout(() => (w.style.willChange = ""), 160);
      let g = gap * zoom;
      // Zoomed out: merge dots into a coarser grid instead of a grey haze (Figma's pixel grid does the same).
      while (g > 0 && g < gridMin) g *= 2;
      const gs = grid.current!.style;
      gs.backgroundSize = `${g}px ${g}px`;
      gs.backgroundPosition = `${x}px ${y}px`;
    };
    apply();
    const off = store.on("vp", apply);
    return () => {
      off();
      clearTimeout(idle);
    };
  }, [store, gap, gridMin]);

  // ---- canvas size and origin
  useLayoutEffect(() => {
    const el = root.current!;
    const measure = () => {
      const r = el.getBoundingClientRect();
      store.setOrigin(r.left, r.top);
      store.setSize(r.width, r.height);
    };
    measure();
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    window.addEventListener("scroll", measure, true);
    return () => {
      ro.disconnect();
      window.removeEventListener("scroll", measure, true);
    };
  }, [store]);

  /** Capture can fail when the pointer is already gone (released mid-frame); the gesture still works without it. */
  const capture = (id: number) => {
    try {
      root.current!.setPointerCapture(id);
    } catch {
      /* not an active pointer */
    }
  };

  const refreshOrigin = () => {
    const r = root.current!.getBoundingClientRect();
    store.setOrigin(r.left, r.top);
  };

  // ---- drag settle spring (one 2-D spring for the whole group's offset)
  const spring = useRef({ ox: 0, oy: 0, vx: 0, vy: 0, tx: 0, ty: 0, snapped: false, released: false, raf: 0, last: 0 });

  const drawGuides = (gs: Guide[]) => {
    const z = store.vp.zoom;
    const el = guides.current;
    if (!el) return;
    el.setAttribute("d", gs.map((g) => (g.axis === "x" ? `M${g.at} ${g.from - 12 / z}V${g.to + 12 / z}` : `M${g.from - 12 / z} ${g.at}H${g.to + 12 / z}`)).join(""));
    el.setAttribute("stroke-width", String(1 / z));
  };

  const finishDrag = () => {
    const s = spring.current;
    const g = gesture.current;
    if (g?.kind !== "drag") return;
    gesture.current = null;
    const after: Record<string, Pt> = {};
    const before: Record<string, Pt> = {};
    for (const id of g.ids) {
      const p0 = g.start.get(id)!;
      const p = { x: Math.round(p0.x + s.tx), y: Math.round(p0.y + s.ty) };
      store.setPos(id, p);
      if (p.x !== p0.x || p.y !== p0.y) {
        after[id] = p;
        before[id] = p0;
      }
    }
    store.setDragging([]);
    drawGuides([]);
    if (Object.keys(after).length) latest.current.onMoved(after, before);
  };

  const stepSpring = (now: number) => {
    const s = spring.current;
    s.raf = 0;
    const g = gesture.current;
    if (g?.kind !== "drag") return;
    const dt = s.last ? Math.min((now - s.last) / 1000, 0.1) : 1 / 60;
    s.last = now;
    if (latest.current.reduce || (!s.released && !s.snapped)) {
      // Direct manipulation: the card stays under the finger; springs only settle snaps and drops.
      s.ox = s.tx;
      s.oy = s.ty;
      s.vx = s.vy = 0;
    } else {
      const k = getSetting("ui.canvas.drag.stiffness");
      const c = 2 * getSetting("ui.canvas.drag.damping") * Math.sqrt(k);
      for (let h = dt, n = Math.ceil(dt / (1 / 240)), i = 0; i < n; i++) {
        const st = h / n;
        s.vx += (k * (s.tx - s.ox) - c * s.vx) * st;
        s.vy += (k * (s.ty - s.oy) - c * s.vy) * st;
        s.ox += s.vx * st;
        s.oy += s.vy * st;
      }
    }
    for (const id of g.ids) {
      const p0 = g.start.get(id)!;
      store.setPos(id, { x: p0.x + s.ox, y: p0.y + s.oy });
    }
    const settled = Math.abs(s.tx - s.ox) < 0.05 && Math.abs(s.ty - s.oy) < 0.05 && Math.hypot(s.vx, s.vy) < 2;
    if (s.released && settled) return finishDrag();
    if (s.released || !settled) s.raf = requestAnimationFrame(stepSpring);
  };
  const kickSpring = () => {
    const s = spring.current;
    if (!s.raf) {
      s.last = 0;
      s.raf = requestAnimationFrame(stepSpring);
    }
  };

  // ---- pointer move (also re-run by edge auto-pan with the last pointer position)
  const lastPointer = useRef({ x: 0, y: 0, free: false });

  const move = (cx: number, cy: number) => {
    const g = gesture.current;
    if (!g) return;
    if (g.kind === "pan") {
      const dx = cx - g.lastX;
      const dy = cy - g.lastY;
      g.travel = (g.travel ?? 0) + Math.hypot(dx, dy);
      g.lastX = cx;
      g.lastY = cy;
      const now = performance.now();
      g.samples.push({ t: now, x: cx, y: cy });
      while (g.samples.length > 2 && now - g.samples[0]!.t > 100) g.samples.shift();
      store.setVp({ ...store.vp, x: store.vp.x + dx, y: store.vp.y + dy });
      return;
    }
    if (g.kind === "marquee") {
      const a = { x: g.sx - store.origin.x, y: g.sy - store.origin.y };
      const b = { x: cx - store.origin.x, y: cy - store.origin.y };
      const r = rectFrom(a, b);
      if (!g.moved && Math.hypot(b.x - a.x, b.y - a.y) < getSetting("ui.canvas.drag.threshold")) return;
      g.moved = true;
      const m = marquee.current!;
      m.style.opacity = "1";
      m.style.transform = `translate(${r.x}px, ${r.y}px)`;
      m.style.width = `${r.w}px`;
      m.style.height = `${r.h}px`;
      const z = store.vp.zoom;
      const wr = { x: (r.x - store.vp.x) / z, y: (r.y - store.vp.y) / z, w: r.w / z, h: r.h / z };
      const mode = getSetting("ui.canvas.marquee.mode") === "enclose" ? "enclose" : "touch";
      const hits = marqueeHits(store.rects(), wr, mode);
      // Attachment tabs (attached volumes) aren't nodes: hit-test their boxes on screen.
      const tabs = [...(root.current?.querySelectorAll<HTMLElement>("[data-select-id]") ?? [])].map((el) => {
        const box = el.getBoundingClientRect();
        return { id: el.dataset.selectId!, rect: { x: box.left - store.origin.x, y: box.top - store.origin.y, w: box.width, h: box.height } };
      });
      store.setSelected([...g.base, ...hits, ...marqueeHits(tabs, r, mode)]);
      return;
    }
    if (g.kind === "press") {
      if (Math.hypot(cx - g.sx, cy - g.sy) < getSetting("ui.canvas.drag.threshold")) return;
      // A pressed tab drags its card alone; otherwise the selection moves together.
      if (!g.sub && !store.selected.has(g.id)) {
        gesture.current = null; // shift-click deselected it: nothing to drag
        return;
      }
      capture(g.pointer);
      const ids = g.sub ? [g.id] : store.ids.filter((id) => store.selected.has(id));
      const start = new Map(ids.map((id) => [id, { ...store.pos.get(id)! }]));
      const box = union(ids.map((id) => store.rect(id)!).filter(Boolean))!;
      gesture.current = { kind: "drag", pointer: g.pointer, ids, start, startW: store.toWorld(g.sx, g.sy), box };
      Object.assign(spring.current, { ox: 0, oy: 0, vx: 0, vy: 0, tx: 0, ty: 0, snapped: false, released: false });
      store.setDragging(ids);
      return move(cx, cy);
    }
    if (g.kind === "drag") {
      const w = store.toWorld(cx, cy);
      const rx = w.x - g.startW.x;
      const ry = w.y - g.startW.y;
      const moving = { ...g.box, x: g.box.x + rx, y: g.box.y + ry };
      const skip = new Set(g.ids);
      const others: Rect[] = [];
      for (const it of store.rects(skip)) others.push(it.rect);
      // Alt held: free move, no guides or grid (Figma uses Ctrl/⌘, which this canvas gives to multi-select).
      const sn = lastPointer.current.free
        ? { dx: 0, dy: 0, guides: [] }
        : snapMove(moving, others, {
            guides: getSetting("ui.canvas.guides"),
            threshold: getSetting("ui.canvas.guides.threshold") / store.vp.zoom,
            grid: getSetting("ui.canvas.snap") ? getSetting("ui.canvas.grid_gap") : 0,
          });
      const s = spring.current;
      s.tx = rx + sn.dx;
      s.ty = ry + sn.dy;
      s.snapped = sn.dx !== 0 || sn.dy !== 0 || s.snapped;
      drawGuides(sn.guides);
      kickSpring();
      // Dropping one card onto another (a volume onto a service): the card under the pointer lights up.
      const p = latest.current;
      let target: string | null = null;
      if (g.ids.length === 1 && p.canDrop) {
        for (const it of store.rects(skip)) {
          if (inRect(w, it.rect) && p.canDrop(g.ids[0]!, it.id)) {
            target = it.id;
            break;
          }
        }
      }
      store.setDropTarget(target);
      return;
    }
  };

  // ---- edge auto-pan while dragging or drawing a box
  const edgeRaf = useRef(0);
  const edgeLoop = () => {
    edgeRaf.current = 0;
    const g = gesture.current;
    if (!g || g.kind === "pan" || g.kind === "press" || !getSetting("ui.canvas.autopan")) return;
    const { x, y } = lastPointer.current;
    const edge = getSetting("ui.canvas.autopan.edge");
    const speed = getSetting("ui.canvas.autopan.speed");
    const lx = x - store.origin.x;
    const ly = y - store.origin.y;
    const push = (d: number) => (d < edge ? (1 - Math.max(d, 0) / edge) * speed : 0);
    const vx = push(lx) - push(store.size.w - lx);
    const vy = push(ly) - push(store.size.h - ly);
    if (!vx && !vy) return;
    store.setVp({ ...store.vp, x: store.vp.x + vx, y: store.vp.y + vy });
    if (g.kind === "marquee") {
      // The box is anchored in world space: shift its start with the view.
      g.sx += vx;
      g.sy += vy;
    }
    move(x, y);
    edgeRaf.current = requestAnimationFrame(edgeLoop);
  };

  // ---- pointer down: decide the gesture
  const onPointerDown = (e: React.PointerEvent) => {
    refreshOrigin();
    const p = latest.current;
    lastPointer.current = { x: e.clientX, y: e.clientY, free: false };
    const t = e.target as Element;
    const startPan = (clearOnClick = false) => {
      stopCamera(store);
      gesture.current = { kind: "pan", pointer: e.pointerId, lastX: e.clientX, lastY: e.clientY, samples: [{ t: performance.now(), x: e.clientX, y: e.clientY }], clearOnClick };
      capture(e.pointerId);
      root.current!.dataset.panning = "";
    };
    if (e.button === 1) {
      if (getSetting("ui.canvas.input.middle_pan")) {
        e.preventDefault(); // no autoscroll
        startPan();
      }
      return;
    }
    if (e.button !== 0) return;
    if (t.closest(INTERACTIVE)) return;
    stopCamera(store);
    if (space.current && getSetting("ui.canvas.input.space_pan")) return startPan();
    const nodeEl = t.closest<HTMLElement>("[data-node-id]");
    const additive = e.shiftKey || e.metaKey || e.ctrlKey;
    if (nodeEl) {
      const node = nodeEl.dataset.nodeId!;
      // An attachment tab (volume) is selected on its own, not its card.
      const sub = t.closest<HTMLElement>("[data-select-id]")?.dataset.selectId;
      const id = sub ?? node;
      let toggled = false;
      if (additive) {
        const next = new Set(store.selected);
        if (next.has(id)) next.delete(id);
        else next.add(id);
        store.setSelected(next);
        p.onSelect([...next]);
        toggled = true;
      } else if (!store.selected.has(id)) {
        store.setSelected([id]);
        p.onSelect([id]);
      }
      // No capture yet: the click must still reach the card for double-click.
      gesture.current = { kind: "press", pointer: e.pointerId, id: node, sub, sx: e.clientX, sy: e.clientY, toggled };
      return;
    }
    // Drag on empty canvas pans; Shift keeps the selection box. A click without movement still clears the selection.
    if (getSetting("ui.canvas.input.left_drag") === "pan" && !e.shiftKey) {
      root.current!.focus({ preventScroll: true });
      return startPan(true);
    }
    gesture.current = { kind: "marquee", pointer: e.pointerId, sx: e.clientX, sy: e.clientY, base: additive ? new Set(store.selected) : new Set(), moved: false };
    capture(e.pointerId);
    // Focus the canvas so keyboard shortcuts act on it, without scrolling.
    root.current!.focus({ preventScroll: true });
  };

  const onPointerMove = (e: React.PointerEvent) => {
    const g = gesture.current;
    if (!g || g.pointer !== e.pointerId) return;
    // Hold to move: a released drag is only settling, so the pointer no longer steers it.
    if (g.kind === "drag" && spring.current.released) return;
    // The button came up where we never heard it (outside the window, a dialog stole the up): end now,
    // never leave a card stuck to the cursor waiting for a second click.
    if (e.pointerType === "mouse" && e.buttons === 0) return end(e, false);
    lastPointer.current = { x: e.clientX, y: e.clientY, free: e.altKey };
    move(e.clientX, e.clientY);
    if (!edgeRaf.current && g.kind !== "pan" && g.kind !== "press") edgeRaf.current = requestAnimationFrame(edgeLoop);
  };

  const end = (e: React.PointerEvent, cancel: boolean) => {
    const g = gesture.current;
    if (!g || g.pointer !== e.pointerId) return;
    const p = latest.current;
    cancelAnimationFrame(edgeRaf.current);
    edgeRaf.current = 0;
    if (root.current!.hasPointerCapture(e.pointerId)) root.current!.releasePointerCapture(e.pointerId);
    switch (g.kind) {
      case "pan": {
        gesture.current = null;
        delete root.current!.dataset.panning;
        if (!cancel && g.clearOnClick && (g.travel ?? 0) < getSetting("ui.canvas.drag.threshold")) {
          store.setSelected([]);
          p.onSelect([]);
          return;
        }
        const s = g.samples;
        const a = s[0]!;
        const b = s.at(-1)!;
        const dt = b.t - a.t;
        if (!cancel && !p.reduce && getSetting("ui.canvas.pan.inertia") && dt > 0 && performance.now() - b.t < 60) {
          const vx = (b.x - a.x) / dt;
          const vy = (b.y - a.y) / dt;
          if (Math.hypot(vx, vy) > getSetting("ui.canvas.pan.inertia_min")) fling(store, vx, vy);
        }
        return;
      }
      case "marquee": {
        gesture.current = null;
        const m = marquee.current!;
        m.style.opacity = "0";
        if (cancel) store.setSelected(g.base);
        else if (!g.moved) store.setSelected(g.base); // a click on empty canvas clears (or keeps, with Shift)
        p.onSelect([...store.selected]);
        return;
      }
      case "press": {
        gesture.current = null;
        const id = g.sub ?? g.id;
        if (!cancel && !g.toggled && store.selected.size > 1) {
          store.setSelected([id]);
          p.onSelect([id]);
        }
        return;
      }
      case "drag": {
        const s = spring.current;
        const over = store.dropTarget;
        store.setDropTarget(null);
        if (over && !cancel && p.onDrop) {
          // Dropped onto a card: the dragged card goes back where it was (no move to save), then the drop runs.
          cancelAnimationFrame(s.raf);
          s.raf = 0;
          gesture.current = null;
          for (const id of g.ids) store.setPos(id, g.start.get(id)!);
          store.setDragging([]);
          drawGuides([]);
          p.onDrop(g.ids[0]!, over);
          return;
        }
        if (cancel) {
          s.tx = 0;
          s.ty = 0;
          s.snapped = true;
        }
        s.released = true;
        drawGuides([]);
        kickSpring();
        return;
      }
    }
  };

  // ---- Escape cancels a gesture; Space arms panning
  useEffect(() => {
    const down = (e: KeyboardEvent) => {
      if (e.key === "Escape" && gesture.current) {
        e.preventDefault();
        e.stopPropagation();
        const g = gesture.current;
        const fake = { pointerId: g.pointer } as React.PointerEvent;
        end(fake, true);
        return;
      }
      if (e.code === "Space" && !e.repeat && !isTyping(e.target) && getSetting("ui.canvas.input.space_pan")) {
        // Only while the pointer is over the canvas or it has focus, so Space still works elsewhere.
        if (!root.current?.matches(":hover") && !root.current?.contains(document.activeElement)) return;
        e.preventDefault();
        space.current = true;
        root.current.dataset.space = "";
      }
    };
    const up = (e: KeyboardEvent) => {
      if (e.code !== "Space") return;
      space.current = false;
      if (root.current) delete root.current.dataset.space;
    };
    const blur = () => {
      space.current = false;
      if (root.current) delete root.current.dataset.space;
    };
    // A press has no capture yet: when a panel opens under the pointer, the button comes up over that.
    const elsewhere = (e: PointerEvent) => gesture.current?.kind === "press" && !root.current?.contains(e.target as Node) && end(e as unknown as React.PointerEvent, false);
    window.addEventListener("keydown", down, true);
    window.addEventListener("keyup", up, true);
    window.addEventListener("pointerup", elsewhere, true);
    window.addEventListener("blur", blur);
    return () => {
      window.removeEventListener("keydown", down, true);
      window.removeEventListener("keyup", up, true);
      window.removeEventListener("pointerup", elsewhere, true);
      window.removeEventListener("blur", blur);
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- `end` reads refs only
  }, []);

  // ---- wheel and Safari pinch (native listeners: React's wheel is passive)
  useEffect(() => {
    const el = root.current!;
    const onWheel = (e: WheelEvent) => {
      if ((e.target as Element).closest("[data-scroll]")) return;
      e.preventDefault(); // also stops the browser's page zoom on Ctrl+wheel and pinch
      refreshOrigin();
      const p = latest.current;
      const w = normalizeWheel(e, store.size.h);
      const mod = e.ctrlKey || e.metaKey;
      const wheelZooms = getSetting("ui.canvas.input.wheel") === "zoom";
      // Trackpad pinch arrives as a wheel event with ctrlKey set (Chrome, Firefox, Edge).
      const zoom = e.ctrlKey || (wheelZooms ? !mod : mod);
      const smooth = w.discrete && getSetting("ui.canvas.input.smooth_wheel") && !p.reduce;
      const min = getSetting("ui.canvas.zoom_min");
      const max = getSetting("ui.canvas.zoom_max");
      if (zoom) {
        const f = wheelZoomFactor(w, getSetting("ui.canvas.zoom_step"), getSetting("ui.canvas.input.pinch_speed"));
        const at = { x: e.clientX - store.origin.x, y: e.clientY - store.origin.y };
        if (smooth) {
          const t = cameraTarget(store);
          glideTo(store, zoomAt(t, at, t.zoom * f, min, max));
        } else {
          stopCamera(store);
          store.setVp(zoomAt(store.vp, at, store.vp.zoom * f, min, max));
        }
        return;
      }
      if (smooth) {
        const t = cameraTarget(store);
        glideTo(store, { ...t, x: t.x - w.dx, y: t.y - w.dy });
      } else {
        stopCamera(store);
        store.setVp({ ...store.vp, x: store.vp.x - w.dx, y: store.vp.y - w.dy });
      }
    };
    // Desktop Safari reports trackpad pinch as gesture events with a scale.
    let gz = 1;
    type GestureEv = Event & { scale: number; clientX: number; clientY: number };
    const gs = (e: Event) => {
      e.preventDefault();
      gz = store.vp.zoom;
    };
    const gc = (e: Event) => {
      e.preventDefault();
      const g = e as GestureEv;
      refreshOrigin();
      const at = { x: g.clientX - store.origin.x, y: g.clientY - store.origin.y };
      store.setVp(zoomAt(store.vp, at, gz * g.scale, getSetting("ui.canvas.zoom_min"), getSetting("ui.canvas.zoom_max")));
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    el.addEventListener("gesturestart", gs);
    el.addEventListener("gesturechange", gc);
    return () => {
      el.removeEventListener("wheel", onWheel);
      el.removeEventListener("gesturestart", gs);
      el.removeEventListener("gesturechange", gc);
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- reads refs and settings live
  }, [store]);

  useEffect(
    () => () => {
      cancelAnimationFrame(spring.current.raf);
      cancelAnimationFrame(edgeRaf.current);
      stopCamera(store);
    },
    [store],
  );

  const nodeOf = (t: EventTarget) => (t as Element).closest<HTMLElement>("[data-node-id]")?.dataset.nodeId;
  /** What a double-click opens: the attachment tab under the pointer, else its card. */
  const selectableOf = (t: EventTarget) => (t as Element).closest<HTMLElement>("[data-select-id]")?.dataset.selectId ?? nodeOf(t);

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- role="application": the canvas handles its own pointer and keyboard input
    <div
      ref={root}
      className={`k-surface ${props.className ?? ""}`}
      role="application"
      aria-roledescription="canvas"
      aria-label="Canvas. Drag or scroll to pan, Shift and drag to select, Ctrl or Command and scroll to zoom."
      tabIndex={-1}
      onPointerDown={onPointerDown}
      onPointerMove={onPointerMove}
      onPointerUp={(e) => end(e, false)}
      onPointerCancel={(e) => end(e, true)}
      onLostPointerCapture={(e) => gesture.current?.kind !== "press" && end(e, false)}
      onDoubleClick={(e) => {
        const id = selectableOf(e.target);
        if (id && !(e.target as Element).closest(INTERACTIVE)) latest.current.onOpen(id);
      }}
      onContextMenu={(e) => {
        const id = nodeOf(e.target);
        if (id) return latest.current.onNodeMenu(e, id);
        refreshOrigin();
        latest.current.onPaneMenu(e, store.toWorld(e.clientX, e.clientY));
      }}
    >
      <div
        ref={grid}
        aria-hidden
        className="k-grid"
        style={{ backgroundImage: `radial-gradient(circle, var(--color-grid-dot) ${dot / 2}px, transparent ${dot / 2 + 0.5}px)` }}
      />
      <div ref={world} className="k-world">
        {props.underlay}
        {props.children}
        <svg className="k-guides" aria-hidden>
          <path ref={guides} fill="none" />
        </svg>
        {props.overlay}
      </div>
      <div ref={marquee} aria-hidden className="k-marquee" />
      {props.hud}
    </div>
  );
}
