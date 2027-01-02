// Optional minimap (ui.canvas.minimap, off by default): every group in its
// colour, every card as a rounded block, the view as a frame. Drawn on one 2-D canvas at most once a
// frame; click in it to centre the view there, drag to move the view by the
// pointer's travel × ui.canvas.minimap.sensitivity. The map's scale is frozen
// for a drag: it fits the view too, so it would rescale under the pointer
// and run away (the usual minimap feedback loop).
import { subscribeTheme } from "@/theme/theme";
import { motion } from "motion/react";
import { useLayoutEffect, useRef } from "react";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { centreOn, union, visibleRect } from "./math";
import type { CanvasStore } from "./store";

export function Minimap({ store }: { store: CanvasStore }) {
  const ref = useRef<HTMLCanvasElement>(null);
  const w = useSetting("ui.canvas.minimap.width");
  const h = useSetting("ui.canvas.minimap.height");
  const groupOpacity = useSetting("ui.canvas.minimap.group_opacity");
  const spring = useSpring("bouncy");
  const sens = useSetting("ui.canvas.minimap.sensitivity");
  const map = useRef({ s: 1, ox: 0, oy: 0 });
  const drag = useRef<{ x: number; y: number; s: number; c: { x: number; y: number } } | null>(null);

  useLayoutEffect(() => {
    const c = ref.current!;
    let raf = 0;
    const draw = () => {
      raf = 0;
      const ctx = c.getContext("2d");
      if (!ctx) return;
      const dpr = window.devicePixelRatio || 1;
      if (c.width !== w * dpr) {
        c.width = w * dpr;
        c.height = h * dpr;
      }
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.clearRect(0, 0, w, h);
      const view = visibleRect(store.vp, store.size);
      const rects = [...store.rects()].map((r) => r.rect);
      const boxes = [...store.boxes.values()].map((b) => b()).sort((a, b) => b.rect.w * b.rect.h - a.rect.w * a.rect.h);
      const all = union([...rects, ...boxes.map((b) => b.rect), view])!;
      const pad = 8;
      const s = Math.min((w - 2 * pad) / all.w, (h - 2 * pad) / all.h);
      const ox = pad + (w - 2 * pad - all.w * s) / 2 - all.x * s;
      const oy = pad + (h - 2 * pad - all.h * s) / 2 - all.y * s;
      map.current = { s, ox, oy };
      const css = getComputedStyle(c);
      for (const { rect: r, color } of boxes) {
        ctx.fillStyle = color;
        ctx.globalAlpha = groupOpacity;
        ctx.beginPath();
        ctx.roundRect(ox + r.x * s, oy + r.y * s, Math.max(3, r.w * s), Math.max(3, r.h * s), 3);
        ctx.fill();
      }
      ctx.fillStyle = css.getPropertyValue("--mm-node").trim() || "#555";
      for (const id of store.ids) {
        const r = store.rect(id);
        if (!r) continue;
        ctx.globalAlpha = store.selected.has(id) ? 1 : 0.7;
        ctx.beginPath();
        ctx.roundRect(ox + r.x * s, oy + r.y * s, Math.max(2, r.w * s), Math.max(2, r.h * s), 2);
        ctx.fill();
      }
      ctx.globalAlpha = 1;
      ctx.strokeStyle = css.getPropertyValue("--mm-view").trim() || "#fff";
      ctx.lineWidth = 1.5;
      ctx.beginPath();
      ctx.roundRect(ox + view.x * s, oy + view.y * s, view.w * s, view.h * s, 3);
      ctx.stroke();
    };
    const req = () => {
      if (!raf) raf = requestAnimationFrame(draw);
    };
    draw();
    const offs = [...["vp", "pos", "ids", "size", "sel", "box"].map((ch) => store.on(ch, req)), subscribeTheme(req)];
    return () => {
      cancelAnimationFrame(raf);
      offs.forEach((f) => f());
    };
  }, [store, w, h, groupOpacity]);

  const jump = (e: React.PointerEvent) => {
    const r = ref.current!.getBoundingClientRect();
    const { s, ox, oy } = map.current;
    const world = { x: (e.clientX - r.left - ox) / s, y: (e.clientY - r.top - oy) / s };
    store.setVp(centreOn(world, store.vp.zoom, store.size));
    drag.current = { x: e.clientX, y: e.clientY, s, c: world };
  };
  const move = (e: React.PointerEvent) => {
    const d = drag.current;
    if (!d) return;
    const k = sens / d.s;
    store.setVp(centreOn({ x: d.c.x + (e.clientX - d.x) * k, y: d.c.y + (e.clientY - d.y) * k }, store.vp.zoom, store.size));
  };

  return (
    <motion.canvas
      ref={ref}
      className="k-minimap"
      style={{ width: w, height: h }}
      // A pointer shortcut only: zoom to fit and Alt+arrows cover it from the keyboard.
      aria-hidden
      initial={{ opacity: 0, scale: 0.9 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: 0.9 }}
      transition={spring}
      onPointerDown={(e) => {
        e.stopPropagation();
        e.currentTarget.setPointerCapture(e.pointerId);
        jump(e);
      }}
      onPointerMove={(e) => e.currentTarget.hasPointerCapture(e.pointerId) && move(e)}
      onPointerUp={() => (drag.current = null)}
      onPointerCancel={() => (drag.current = null)}
      data-scroll
    />
  );
}
