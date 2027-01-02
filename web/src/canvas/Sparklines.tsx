// Four stacked sparklines (net in, net out, RAM, CPU) drawn on ONE canvas per
// node, straight from metricsStore, never through React state. Each series is
// normalised to its own window (Tufte: a sparkline shows shape, not scale).
// Draws are coalesced into one shared animation frame and paused while the tab
// is hidden; the canvas engine only mounts cards near the view, so off-screen nodes cost nothing.
//
// Motion, like a live ticker (Smoothie Charts' time-based scrolling): x is time, so a
// new sample scrolls the line left by one step over ui.canvas.sparkline_slide instead
// of jumping, and buckets are aligned to absolute time so finished points never
// wobble. A new min or max, or a new window length, eases the scale over
// ui.canvas.sparkline_rescale. Frames run only while something moves; data is
// bucketed once per update, so a frame only maps and strokes the points.
import { useEffect, useRef } from "react";
import { reduceMotion } from "@/lib/motion";
import { metricsStore, type MetricWindow } from "@/live/stores";
import { getSetting, subscribeSetting } from "@/settings/store";
import { themedColor } from "@/theme/colors";
import { subscribeTheme } from "@/theme/theme";
import type { SettingKey } from "@/settings/defs.gen";
import { approach, bucketize, easeOutCubic, linear, retarget, targetRange, tween, tweenAt, tweenDone, xAt } from "./sparkmath";

interface Inst {
  draw: () => void;
  /** The data changed since the last bucketing. */
  stale: boolean;
}
const all = new Set<Inst>();
const dirty = new Set<Inst>();
let raf = 0;

function flush() {
  raf = 0;
  if (document.hidden) return;
  // Copy first: a sparkline still moving asks for the next frame from inside draw().
  const now = [...dirty];
  dirty.clear();
  for (const d of now) d.draw();
}

function request(d: Inst) {
  dirty.add(d);
  if (!raf && !document.hidden) raf = requestAnimationFrame(flush);
}

const restale = () =>
  all.forEach((d) => {
    d.stale = true;
    request(d);
  });

const motionQuery = typeof matchMedia !== "undefined" ? matchMedia("(prefers-reduced-motion: reduce)") : null;
/** A motion duration in ms, scaled by ui.motion.speed; 0 (snap) under reduced motion. */
const durOf = (k: "ui.canvas.sparkline_slide" | "ui.canvas.sparkline_rescale") =>
  reduceMotion(motionQuery?.matches ?? false) ? 0 : getSetting(k) / Math.max(getSetting("ui.motion.speed"), 0.01);

if (typeof document !== "undefined") {
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) for (const d of all) request(d);
  });
  // Colour, stroke and detail settings redraw everything.
  const keys: SettingKey[] = [
    "ui.color.net_in",
    "ui.color.net_out",
    "ui.color.ram",
    "ui.color.storage",
    "ui.color.cpu",
    "ui.color.gpu",
    "ui.color.requests",
    "ui.color.invocations",
    "ui.canvas.sparkline_stroke",
    "ui.canvas.sparkline_smooth",
  ];
  for (const k of keys) subscribeSetting(k, () => all.forEach(request));
  // These change the buckets.
  for (const k of ["ui.canvas.sparkline_points", "ui.canvas.sparkline_window"] as const) subscribeSetting(k, restale);
  subscribeTheme(() => all.forEach(request));
}

/** One stacked line: a column of a MetricWindow (metricsStore's for the id, unless `window` gives another). */
export interface Series {
  key: "netIn" | "netOut" | "mem" | "cpu" | "gpu" | "req" | "inv";
  color: Extract<SettingKey, `ui.color.${string}`>;
  window?: (id: string) => MetricWindow;
}

export const serviceSeries: readonly Series[] = [
  { key: "netIn", color: "ui.color.net_in" },
  { key: "netOut", color: "ui.color.net_out" },
  { key: "mem", color: "ui.color.ram" },
  { key: "cpu", color: "ui.color.cpu" },
];

const GAP = 6;
/** Buckets per line: ui.canvas.sparkline_points (max 200) plus a partial one at each end. */
const CAP = 208;
const buf = { xs: new Float32Array(CAP), ys: new Float32Array(CAP) };

/** One line's buckets and its shown (easing) y range. */
interface Lane {
  ts: Float64Array;
  vs: Float32Array;
  n: number;
  lo: number;
  hi: number;
}

function stroke(ctx: CanvasRenderingContext2D, xs: Float32Array, ys: Float32Array, n: number, smooth: boolean) {
  ctx.beginPath();
  ctx.moveTo(xs[0]!, ys[0]!);
  if (!smooth || n < 3) {
    for (let i = 1; i < n; i++) ctx.lineTo(xs[i]!, ys[i]!);
  } else {
    // Catmull-Rom → cubic Bézier (tension 1/6), the classic smooth-through-points curve.
    for (let i = 0; i < n - 1; i++) {
      const x0 = xs[Math.max(0, i - 1)]!, y0 = ys[Math.max(0, i - 1)]!;
      const x1 = xs[i]!, y1 = ys[i]!;
      const x2 = xs[i + 1]!, y2 = ys[i + 1]!;
      const x3 = xs[Math.min(n - 1, i + 2)]!, y3 = ys[Math.min(n - 1, i + 2)]!;
      ctx.bezierCurveTo(x1 + (x2 - x0) / 6, y1 + (y2 - y0) / 6, x2 - (x3 - x1) / 6, y2 - (y3 - y1) / 6, x2, y2);
    }
  }
  ctx.stroke();
}

function sparkline(canvas: HTMLCanvasElement, id: string, series: readonly Series[]): Inst {
  const lanes: Lane[] = series.map(() => ({ ts: new Float64Array(CAP), vs: new Float32Array(CAP), n: 0, lo: NaN, hi: NaN }));
  const head = tween(NaN, linear); // time at the right edge: steady speed reads as a ticker
  const win = tween(NaN, easeOutCubic); // ms across the width
  let last = 0; // previous frame while animating, else 0

  const inst: Inst = {
    stale: true,
    draw() {
      const now = performance.now();
      const dt = last ? now - last : 16;
      const rescale = durOf("ui.canvas.sparkline_rescale");
      const winTarget = getSetting("ui.canvas.sparkline_window");
      retarget(win, winTarget, now, Number.isFinite(win.to) ? rescale : 0);
      if (inst.stale) {
        inst.stale = false;
        const size = winTarget / Math.max(2, getSetting("ui.canvas.sparkline_points"));
        const windows = series.map((s) => s.window?.(id) ?? metricsStore.get(id));
        let latest = -Infinity;
        for (const w of windows) {
          const i = w.latest();
          if (i >= 0) latest = Math.max(latest, w.t[i]!);
        }
        // One bucket past the left edge, so the oldest point scrolls out instead of vanishing.
        lanes.forEach((l, k) => (l.n = bucketize(windows[k]!, windows[k]![series[k]!.key], size, latest - winTarget - size, l.ts, l.vs)));
        if (Number.isFinite(latest)) {
          // First data, a reset, or a leap of more than a couple of buckets (the backfill landing before
          // the first live sample when the page opens, a reconnect): snap. Only live ticks scroll.
          const jump = !Number.isFinite(head.to) || latest < head.to || latest - tweenAt(head, now) > 2 * size;
          retarget(head, latest, now, jump ? 0 : durOf("ui.canvas.sparkline_slide"));
        }
      }
      let moving = !tweenDone(head, now) || !tweenDone(win, now);

      const ctx = canvas.getContext("2d");
      const cssW = canvas.clientWidth;
      const cssH = canvas.clientHeight;
      if (!ctx || !cssW || !cssH) return void (last = 0);
      // Inside the zoomed viewport: render at the on-screen size so text-sharp at any zoom.
      const zoom = canvas.getBoundingClientRect().width / cssW || 1;
      const dpr = (window.devicePixelRatio || 1) * Math.min(Math.max(zoom, 0.25), 4);
      const W = Math.round(cssW * dpr);
      const H = Math.round(cssH * dpr);
      if (canvas.width !== W || canvas.height !== H) {
        canvas.width = W;
        canvas.height = H;
      }
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.clearRect(0, 0, cssW, cssH);
      const lw = getSetting("ui.canvas.sparkline_stroke");
      const smooth = getSetting("ui.canvas.sparkline_smooth");
      ctx.lineWidth = lw;
      ctx.lineCap = "round";
      ctx.lineJoin = "round";
      const bandH = (cssH - GAP * (series.length - 1)) / series.length;
      const pad = lw / 2 + 0.5;
      const x0 = pad;
      const x1 = cssW - pad;
      const h = tweenAt(head, now);
      const span = tweenAt(win, now);

      series.forEach((s, i) => {
        const l = lanes[i]!;
        const top = i * (bandH + GAP);
        ctx.strokeStyle = themedColor(getSetting(s.color)); // the theme adjusts ui.color.* (themes.css)
        if (l.n < 2) {
          // No data yet: a quiet baseline in the series colour, so nothing pops in later.
          l.lo = l.hi = NaN; // the first real range snaps in
          ctx.globalAlpha = 0.25;
          ctx.beginPath();
          ctx.moveTo(pad, top + bandH / 2);
          ctx.lineTo(cssW - pad, top + bandH / 2);
          ctx.stroke();
          ctx.globalAlpha = 1;
          return;
        }
        const [lo, hi] = targetRange(l.vs, l.n);
        const eps = (hi - lo) * 1e-3;
        l.lo = approach(l.lo, lo, dt, rescale, eps);
        l.hi = approach(l.hi, hi, dt, rescale, eps);
        if (l.lo !== lo || l.hi !== hi) moving = true;
        const range = Math.max(l.hi - l.lo, 1e-12);
        for (let k = 0; k < l.n; k++) {
          buf.xs[k] = xAt(l.ts[k]!, h, span, x0, x1);
          buf.ys[k] = top + pad + (1 - (l.vs[k]! - l.lo) / range) * (bandH - 2 * pad);
        }
        // Clip to the band: points scroll in and out at the edges, and a new peak overshoots until the scale catches up.
        ctx.save();
        ctx.beginPath();
        ctx.rect(0, top - GAP / 2, cssW, bandH + GAP);
        ctx.clip();
        stroke(ctx, buf.xs, buf.ys, l.n, smooth);
        ctx.restore();
      });
      last = moving ? now : 0;
      if (moving) request(inst);
    },
  };
  return inst;
}

/** Redraw every mounted sparkline (after a zoom, so they stay sharp). */
export function redrawSparklines() {
  all.forEach(request);
}

/** `series` defaults to the service's four (net in, net out, RAM, CPU); pass a stable (module-level) list (functionSeries.ts for functions). */
export function Sparklines({ id, className, series = serviceSeries }: { id: string; className?: string; series?: readonly Series[] }) {
  const ref = useRef<HTMLCanvasElement>(null);
  useEffect(() => {
    const c = ref.current;
    if (!c) return;
    const d = sparkline(c, id, series);
    all.add(d);
    request(d);
    const off = metricsStore.subscribe(id, () => {
      d.stale = true;
      request(d);
    });
    const ro = new ResizeObserver(() => request(d));
    ro.observe(c);
    return () => {
      off();
      ro.disconnect();
      all.delete(d);
      dirty.delete(d);
    };
  }, [id, series]);
  return <canvas ref={ref} aria-hidden className={className} />;
}
