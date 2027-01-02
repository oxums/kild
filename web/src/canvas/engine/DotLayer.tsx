// The dots of the grid around a card take the colour of its state when that changes. The grid itself is one
// repeated background, so the coloured dots are drawn over it, on the very same spots. Nothing runs while
// nothing is lit.
import { useLayoutEffect, useRef } from "react";
import { getSetting, useSetting } from "@/settings/store";
import type { CanvasStore } from "./store";

const unit = (x: number) => Math.min(Math.max(x, 0), 1);
/** How far something that took `ms` is after `age`. 0 ms: done at once. */
const part = (age: number, ms: number) => (age < 0 ? 0 : ms <= 0 ? 1 : unit(age / ms));
/** Ease out with a small overshoot, so a dot pops into place. */
const pop = (x: number) => 1 + 2.7 * (x - 1) ** 3 + 1.7 * (x - 1) ** 2;
/** The same dot draws the same numbers in every frame, without keeping a list of dots. */
const random = (i: number, j: number, seed: number) => {
  const s = Math.sin(i * 127.1 + j * 311.7 + seed * 74.7) * 43758.5453;
  return s - Math.floor(s);
};

/** -1 to 1 around the card, smooth and closed: waves of different lengths, turned by chance. */
const wobble = (angle: number, shape: number) => (Math.sin(2 * angle + shape) + Math.sin(3 * angle + shape * 2.3) + Math.sin(5 * angle + shape * 4.1) + Math.sin(8 * angle + shape * 7.7)) / 2.6;

/** Distance between the grid's dots on screen. Zoomed out they merge into a coarser grid instead of a grey haze (Figma's pixel grid does the same). */
export function gridStep(gap: number, zoom: number, min: number): number {
  let g = gap * zoom;
  while (g > 0 && g < min) g *= 2;
  return g;
}

interface Lit {
  from: string;
  to: string;
  at: number;
  /** How far the colour goes in each direction. Another one each time. */
  shape: number;
  seed: number;
}

export function DotLayer({ store, reduce }: { store: CanvasStore; reduce: boolean }) {
  const ref = useRef<HTMLCanvasElement>(null);
  const on = useSetting("ui.canvas.state_dots") && !reduce;

  useLayoutEffect(() => {
    if (!on) return;
    const el = ref.current!;
    const ctx = el.getContext("2d")!;
    const lit = new Map<string, Lit>();
    let raf = 0;

    const draw = () => {
      const speed = Math.max(getSetting("ui.motion.speed"), 0.01);
      const grow = getSetting("ui.canvas.state_dots.grow");
      const swap = getSetting("ui.canvas.state_dots.swap");
      const swapDelay = getSetting("ui.canvas.state_dots.swap_delay");
      const fade = getSetting("ui.canvas.state_dots.fade");
      const fadeDelay = getSetting("ui.canvas.state_dots.fade_delay");
      const fadeAt = grow + swapDelay + swap + getSetting("ui.canvas.state_dots.hold");
      const { x, y, zoom } = store.vp;
      const g = gridStep(getSetting("ui.canvas.grid_gap"), zoom, getSetting("ui.canvas.grid_min_px"));
      const reach = getSetting("ui.canvas.state_dots.reach") * zoom;
      const vary = getSetting("ui.canvas.state_dots.vary");
      const most = Math.max(reach * (1 + vary), g);
      const r = getSetting("ui.canvas.grid_dot") / 2 + 0.5; // the grid's dot with its soft edge
      const dpr = window.devicePixelRatio || 1;
      const w = Math.round(store.size.w * dpr);
      const h = Math.round(store.size.h * dpr);
      if (el.width !== w || el.height !== h) Object.assign(el, { width: w, height: h });
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.clearRect(0, 0, store.size.w, store.size.h);
      const disc = (cx: number, cy: number, radius: number, color: string) => {
        ctx.fillStyle = color;
        ctx.beginPath();
        ctx.arc(cx, cy, Math.max(radius, 0), 0, 2 * Math.PI);
        ctx.fill();
      };
      const now = performance.now();
      for (const [id, l] of lit) {
        const age = (now - l.at) * speed;
        const card = store.rect(id);
        if (!card || age > fadeAt + fadeDelay + fade) {
          lit.delete(id);
          continue;
        }
        const left = card.x * zoom + x;
        const top = card.y * zoom + y;
        const right = left + card.w * zoom;
        const bottom = top + card.h * zoom;
        // Only what is in view: a dot's centre is half a step into its tile.
        const from = (edge: number, origin: number) => Math.ceil((Math.max(edge - most, -r) - origin) / g - 0.5);
        const to = (edge: number, origin: number, size: number) => Math.floor((Math.min(edge + most, size + r) - origin) / g - 0.5);
        for (let i = from(left, x), iEnd = to(right, x, store.size.w); i <= iEnd; i++) {
          for (let j = from(top, y), jEnd = to(bottom, y, store.size.h); j <= jEnd; j++) {
            const cx = x + (i + 0.5) * g;
            const cy = y + (j + 0.5) * g;
            const d = Math.hypot(Math.max(left - cx, cx - right, 0), Math.max(top - cy, cy - bottom, 0));
            if (d === 0 || d > most) continue; // under the card, or too far
            const angle = Math.atan2(cy - (top + bottom) / 2, cx - (left + right) / 2);
            const edge = Math.max(reach * (1 + vary * Math.min(Math.max(wobble(angle, l.shape), -1), 1)), g); // the closest ones always
            if (d > edge) continue;
            const shown = part(age - (d / edge) * grow * 0.6, grow * 0.4);
            const gone = part(age - fadeAt - random(i, j, l.seed + 1) * fadeDelay, fade);
            if (shown === 0 || gone === 1) continue;
            const swapped = part(age - grow - random(i, j, l.seed) * swapDelay, swap);
            ctx.globalAlpha = 1 - gone;
            if (swapped < 1) disc(cx, cy, r * pop(shown), l.from);
            if (swapped > 0) disc(cx, cy, r * pop(swapped), l.to);
          }
        }
      }
      ctx.globalAlpha = 1;
    };

    const frame = () => {
      raf = 0;
      draw();
      if (lit.size) raf = requestAnimationFrame(frame);
      else el.width = el.height = 0; // gives the memory back
    };
    const color = (tone: string) => {
      el.style.color = `var(--color-${tone})`;
      return getComputedStyle(el).color;
    };
    const offLit = store.onLight((id, was, is) => {
      const from = color(was);
      const to = color(is);
      if (from === to) return;
      const now = performance.now();
      const last = lit.get(id);
      const speed = Math.max(getSetting("ui.motion.speed"), 0.01);
      const grow = getSetting("ui.canvas.state_dots.grow");
      const full = grow + getSetting("ui.canvas.state_dots.swap_delay") + getSetting("ui.canvas.state_dots.swap") + getSetting("ui.canvas.state_dots.hold");
      const age = last ? (now - last.at) * speed : 0;
      // Still lit from the change before: they are there already, so they only take the next colour.
      const there = age > grow && age < full;
      lit.set(id, { from, to, at: there ? now - grow / speed : now, shape: there ? last!.shape : Math.random() * 100, seed: Math.random() * 100 });
      raf ||= requestAnimationFrame(frame);
    });
    // The grid moves at once with the view, the dots must not trail it by a frame.
    const offVp = store.on("vp", () => raf && draw());
    return () => {
      offLit();
      offVp();
      cancelAnimationFrame(raf);
      el.width = el.height = 0;
    };
  }, [store, on]);

  return <canvas ref={ref} aria-hidden width={0} height={0} className="k-dots" />;
}
