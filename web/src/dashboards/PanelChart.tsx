// A panel's time-series chart on uPlot, styled like panel/TimeChart (same
// axes, fonts, gradient fill, imperative legend that follows the cursor) but
// with the panel palette's colours, several series, and line / area / bar /
// stacked area / step. A stacked chart's legend reads the raw values, not the sums.
// Cursors are synced across the panels of one dashboard.
import { useCallback, useEffect, useLayoutEffect, useRef } from "react";
import uPlot from "uplot";
import "uplot/dist/uPlot.min.css";
import { cn } from "@/lib/cn";
import { alignCursorPoints } from "@/panel/cursorPoints";
import { useSetting } from "@/settings/store";
import { stack, type TimeKind } from "./logic";
import { themedColor, tokenColor, useThemedColor } from "@/theme/colors";
import { useThemeVersion } from "@/theme/theme";

export interface PanelSeries {
  label: string;
  color: string;
}

function css(name: string) {
  return getComputedStyle(document.documentElement).getPropertyValue(name).trim() || "#888";
}
const alpha = (hex: string, a: string) => (/^#[0-9a-f]{6}$/i.test(hex) ? hex + a : "transparent");
const timeFmt = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
const tickTime = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
const tickDay = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
const DAY = 86_400_000;
// The y axis is as wide as its longest label (a fixed width clipped "0.75 req/s").
const fitAxis = (u: uPlot, values: string[] | null, i: number, cycle: number) => {
  const a = u.axes[i] as uPlot.Axis & { _size?: number };
  if (cycle > 1 && a._size) return a._size;
  const longest = (values ?? []).reduce((m, v) => (v.length > m.length ? v : m), "");
  u.ctx.font = String(Array.isArray(a.font) ? a.font[0] : a.font);
  return Math.ceil(8 + u.ctx.measureText(longest).width / devicePixelRatio);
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
const timeTicks = (_u: uPlot, splits: number[], _i: number, _s: number, incr: number) => splits.map((v) => (incr >= DAY ? tickDay : tickTime).format(v));

export function PanelChart({
  kind,
  data,
  series,
  fmt,
  syncKey,
  className,
}: {
  kind: TimeKind;
  data: uPlot.AlignedData;
  series: PanelSeries[];
  fmt: (v: number) => string;
  syncKey?: string;
  className?: string;
}) {
  const box = useRef<HTMLDivElement>(null);
  const plot = useRef<uPlot | null>(null);
  const values = useRef<(HTMLSpanElement | null)[]>([]);
  const when = useRef<HTMLSpanElement>(null);
  const sync = useSetting("ui.metrics.cursor_sync");
  const dataRef = useRef(data);
  const fmtRef = useRef(fmt);
  useLayoutEffect(() => {
    dataRef.current = data;
    fmtRef.current = fmt;
  });
  // The plot is rebuilt only when the series' colours or labels change; values flow through setData.
  const theme = useThemeVersion(); // palette colours and axes are re-resolved per theme
  const themed = useThemedColor(); // the legend's dots, likewise
  const colors = series.map((s) => s.color).join("\u0000");
  const labels = series.map((s) => s.label).join("\u0000");

  const showLegend = useCallback((u: uPlot) => {
    const i = u.cursor.idx ?? (u.data[0]?.length ? u.data[0].length - 1 : null);
    values.current.forEach((el, k) => {
      if (!el) return;
      const v = i == null ? null : dataRef.current[k + 1]?.[i];
      el.textContent = v == null ? "–" : fmtRef.current(v);
    });
    if (when.current) {
      const t = u.cursor.idx != null ? u.data[0]?.[u.cursor.idx] : undefined;
      when.current.textContent = t != null ? timeFmt.format(t) : "";
    }
  }, []);

  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const axis = { stroke: tokenColor("--color-fg-subtle"), font: `10px ${css("--font-mono")}`, grid: { stroke: tokenColor("--color-line"), width: 1 }, ticks: { show: false } };
    const bars = uPlot.paths.bars?.({ size: [0.7, 24], radius: 0.25 });
    const steps = uPlot.paths.stepped?.({ align: 1 });
    const stacked = kind === "stacked" ? stack(dataRef.current) : null;
    const ls = labels.split("\u0000");
    const lines = colors ? colors.split("\u0000").map((color, i) => ({ color: themedColor(color), label: ls[i] ?? "" })) : [];
    const u = new uPlot(
      {
        width: el.clientWidth,
        height: Math.max(40, el.clientHeight),
        ms: 1,
        padding: [6, 6, 0, 0],
        legend: { show: false },
        bands: stacked?.bands,
        cursor: { sync: sync && syncKey ? { key: syncKey } : undefined, drag: { x: false, y: false }, points: { size: 6, width: 2 } },
        scales: { y: { range: (_u, min, max) => [Math.min(0, min), max > 0 ? max * 1.15 : 1] } },
        axes: [
          { ...axis, space: 80, size: 20, values: timeTicks },
          { ...axis, size: fitAxis, space: 24, values: (_u, splits) => tickLabels(splits, fmtRef.current) },
        ],
        series: [
          {},
          ...lines.map((s) => ({
            label: s.label,
            stroke: s.color,
            width: kind === "bar" ? 0 : kind === "stacked" ? 1.5 : 2,
            // dense charts draw no dots, but a lone point between gaps would vanish without one
            points: kind === "bar" ? { show: false } : { show: false, size: 5, width: 0, fill: s.color, filter: (up: uPlot, si: number) => { const ix = isolated(up.data[si] ?? []); return ix.length ? ix : null; } },
            spanGaps: false,
            paths: kind === "bar" ? bars : kind === "step" ? steps : undefined,
            // every line gets a soft gradient under it, fainter the more lines share the chart
            fill:
              kind === "bar"
                ? alpha(s.color, "cc")
                : kind === "stacked"
                  ? alpha(s.color, "66") // a band per layer: flat fills read as parts of one whole
                : (up: uPlot) => {
                    const g = up.ctx.createLinearGradient(0, up.bbox.top, 0, up.bbox.top + up.bbox.height);
                    g.addColorStop(0, alpha(s.color, kind === "area" ? "55" : lines.length === 1 ? "30" : lines.length <= 3 ? "1c" : "10"));
                    g.addColorStop(1, alpha(s.color, "00"));
                    return g;
                  },
          })),
        ],
        hooks: { setCursor: [showLegend, alignCursorPoints], setData: [showLegend] },
      },
      (stacked?.data ?? dataRef.current) as uPlot.AlignedData,
      el,
    );
    plot.current = u;
    showLegend(u);
    const ro = new ResizeObserver(() => u.setSize({ width: el.clientWidth, height: Math.max(40, el.clientHeight) }));
    ro.observe(el);
    return () => {
      ro.disconnect();
      u.destroy();
      plot.current = null;
    };
  }, [kind, colors, labels, sync, syncKey, showLegend, theme]);

  useEffect(() => {
    plot.current?.setData((kind === "stacked" ? stack(data).data : data) as uPlot.AlignedData);
  }, [data, kind]);

  const empty = !data[0]?.length;
  return (
    <div className={cn("flex min-h-0 flex-col gap-1", className)}>
      <div className="flex h-4 min-w-0 shrink-0 items-center gap-3 overflow-hidden text-2xs">
        <span ref={when} className="shrink-0 font-mono text-fg-subtle tabular-nums" />
        <span className="flex-1" />
        {series.slice(0, 6).map((s, k) => (
          <span key={`${s.label}-${k}`} className="inline-flex min-w-0 items-center gap-1">
            <span className="size-1.5 shrink-0 rounded-full" style={{ background: themed(s.color) }} />
            {series.length > 1 && <span className="max-w-24 shrink-0 truncate text-fg-subtle">{s.label}</span>}
            <span
              ref={(n) => {
                values.current[k] = n;
              }}
              className="min-w-[6ch] text-right font-mono whitespace-nowrap text-fg tabular-nums"
            />
          </span>
        ))}
        {series.length > 6 && <span className="shrink-0 text-fg-subtle">+{series.length - 6}</span>}
      </div>
      <div className="relative min-h-0 flex-1">
        <div ref={box} className={cn("absolute inset-0 [&_.u-over]:cursor-crosshair", empty && "invisible")} />
        {empty && <div className="absolute inset-0 grid place-items-center text-2xs text-fg-subtle">No data in this range</div>}
      </div>
    </div>
  );
}
