// Latency heatmap: one column per step, one row per bucket (log-spaced, so
// equal heights), cell strength on a log scale, with percentile lines drawn
// over it. Painted on a canvas (thousands of cells); the hover readout is
// DOM. The incomplete last step is hatched so a half-filled bucket does not
// read as a drop.
// It joins the linked cursors of the uPlot charts beside it: their cursor marks
// its column, and hovering it moves theirs.
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import uPlot from "uplot";
import { PLOT_PAD, type AxisGroup } from "@/dashboards/axisGroup";
import { useSetting } from "@/settings/store";
import { cn } from "@/lib/cn";
import { themedColor, tokenColor } from "@/theme/colors";
import { useThemeVersion } from "@/theme/theme";
import { fmtMs, fmtUnit, intensity, line, type HeatGrid, type LineKey } from "./heat";

const timeFmt = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
const tickTime = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
const AXIS_NEED = 52;

export interface HeatLine {
  key: LineKey;
  color: string;
}

export function Heatmap({
  grid,
  lines,
  unit = "ms",
  stepMs,
  incompleteFromMs,
  className,
  syncKey,
  axes: group,
  ticks = true,
  onZoom,
}: {
  grid: HeatGrid;
  lines: HeatLine[];
  unit?: string;
  stepMs: number;
  incompleteFromMs?: number;
  className?: string;
  /** The charts whose cursor it shares. */
  syncKey?: string;
  /** The graphs it shares its time axis with. */
  axes?: AxisGroup;
  /** Shows the times under the cells. */
  ticks?: boolean;
  /** Dragging picks a part of the time (ms). */
  onZoom?(from: number, to: number): void;
}) {
  const [AXIS_W, setAxisW] = useState(AXIS_NEED);
  const AXIS_H = ticks ? 18 : 4;
  const [marked, setMarked] = useState<number>(); // the time under another chart's cursor
  const [drag, setDrag] = useState<{ from: number; to: number }>(); // px from the plot's left
  const sync = useSetting("ui.metrics.cursor_sync");
  const dragMin = useSetting("ui.query.zoom_min_drag");
  const key = sync ? syncKey : undefined;
  const box = useRef<HTMLDivElement>(null);
  const canvas = useRef<HTMLCanvasElement>(null);
  const [size, setSize] = useState({ w: 0, h: 0 });
  const [hover, setHover] = useState<{ t: number; b: number; x: number; y: number } | null>(null);
  const theme = useThemeVersion();
  const fmt = (v: number) => (unit === "ms" ? fmtMs(v) : fmtUnit(v, unit));

  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setSize({ w: el.clientWidth, h: el.clientHeight }));
    ro.observe(el);
    setSize({ w: el.clientWidth, h: el.clientHeight });
    return () => ro.disconnect();
  }, []);

  useLayoutEffect(() => {
    if (!group) return;
    const self = {};
    const leave = group.join(self, () => setAxisW(group.width));
    // oxlint-disable-next-line react/set-state-in-effect -- the width all graphs of the group agree on, before they are painted
    setAxisW(group.fit(self, AXIS_NEED));
    return () => {
      leave();
      setAxisW(AXIS_NEED);
    };
  }, [group]);

  useEffect(() => {
    if (!key) return;
    const client = { mark: setMarked, pub: (type: string, src: uPlot, x: number) => type === "mousemove" && setMarked(x < 0 ? undefined : (src.cursor.sync?.values?.[0] ?? undefined)) };
    const s = uPlot.sync(key);
    s.sub(client as unknown as uPlot);
    return () => s.unsub(client as unknown as uPlot);
  }, [key]);
  /** Puts the other charts' cursors at a time, or takes them away. */
  const tell = (t?: number) => {
    if (!key) return;
    // (a uPlot is a plain object, so instanceof does not find it; the other heatmaps have mark)
    for (const p of uPlot.sync(key).plots as (uPlot | { mark(t?: number): void })[])
      if ("mark" in p) p.mark(t);
      else p.setCursor({ left: t == null ? -10 : p.valToPos(t, "x"), top: -10 });
  };

  const nT = grid.times.length;
  const nB = grid.buckets.length;
  const plotW = Math.max(0, size.w - AXIS_W - (group ? PLOT_PAD : 0));
  const plotH = Math.max(0, size.h - AXIS_H);
  const cw = nT ? plotW / nT : 0;
  const rh = nB ? plotH / nB : 0;
  // y of a value: bucket row plus its log position inside the bucket
  const yOf = (v: number) => {
    let b = grid.buckets.findIndex((x) => v < x.hi);
    if (b < 0) b = nB - 1;
    const { lo, hi } = grid.buckets[b]!;
    const f = Number.isFinite(hi) && lo > 0 && hi > lo ? Math.log(Math.max(v, lo) / lo) / Math.log(hi / lo) : 0.5;
    return plotH - (b + Math.min(1, Math.max(0, f))) * rh;
  };

  useEffect(() => {
    const c = canvas.current;
    if (!c || !size.w || !size.h) return;
    const dpr = window.devicePixelRatio || 1;
    c.width = size.w * dpr;
    c.height = size.h * dpr;
    const g = c.getContext("2d");
    if (!g) return;
    g.setTransform(dpr, 0, 0, dpr, 0, 0);
    g.clearRect(0, 0, size.w, size.h);
    const cell = tokenColor("--color-accent");
    const fg = tokenColor("--color-fg-subtle");
    const gridLine = tokenColor("--color-line");
    g.font = `10px ${getComputedStyle(document.documentElement).getPropertyValue("--font-mono") || "monospace"}`;
    // cells
    g.fillStyle = cell;
    const gap = rh > 4 ? 1 : 0; // rows too low for a gap would be stripes
    for (let t = 0; t < nT; t++) {
      const row = grid.cells[t];
      for (let b = 0; b < nB; b++) {
        const a = intensity(row?.[b] ?? 0, grid.max);
        if (!a) continue;
        g.globalAlpha = a;
        g.fillRect(AXIS_W + t * cw + 0.5, plotH - (b + 1) * rh + gap / 2, Math.max(1, cw - 1), Math.max(1, rh - gap));
      }
    }
    g.globalAlpha = 1;
    // the incomplete step, hatched
    if (incompleteFromMs != null) {
      const i = grid.times.findIndex((t) => t >= incompleteFromMs);
      if (i >= 0) {
        g.save();
        g.beginPath();
        g.rect(AXIS_W + i * cw, 0, plotW - i * cw, plotH);
        g.clip();
        g.strokeStyle = gridLine;
        for (let x = AXIS_W + i * cw - plotH; x < AXIS_W + plotW; x += 6) {
          g.beginPath();
          g.moveTo(x, plotH);
          g.lineTo(x + plotH, 0);
          g.stroke();
        }
        g.restore();
      }
    }
    // percentile lines
    for (const l of lines) {
      const vs = line(grid, l.key);
      g.strokeStyle = themedColor(l.color);
      g.lineWidth = 2;
      g.lineJoin = "round";
      g.beginPath();
      let pen = false;
      vs.forEach((v, t) => {
        if (v == null) {
          pen = false;
          return;
        }
        const x = AXIS_W + (t + 0.5) * cw;
        const y = yOf(v);
        if (pen) g.lineTo(x, y);
        else g.moveTo(x, y);
        pen = true;
      });
      g.stroke();
    }
    // axes: about one label per 28px of rows, at bucket edges
    g.fillStyle = fg;
    g.textAlign = "right";
    g.textBaseline = "middle";
    const every = Math.max(1, Math.ceil(28 / Math.max(rh, 1)));
    for (let b = 0; b < nB; b += every) if (plotH - b * rh > 5) g.fillText(fmt(grid.buckets[b]!.lo), AXIS_W - 6, plotH - b * rh);
    g.textAlign = "center";
    g.textBaseline = "alphabetic";
    const everyT = Math.max(1, Math.ceil(80 / Math.max(cw, 1)));
    for (let t = 0; ticks && t < nT; t += everyT) if (AXIS_W + (t + 0.5) * cw < size.w - 24) g.fillText(tickTime.format(grid.times[t]), AXIS_W + (t + 0.5) * cw, size.h - 4);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- yOf and fmt follow grid, size and unit
  }, [grid, lines, size, theme, incompleteFromMs, unit, AXIS_W, AXIS_H]);

  const leave = () => {
    if (hover) tell();
    setHover(null);
  };
  const timeAt = (x: number) => Math.round((grid.times[0] ?? 0) + (x / Math.max(1, cw)) * stepMs);
  const onDown = (e: React.PointerEvent) => {
    const x = e.clientX - box.current!.getBoundingClientRect().left - AXIS_W;
    if (!onZoom || e.button !== 0 || e.pointerType === "touch" || x < 0 || !cw) return;
    box.current!.setPointerCapture(e.pointerId);
    setDrag({ from: x, to: x });
  };
  const onUp = () => {
    if (drag && Math.abs(drag.to - drag.from) >= dragMin) onZoom?.(timeAt(Math.min(drag.from, drag.to)), timeAt(Math.max(drag.from, drag.to)));
    setDrag(undefined);
  };
  const markedAt = marked == null || hover ? -1 : grid.times.findLastIndex((t) => t <= marked);
  const onMove = (e: React.PointerEvent) => {
    const r = box.current!.getBoundingClientRect();
    const x = e.clientX - r.left - AXIS_W;
    const y = plotH - (e.clientY - r.top);
    if (drag) setDrag({ from: drag.from, to: Math.min(plotW, Math.max(0, x)) });
    if (x < 0 || x > plotW || y < 0 || !cw || !rh) return leave();
    tell(grid.times[Math.min(nT - 1, Math.floor(x / cw))]);
    setHover({ t: Math.min(nT - 1, Math.floor(x / cw)), b: Math.min(nB - 1, Math.floor(y / rh)), x: e.clientX - r.left, y: e.clientY - r.top });
  };

  const hv = hover && grid.cells[hover.t] ? { time: grid.times[hover.t], bucket: grid.buckets[hover.b], count: grid.cells[hover.t]?.[hover.b] ?? 0 } : null;
  return (
    <div ref={box} className={cn("relative min-h-0 [&_canvas]:cursor-crosshair", className)} onPointerDown={onDown} onPointerMove={onMove} onPointerUp={onUp} onPointerCancel={() => setDrag(undefined)} onPointerLeave={leave}>
      <canvas ref={canvas} className="absolute inset-0 size-full" />
      {markedAt >= 0 && <div aria-hidden className="pointer-events-none absolute top-0 border-l border-dashed border-fg-subtle" style={{ left: AXIS_W + (markedAt + 0.5) * cw, height: plotH }} />}
      {drag && <div aria-hidden className="pointer-events-none absolute top-0 bg-[var(--color-accent)] opacity-15" style={{ left: AXIS_W + Math.min(drag.from, drag.to), width: Math.abs(drag.to - drag.from), height: plotH }} />}
      {!nB && <div className="absolute inset-0 grid place-items-center text-2xs text-fg-subtle">No requests in this range</div>}
      {hv && hv.bucket && (
        <div
          className="pointer-events-none absolute z-10 rounded-sm bg-overlay px-2 py-1 font-mono text-2xs whitespace-nowrap text-fg shadow-pop backdrop-blur-xl"
          style={{ left: Math.min(hover!.x + 12, size.w - 170), top: Math.max(0, hover!.y - 44) }}
        >
          <div className="text-fg-subtle">
            {timeFmt.format(hv.time)} · {stepMs >= 60_000 ? `${stepMs / 60_000}min` : `${stepMs / 1000}s`}
          </div>
          <div>
            {fmt(hv.bucket.lo)} to {Number.isFinite(hv.bucket.hi) ? fmt(hv.bucket.hi) : "more"}: <span className="tabular-nums">{fmtUnit(hv.count)}</span>
          </div>
        </div>
      )}
    </div>
  );
}

/** The histogram view: every step merged, one bar per bucket. */
export function HistogramBars({ bars, unit = "ms", className }: { bars: { lo: number; hi: number; count: number }[]; unit?: string; className?: string }) {
  const [hover, setHover] = useState<number | null>(null);
  const max = Math.max(1, ...bars.map((b) => b.count));
  const fmt = (v: number) => (unit === "ms" ? fmtMs(v) : fmtUnit(v, unit));
  if (!bars.length) return <div className={cn("grid place-items-center text-2xs text-fg-subtle", className)}>No requests in this range</div>;
  const labelEvery = Math.max(1, Math.ceil(bars.length / 8));
  return (
    <div className={cn("flex min-h-0 flex-col gap-1", className)}>
      <div className="flex h-4 items-center justify-end font-mono text-2xs text-fg-subtle tabular-nums">
        {hover != null && bars[hover] ? `${fmt(bars[hover].lo)} to ${Number.isFinite(bars[hover].hi) ? fmt(bars[hover].hi) : "more"}: ${fmtUnit(bars[hover].count)}` : `${fmtUnit(bars.reduce((a, b) => a + b.count, 0))} in all`}
      </div>
      <div className="flex min-h-0 flex-1 items-end gap-px" onPointerLeave={() => setHover(null)}>
        {bars.map((b, i) => (
          <div key={i} className="flex h-full min-w-0 flex-1 items-end" onPointerEnter={() => setHover(i)}>
            <div
              className={cn("w-full origin-bottom rounded-t-[2px] bg-[var(--color-accent)] transition-[opacity,height] duration-[calc(220ms*var(--k-dur,1))] ease-out", hover != null && hover !== i && "opacity-45")}
              style={{ height: `${Math.max(b.count > 0 ? 2 : 0, (b.count / max) * 100)}%` }}
            />
          </div>
        ))}
      </div>
      <div className="flex gap-px font-mono text-2xs text-fg-subtle">
        {bars.map((b, i) => (
          <div key={i} className="min-w-0 flex-1 overflow-visible text-center whitespace-nowrap">
            {i % labelEvery === 0 ? fmt(b.lo) : ""}
          </div>
        ))}
      </div>
    </div>
  );
}
