// A time-series chart on uPlot (https://github.com/leeoniya/uPlot): canvas,
// tiny, fast enough for live 1 s updates. Sized by a ResizeObserver on a
// fixed-height wrapper (no resize feedback loop), cursors synced across charts
// with the same key, and a legend in the header that follows the cursor
// (updated imperatively, never a React render per mouse move).
import { useEffect, useLayoutEffect, useRef } from "react";
import uPlot from "uplot";
import "uplot/dist/uPlot.min.css";
import { cn } from "@/lib/cn";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { alignCursorPoints } from "./cursorPoints";
import type { SettingKey } from "@/settings/defs.gen";
import { useSetting, useSettingReader } from "@/settings/store";
import { tokenColor } from "@/theme/colors";
import { useThemeVersion } from "@/theme/theme";

/** How a TimeChart draws its series: soft gradient under a line, the bare line, steps, or bars. */
export type ChartStyle = "area" | "line" | "step" | "bar";

export interface ChartSeries {
  label: string;
  color: Extract<SettingKey, `ui.color.${string}`>;
  fmt: (v: number) => string;
  /** Where the scale always ends, for a share of something: 100 for per cent. */
  top?: number;
}

function alpha(hex: string, a: string) {
  return /^#[0-9a-f]{6}$/i.test(hex) ? hex + a : "transparent";
}

/** A ui.color.* setting's theme token ("ui.color.net_in" → "--color-net-in"). */
const tokenOf = (key: string) => `--color-${key.slice(9).replace("_", "-")}`;

function css(name: string) {
  return getComputedStyle(document.documentElement).getPropertyValue(name).trim() || "#888";
}

const timeFmt = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" });
const tickTime = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
const tickDay = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
const DAY = 86_400_000;
// One-line ticks: uPlot's default adds a second date line that the compact axis would clip.
const timeTicks = (_u: uPlot, splits: number[], _i: number, _space: number, incr: number) =>
  splits.map((v) => (incr >= DAY ? tickDay : tickTime).format(v));

/** Running sums for a stacked chart: series k is drawn at the sum of series 1..k (uPlot's stacking recipe); the legend keeps the raw values. */
function stack(d: uPlot.AlignedData): uPlot.AlignedData {
  let acc: (number | null | undefined)[] | null = null;
  return [d[0], ...d.slice(1).map((col) => (acc = Array.from(col, (v, i) => (v ?? 0) + (acc?.[i] ?? 0))))] as uPlot.AlignedData;
}

export function TimeChart({
  title,
  data,
  series,
  height,
  syncKey,
  className,
  compact,
  style = "area",
  stacked,
  menu,
}: {
  title: string;
  /** [times in ms, ...one array per series]. */
  data: uPlot.AlignedData;
  series: ChartSeries[];
  height: number;
  syncKey?: string;
  className?: string;
  /** Small multiples: values without labels, lighter axes. */
  compact?: boolean;
  /** How the series are drawn (setting ui.metrics.chart_style). */
  style?: ChartStyle;
  /** Stack the series (parts of one total, the first at the bottom); hover shows each part's own value. */
  stacked?: boolean;
  /** Its context menu. */
  menu?: () => MenuEntry[];
}) {
  const box = useRef<HTMLDivElement>(null);
  const plot = useRef<uPlot | null>(null);
  const values = useRef<(HTMLSpanElement | null)[]>([]);
  const when = useRef<HTMLSpanElement>(null);
  const sync = useSetting("ui.metrics.cursor_sync");
  // Re-create when a series colour changes (canvas needs real colour strings).
  // Colours come from the theme's tokens (themes adjust the user's colours), resolved per theme.
  const theme = useThemeVersion();
  const get = useSettingReader(); // any series' colour, not just the four the chart started with
  const colors = series.map((s) => get(s.color)).join() + theme;
  const dataRef = useRef(data);
  const seriesRef = useRef(series);
  useLayoutEffect(() => {
    dataRef.current = data;
    seriesRef.current = series;
  });

  const showLegend = (u: uPlot) => {
    const i = u.cursor.idx ?? (u.data[0]?.length ? u.data[0].length - 1 : null);
    seriesRef.current.forEach((s, k) => {
      const el = values.current[k];
      const v = i == null ? null : dataRef.current[k + 1]?.[i]; // the raw value, also when stacked
      if (el) el.textContent = v == null ? "–" : s.fmt(v);
    });
    if (when.current) {
      const t = u.cursor.idx != null ? u.data[0]?.[u.cursor.idx] : undefined;
      when.current.textContent = t != null ? timeFmt.format(t) : "";
    }
  };

  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const axis = {
      stroke: tokenColor("--color-fg-subtle"),
      font: `10px ${css("--font-mono")}`,
      grid: { stroke: tokenColor("--color-line"), width: 1 },
      ticks: { show: false },
    };
    // several series' bars sit side by side in each step (uPlot bars align -1 | 0 | 1)
    const pathsFor = (i: number) =>
      style === "step" ? uPlot.paths.stepped?.({ align: 1 }) : style === "bar" ? uPlot.paths.bars?.({ size: [series.length > 1 ? 0.4 : 0.7, 16], radius: 0.25, align: series.length > 1 ? (i ? 1 : -1) : 0 }) : undefined;
    const opts: uPlot.Options = {
      width: el.clientWidth,
      height,
      ms: 1,
      padding: [8, 4, 0, 0],
      legend: { show: false },
      cursor: {
        sync: sync && syncKey ? { key: syncKey } : undefined,
        drag: { x: false, y: false },
        points: { size: 6, width: 2 },
      },
      scales: { y: { range: (_u, min, max) => [Math.min(0, min), series[0]?.top ? series[0].top * 1.04 : max > 0 ? max * 1.15 : 1] } },
      axes: [
        { ...axis, space: compact ? 90 : 64, size: compact ? 18 : 22, values: timeTicks },
        { ...axis, size: compact ? 44 : 52, space: compact ? 24 : 28, values: (_u, splits) => splits.map((v) => seriesRef.current[0]!.fmt(v)) },
      ],
      series: [
        {},
        ...series.map((s, i) => {
          const c = tokenColor(tokenOf(s.color));
          return {
            label: s.label,
            stroke: c,
            width: style === "bar" ? 0 : 1.5,
            points: { show: false },
            paths: pathsFor(i),
            fill: style === "line" ? undefined : style === "bar" ? alpha(c, "cc") : (u: uPlot) => {
              const g = u.ctx.createLinearGradient(0, u.bbox.top, 0, u.bbox.top + u.bbox.height);
              g.addColorStop(0, alpha(c, "38"));
              g.addColorStop(1, alpha(c, "00"));
              return g;
            },
          };
        }),
      ],
      // Stacked: each band fills down to the series under it, not to zero.
      bands: stacked ? series.slice(1).map((_, i): uPlot.Band => ({ series: [i + 2, i + 1] })) : undefined,
      hooks: { setCursor: [showLegend, alignCursorPoints], setData: [showLegend] },
    };
    const u = new uPlot(opts, stacked ? stack(dataRef.current) : dataRef.current, el);
    plot.current = u;
    showLegend(u);
    const ro = new ResizeObserver(() => u.setSize({ width: el.clientWidth, height }));
    ro.observe(el);
    return () => {
      ro.disconnect();
      u.destroy();
      plot.current = null;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps -- data flows through setData below
  }, [height, sync, syncKey, colors, series.length, compact, style, stacked]);

  useEffect(() => {
    plot.current?.setData(stacked ? stack(data) : data);
  }, [data, stacked]);

  const onMenu = useContextMenu(() => menu?.() ?? []);
  const empty = !data[0]?.length;
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut: its entries are buttons of the page too
    <figure onContextMenu={menu && onMenu} className={cn("flex flex-col gap-1", className)}>
      <figcaption className={cn("flex h-5 min-w-0 items-center overflow-hidden text-xs", compact ? "gap-2" : "gap-3")}>
        <span className="truncate font-medium text-fg-muted">{title}</span>
        {!compact && <span ref={when} className="font-mono text-2xs text-fg-subtle tabular" />}
        <span className="flex-1" />
        {series.map((s, k) => (
          <span key={s.label} className={cn("inline-flex shrink-0 items-center", compact ? "gap-1" : "gap-1.5")}>
            <span className="size-1.5 rounded-full" style={{ background: `var(${tokenOf(s.color)})` }} />
            {!compact && <span className="text-fg-subtle">{s.label}</span>}
            <span
              ref={(n) => {
                values.current[k] = n;
              }}
              className={cn("text-right font-mono text-2xs text-fg tabular", compact ? "min-w-[4ch] text-[10px]" : "min-w-[7ch]")}
            />
          </span>
        ))}
      </figcaption>
      <div className="relative" style={{ height }}>
        <div ref={box} className="absolute inset-0 [&_.u-over]:cursor-crosshair" />
        {empty && <div className="absolute inset-0 grid place-items-center text-2xs text-fg-subtle">No samples in this range</div>}
      </div>
    </figure>
  );
}
