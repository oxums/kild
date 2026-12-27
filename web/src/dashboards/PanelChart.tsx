// A panel's time-series chart on uPlot, styled like panel/TimeChart (same
// axes, fonts, gradient fill, imperative legend that follows the cursor) but
// with the panel palette's colours, several series, and line / area / bar /
// stacked area / step / indexed. A stacked chart's legend reads the raw values, not the sums.
// Cursors are synced across the panels of one dashboard. Series from an earlier
// time (kQL's compare) come last and are dashed, in the colour of their line.
import { useCallback, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import uPlot from "uplot";
import "uplot/dist/uPlot.min.css";
import { cn } from "@/lib/cn";
import { alignCursorPoints } from "@/panel/cursorPoints";
import { useSetting } from "@/settings/store";
import { PLOT_PAD, type AxisGroup } from "./axisGroup";
import { toIndex, stack, type TimeKind } from "./logic";
import { themedColor, tokenColor, useThemedColor } from "@/theme/colors";
import { useThemeVersion } from "@/theme/theme";

export interface PanelSeries {
  label: string;
  color: string;
  /** The same line from an earlier time (1: the first of them, 2: the next): dashed, over the others, never stacked. */
  past?: number;
}

function css(name: string) {
  return getComputedStyle(document.documentElement).getPropertyValue(name).trim() || "#888";
}
const alpha = (hex: string, a: string) => (/^#[0-9a-f]{6}$/i.test(hex) ? hex + a : "transparent");
const timeFmt = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
const tickTime = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
const tickDay = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
const DAY = 86_400_000;
/** How wide a label of axis i is drawn, px. */
const labelWidth = (u: uPlot, i: number, text: string) => {
  const { font } = u.axes[i]!;
  u.ctx.font = String(Array.isArray(font) ? font[0] : font);
  return u.ctx.measureText(text).width / devicePixelRatio;
};
// The y axis is as wide as its longest label (a fixed width clipped "0.75 req/s").
const fitAxis = (u: uPlot, values: string[] | null, i: number, cycle: number) => {
  const a = u.axes[i] as uPlot.Axis & { _size?: number };
  if (cycle > 1 && a._size) return a._size;
  return Math.ceil(8 + labelWidth(u, i, (values ?? []).reduce((m, v) => (v.length > m.length ? v : m), "")));
};
/** Y ticks drop a long unit they all share ("0.75 requests/s" reads "0.75"); the legend keeps it. */
export function tickLabels(splits: number[], fmt: (v: number) => string): string[] {
  const out = splits.map(fmt);
  const unit = out[0]?.match(/ (\S+)$/)?.[1];
  if (!unit || unit.length <= 3 || !out.every((s) => s.endsWith(` ${unit}`))) return out;
  return out.map((s) => s.slice(0, -unit.length - 1));
}
/** Points with no neighbour on either side: a line can't draw them, so they get a dot. */
export function isolated(ys: ArrayLike<number | null | undefined>, i0 = 0, i1 = ys.length - 1): number[] {
  const out: number[] = [];
  for (let i = i0; i <= i1; i++) if (ys[i] != null && ys[i - 1] == null && ys[i + 1] == null) out.push(i);
  return out;
}
/** With more layers than this the lines between them would cover their colours. */
const THIN_FROM = 12;
/** The most lines a legend names, however wide. */
const LEGEND_MAX = 6;
// Sizes read in steps of 1024, so their axis does too: 256 MiB, 512 MiB, 1 GiB, not 191, 381, 572 MiB.
const BYTE_STEPS = Array.from({ length: 60 }, (_, i) => 2 ** i);
// The dashes of the first, second and third earlier time, so two of them can be told apart.
const DASHES = [[6, 4], [2, 3], [10, 3, 2, 3]];
const dashOf = (past: number) => DASHES[(past - 1) % DASHES.length]!;
/** What is drawn for a kind: sums for a stacked chart, 100-based lines for an indexed one. `now` counts the series that are not from an earlier time. */
function drawn(kind: TimeKind, data: uPlot.AlignedData, now: number) {
  if (kind === "indexed") return { data: toIndex(data) };
  if (kind !== "stacked") return { data };
  const s = stack(data.slice(0, now + 1) as (number | null)[][]);
  return { data: [...s.data, ...data.slice(now + 1)], bands: s.bands };
}
// A time that would run over the chart's edge is left out, not cut ("04:40 P").
const timeTicks = (u: uPlot, splits: number[], i: number, _s: number, incr: number) =>
  splits.map((v) => {
    const t = (incr >= DAY ? tickDay : tickTime).format(v);
    const x = u.valToPos(v, "x", true) / devicePixelRatio;
    const half = labelWidth(u, i, t) / 2;
    return x < half || x + half > u.width ? "" : t;
  });

export function PanelChart({
  kind,
  data,
  series,
  fmt,
  bytes = false,
  syncKey,
  className,
  lead,
  trail,
  axes: group,
  clock = true,
  ticks = true,
  onZoom,
}: {
  kind: TimeKind;
  data: uPlot.AlignedData;
  series: PanelSeries[];
  fmt: (v: number) => string;
  /** The values are sizes in bytes. */
  bytes?: boolean;
  syncKey?: string;
  className?: string;
  /** At the start of the legend's row: the graph's name. */
  lead?: ReactNode;
  /** At its end: the graph's buttons. */
  trail?: ReactNode;
  /** The graphs it shares its time axis with. */
  axes?: AxisGroup;
  /** Shows the time under the cursor; one of several graphs does it for all. */
  clock?: boolean;
  /** Shows the times under the plot; the last of several graphs does it for all. */
  ticks?: boolean;
  /** Dragging over the plot picks a part of the time (ms). */
  onZoom?(from: number, to: number): void;
}) {
  const box = useRef<HTMLDivElement>(null);
  const plot = useRef<uPlot | null>(null);
  const values = useRef<(HTMLSpanElement | null)[]>([]);
  const when = useRef<HTMLSpanElement>(null);
  const sync = useSetting("ui.metrics.cursor_sync");
  const past = useSetting("ui.query.compare_opacity");
  const dragMin = useSetting("ui.query.zoom_min_drag");
  const now = series.filter((s) => !s.past).length;
  const dataRef = useRef(data);
  const fmtRef = useRef(fmt);
  const zoomRef = useRef(onZoom);
  const ticksRef = useRef(ticks);
  useLayoutEffect(() => {
    dataRef.current = data;
    fmtRef.current = kind === "indexed" ? (v) => String(Math.round(v)) : fmt;
    zoomRef.current = onZoom;
    ticksRef.current = ticks;
  });
  const zooms = !!onZoom;
  // The plot is rebuilt only when the series' colours or labels change; values flow through setData.
  const theme = useThemeVersion(); // palette colours and axes are re-resolved per theme
  const themed = useThemedColor(); // the legend's dots, likewise
  const colors = series.map((s) => s.color).join("\u0000");
  const labels = series.map((s) => s.label).join("\u0000");
  const pasts = series.map((s) => s.past ?? 0).join();
  // over bars of its own colour a line would be lost
  const inked = kind === "bar" && now === 1;

  const showLegend = useCallback((u: uPlot) => {
    // at rest the newest time that has a value: a shared time axis may end after this graph's data
    let i = u.cursor.idx ?? (u.data[0]?.length ? u.data[0].length - 1 : null);
    if (u.cursor.idx == null) for (; i && u.data.slice(1).every((c) => c[i!] == null); i--);
    values.current.forEach((el, k) => {
      if (!el) return;
      const v = i == null ? null : (kind === "indexed" ? u.data : dataRef.current)[k + 1]?.[i];
      el.textContent = v == null ? "–" : fmtRef.current(v);
    });
    if (when.current) {
      const t = u.cursor.idx != null ? u.data[0]?.[u.cursor.idx] : undefined;
      when.current.textContent = t != null ? timeFmt.format(t) : "";
    }
  }, [kind]);

  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const axis = { stroke: tokenColor("--color-fg-subtle"), font: `10px ${css("--font-mono")}`, grid: { stroke: tokenColor("--color-line"), width: 1 }, ticks: { show: false } };
    const bars = uPlot.paths.bars?.({ size: [0.7, 24], radius: 0.25 });
    const steps = uPlot.paths.stepped?.({ align: 1 });
    const first = drawn(kind, dataRef.current, now);
    const ls = labels.split("\u0000");
    const lines = colors ? colors.split("\u0000").map((color, i) => ({ color: themedColor(color), label: ls[i] ?? "", past: Number(pasts.split(",")[i]) })) : [];
    const pastAlpha = Math.round((past / 100) * 255).toString(16).padStart(2, "0");
    const self = {}; // this chart in its group: the plot itself does not exist yet when its axes are measured
    const u = new uPlot(
      {
        width: el.clientWidth,
        height: Math.max(40, el.clientHeight),
        ms: 1,
        padding: [6, PLOT_PAD, 0, 0],
        legend: { show: false },
        bands: first.bands,
        cursor: { sync: sync && syncKey ? { key: syncKey } : undefined, drag: { x: zooms, y: false, setScale: false, dist: dragMin }, points: { size: 6, width: 2 } },
        scales: {
          y: {
            range: (_u, min, max) => {
              if (kind !== "indexed") return [Math.min(0, min), max > 0 ? max * 1.15 : 1];
              const pad = (max - min) * 0.1 || 10; // form is the point here, so the lines take the whole height
              return [min - pad, max + pad];
            },
          },
        },
        axes: [
          { ...axis, space: 80, size: () => (ticksRef.current ? 20 : 4), values: (...a) => (ticksRef.current ? timeTicks(...a) : a[1].map(() => "")) },
          { ...axis, size: group ? (u, values, i, cycle) => (cycle > 1 ? group.width : group.fit(self, fitAxis(u, values, i, 0))) : fitAxis, space: 24, incrs: bytes && kind !== "indexed" ? BYTE_STEPS : undefined, values: (_u, splits) => tickLabels(splits, fmtRef.current) },
        ],
        series: [
          {},
          ...lines.map((s) => ({
            label: s.label,
            stroke: s.past ? (inked ? tokenColor("--color-fg") : alpha(s.color, pastAlpha)) : s.color,
            dash: s.past ? dashOf(s.past) : undefined,
            width: kind === "stacked" && now > THIN_FROM ? 0.5 : s.past || kind === "stacked" ? 1.5 : kind === "bar" ? 0 : 2,
            // dense charts draw no dots, but a lone point between gaps would vanish without one
            points: kind === "bar" && !s.past ? { show: false } : { show: false, size: 5, width: 0, fill: s.color, filter: (up: uPlot, si: number) => { const ix = isolated(up.data[si] ?? []); return ix.length ? ix : null; } },
            spanGaps: false,
            paths: s.past ? (kind === "step" ? steps : undefined) : kind === "bar" ? bars : kind === "step" ? steps : undefined,
            // every line gets a soft gradient under it, fainter the more lines share the chart
            fill: s.past || kind === "indexed"
              ? undefined
              : kind === "bar"
                ? alpha(s.color, "cc")
                : kind === "stacked"
                  ? alpha(s.color, "66") // a band per layer: flat fills read as parts of one whole
                : (up: uPlot) => {
                    const g = up.ctx.createLinearGradient(0, up.bbox.top, 0, up.bbox.top + up.bbox.height);
                    g.addColorStop(0, alpha(s.color, kind === "area" ? "55" : now === 1 ? "30" : now <= 3 ? "1c" : "10"));
                    g.addColorStop(1, alpha(s.color, "00"));
                    return g;
                  },
          })),
        ],
        hooks: {
          setCursor: [showLegend, alignCursorPoints],
          setData: [showLegend],
          setSelect: [
            (u) => {
              const { left, width } = u.select;
              // the synced graphs show the selection too; the one under the pointer asks for the zoom
              if (width > 0 && u.cursor.event) zoomRef.current?.(Math.round(u.posToVal(left, "x")), Math.round(u.posToVal(left + width, "x")));
              if (width > 0) u.setSelect({ left: 0, top: 0, width: 0, height: 0 }, false);
            },
          ],
        },
      },
      first.data as uPlot.AlignedData,
      el,
    );
    // not before its own first draw, which has no time scale yet: a redraw would take that nothing for the scale
    const leave = group?.join(self, () => u.scales.x?.min != null && u.redraw(true, true));
    plot.current = u;
    showLegend(u);
    const ro = new ResizeObserver(() => u.setSize({ width: el.clientWidth, height: Math.max(40, el.clientHeight) }));
    ro.observe(el);
    return () => {
      ro.disconnect();
      leave?.();
      u.destroy();
      plot.current = null;
    };
  }, [kind, colors, labels, pasts, inked, now, past, sync, syncKey, showLegend, theme, group, zooms, dragMin, bytes]);

  useEffect(() => {
    plot.current?.setData(drawn(kind, data, now).data as uPlot.AlignedData);
  }, [data, kind, now]);

  // the times move to the last graph when one is added: a redraw, for a chart made anew would blink
  useEffect(() => {
    const u = plot.current;
    if (u?.scales.x?.min != null) u.redraw(false, true);
  }, [ticks]);

  // What does not fit the legend's row is counted there: a line nothing names would be a riddle.
  const legend = useRef<HTMLDivElement>(null);
  const [out, setOut] = useState<string[]>([]);
  useEffect(() => {
    const el = legend.current;
    if (!el || typeof IntersectionObserver === "undefined") return;
    const names = labels.split("\u0000");
    const items = [...el.children];
    const gone = new Set<number>();
    // an observer, for the values change while the pointer moves: measuring them would lay the page out each time
    const seen = new IntersectionObserver(
      (es) => {
        for (const e of es) gone[e.isIntersecting ? "delete" : "add"](items.indexOf(e.target));
        setOut([...gone].sort((a, b) => a - b).map((i) => names[i]!));
      },
      { root: el, threshold: 0.5 },
    );
    items.forEach((x) => seen.observe(x));
    return () => seen.disconnect();
  }, [labels]);
  const more = [...out, ...series.slice(LEGEND_MAX).map((s) => s.label)];

  const empty = !data[0]?.length;
  return (
    <div className={cn("flex min-h-0 flex-col gap-1", className)}>
      <div className={cn("flex min-w-0 shrink-0 items-center gap-3 text-2xs", trail ? "h-6" : "h-4 overflow-hidden")}>
        {lead}
        <span ref={clock ? when : undefined} className="shrink-0 font-mono text-fg-subtle tabular-nums" />
        {/* wraps in one line's height: what does not fit is left out whole, not cut or drawn over the next */}
        <div ref={legend} className="@container flex h-4 min-w-0 flex-1 flex-wrap items-center [justify-content:safe_flex-end] gap-x-3 overflow-hidden" title={series.length > 1 ? series.map((s) => s.label).join(", ") : undefined}>
          {series.slice(0, LEGEND_MAX).map((s, k) => (
            <span key={`${s.label}-${k}`} className="inline-flex h-4 min-w-0 items-center gap-1">
              {s.past ? (
                <svg aria-hidden width={18} height={2} className="shrink-0" style={{ opacity: inked ? 1 : past / 100 }}>
                  <line x2={18} y1={1} y2={1} stroke={inked ? "var(--color-fg)" : themed(s.color)} strokeWidth={1.5} strokeDasharray={dashOf(s.past).join(" ")} />
                </svg>
              ) : (
                <span className="size-1.5 shrink-0 rounded-full" style={{ background: themed(s.color) }} />
              )}
              {series.length > 1 && <span className="max-w-28 min-w-0 shrink-[1000] truncate text-fg-subtle" title={s.label}>{s.label}</span>}
              <span
                ref={(n) => {
                  values.current[k] = n;
                }}
                className={cn("truncate text-right font-mono text-fg tabular-nums", kind === "indexed" ? "@min-[5rem]:min-w-[3ch]" : "@min-[5rem]:min-w-[6ch]")}
              />
            </span>
          ))}
        </div>
        {more.length > 0 && (
          <span className="shrink-0 text-fg-subtle tabular-nums" title={more.join(", ")}>
            +{more.length}
          </span>
        )}
        {trail}
      </div>
      <div className="relative min-h-0 flex-1">
        <div ref={box} className={cn("absolute inset-0 [&_.u-over]:cursor-crosshair [&_.u-select]:bg-[var(--color-accent)]! [&_.u-select]:opacity-15", empty && "invisible")} />
        {empty && <div className="absolute inset-0 grid place-items-center text-2xs text-fg-subtle">No data in this range</div>}
      </div>
    </div>
  );
}
