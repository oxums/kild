// Four stacked sparklines (net in, net out, RAM, CPU) drawn on ONE canvas per
// node, straight from metricsStore — never through React state. Each series is
// normalised to its own window (Tufte: a sparkline shows shape, not scale).
// Draws are coalesced into one shared animation frame and paused while the tab
// is hidden; the canvas engine only mounts cards near the view, so off-screen nodes cost nothing.
import { useEffect, useRef } from "react";
import { metricsStore, type MetricWindow } from "@/live/stores";
import { getSetting, subscribeSetting } from "@/settings/store";
import { themedColor } from "@/theme/colors";
import { subscribeTheme } from "@/theme/theme";
import type { SettingKey } from "@/settings/defs.gen";

type Draw = () => void;
const all = new Set<Draw>();
const dirty = new Set<Draw>();
let raf = 0;

function flush() {
  raf = 0;
  if (document.hidden) return;
  for (const d of dirty) d();
  dirty.clear();
}

function request(d: Draw) {
  dirty.add(d);
  if (!raf && !document.hidden) raf = requestAnimationFrame(flush);
}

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
    "ui.canvas.sparkline_stroke",
    "ui.canvas.sparkline_smooth",
    "ui.canvas.sparkline_points",
  ];
  for (const k of keys) subscribeSetting(k, () => all.forEach(request));
  subscribeTheme(() => all.forEach(request));
}

/** One stacked line: a column of a MetricWindow (metricsStore's for the id, unless `window` gives another). */
export interface Series {
  key: "netIn" | "netOut" | "mem" | "cpu";
  color: Extract<SettingKey, `ui.color.${string}`>;
  window?: (id: string) => MetricWindow;
}

const serviceSeries: readonly Series[] = [
  { key: "netIn", color: "ui.color.net_in" },
  { key: "netOut", color: "ui.color.net_out" },
  { key: "mem", color: "ui.color.ram" },
  { key: "cpu", color: "ui.color.cpu" },
];

const GAP = 6;
const buf = { xs: new Float32Array(256), ys: new Float32Array(256) };

/** Bucket-average the window down to at most `points` values; returns how many were written. */
function downsample(w: MetricWindow, arr: Float32Array, points: number, out: Float32Array): number {
  const n = w.count;
  if (n === 0) return 0;
  const p = Math.min(points, n, out.length);
  for (let b = 0; b < p; b++) {
    const s = Math.floor((b * n) / p);
    const e = Math.max(s + 1, Math.floor(((b + 1) * n) / p));
    let sum = 0;
    for (let k = s; k < e; k++) sum += arr[w.at(k)]!;
    out[b] = sum / (e - s);
  }
  return p;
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

function draw(canvas: HTMLCanvasElement, id: string, series: readonly Series[]) {
  const ctx = canvas.getContext("2d");
  if (!ctx) return;
  const cssW = canvas.clientWidth;
  const cssH = canvas.clientHeight;
  if (!cssW || !cssH) return;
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
  const points = Math.max(2, getSetting("ui.canvas.sparkline_points"));
  ctx.lineWidth = lw;
  ctx.lineCap = "round";
  ctx.lineJoin = "round";
  const bandH = (cssH - GAP * (series.length - 1)) / series.length;
  const pad = lw / 2 + 0.5;

  series.forEach((s, i) => {
    const w = s.window?.(id) ?? metricsStore.get(id);
    // Fewer samples than the window: the line grows in from the right like a live trace.
    const filled = w.cap ? Math.min(1, w.count / w.cap) : 0;
    const x0 = pad + (cssW - 2 * pad) * (1 - filled);
    const spanX = cssW - pad - x0;
    const top = i * (bandH + GAP);
    ctx.strokeStyle = themedColor(getSetting(s.color)); // the theme adjusts ui.color.* (themes.css)
    const n = downsample(w, w[s.key], points, buf.ys);
    if (n < 2) {
      // No data yet: a quiet baseline in the series colour, so nothing pops in later.
      ctx.globalAlpha = 0.25;
      ctx.beginPath();
      ctx.moveTo(pad, top + bandH / 2);
      ctx.lineTo(cssW - pad, top + bandH / 2);
      ctx.stroke();
      ctx.globalAlpha = 1;
      return;
    }
    let lo = Infinity;
    let hi = -Infinity;
    for (let k = 0; k < n; k++) {
      lo = Math.min(lo, buf.ys[k]!);
      hi = Math.max(hi, buf.ys[k]!);
    }
    const range = hi - lo;
    const flat = !(range > Math.abs(hi) * 1e-3 + 1e-9);
    for (let k = 0; k < n; k++) {
      buf.xs[k] = x0 + (spanX * k) / (n - 1);
      const v = flat ? 0.5 : (buf.ys[k]! - lo) / range;
      buf.ys[k] = top + pad + (1 - v) * (bandH - 2 * pad);
    }
    stroke(ctx, buf.xs, buf.ys, n, smooth);
  });
}

/** Redraw every mounted sparkline (after a zoom, so they stay sharp). */
export function redrawSparklines() {
  all.forEach(request);
}

/** `series` defaults to the service's four (net in, net out, RAM, CPU); pass a stable (module-level) list. */
export function Sparklines({ id, className, series = serviceSeries }: { id: string; className?: string; series?: readonly Series[] }) {
  const ref = useRef<HTMLCanvasElement>(null);
  useEffect(() => {
    const c = ref.current;
    if (!c) return;
    const d = () => draw(c, id, series);
    all.add(d);
    request(d);
    const off = metricsStore.subscribe(id, () => request(d));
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
