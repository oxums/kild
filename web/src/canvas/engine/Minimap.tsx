// Optional minimap (ui.canvas.minimap, off by default): every card as a
// rounded block, the view as a frame. Drawn on one 2-D canvas at most once a
// frame; click or drag in it to move the view there.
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
  const spring = useSpring("bouncy");
  const map = useRef({ s: 1, ox: 0, oy: 0 });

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
      const all = union([...rects, view])!;
      const pad = 8;
      const s = Math.min((w - 2 * pad) / all.w, (h - 2 * pad) / all.h);
      const ox = pad + (w - 2 * pad - all.w * s) / 2 - all.x * s;
      const oy = pad + (h - 2 * pad - all.h * s) / 2 - all.y * s;
      map.current = { s, ox, oy };
      const css = getComputedStyle(c);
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
    const offs = [...["vp", "pos", "ids", "size", "sel"].map((ch) => store.on(ch, req)), subscribeTheme(req)];
    return () => {
      cancelAnimationFrame(raf);
      offs.forEach((f) => f());
    };
  }, [store, w, h]);

  const jump = (e: React.PointerEvent) => {
    const r = ref.current!.getBoundingClientRect();
    const { s, ox, oy } = map.current;
    const world = { x: (e.clientX - r.left - ox) / s, y: (e.clientY - r.top - oy) / s };
    store.setVp(centreOn(world, store.vp.zoom, store.size));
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
      onPointerMove={(e) => e.currentTarget.hasPointerCapture(e.pointerId) && jump(e)}
      data-scroll
    />
  );
}
