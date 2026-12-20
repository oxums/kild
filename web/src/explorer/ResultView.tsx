// One query result, drawn the way the visualisation switcher says: series as
// line, bar, stacked area, step, a donut, a table or numbers; a histogram as a heatmap with percentile lines, as
// bars, as lines (p50 p99 avg…), or as the stats row; events as rows.
import { BarChart3, ChartLine, ChartPie, Grid3x3, Hash, Layers, Rows3, ChartColumn, Table2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type uPlot from "uplot";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { ChartStep, Donut, SeriesTable } from "@/dashboards/Breakdown";
import { align, seriesColor, summarize, zeroGrid } from "@/dashboards/logic";
import { PanelChart } from "@/dashboards/PanelChart";
import { useSetting } from "@/settings/store";
import { useObsSetting } from "@/traces/settings";
import type { SegmentedItem } from "@/ui/segmented";
import type { QueryResult } from "./api";
import { bars, fmtUnit, heatGrid, line, LINE_KEYS, type LineKey } from "./heat";
import { Heatmap, HistogramBars } from "./Heatmap";

export type Viz = "line" | "bar" | "stacked" | "step" | "pie" | "table" | "number" | "heatmap" | "histogram" | "rows";

const VIZ: Record<Viz, { label: string; icon: SegmentedItem<Viz>["icon"] }> = {
  heatmap: { label: "Heatmap", icon: Grid3x3 },
  histogram: { label: "Histogram", icon: ChartColumn },
  line: { label: "Line", icon: ChartLine },
  bar: { label: "Bar", icon: BarChart3 },
  stacked: { label: "Stacked", icon: Layers },
  step: { label: "Step", icon: ChartStep },
  pie: { label: "Donut", icon: ChartPie },
  table: { label: "Table", icon: Table2 },
  number: { label: "Number", icon: Hash },
  rows: { label: "Rows", icon: Rows3 },
};

/** The views a result can take, the first being its default (core/assistant VizFor is the same table). */
export function vizFor(kind: QueryResult["kind"] | undefined): Viz[] {
  if (kind === "histogram") return ["heatmap", "histogram", "line", "number"];
  if (kind === "rows" || kind === "traces" || kind === "spans") return ["rows"];
  return ["line", "bar", "stacked", "step", "pie", "table", "number"];
}

export const vizItems = (kind: QueryResult["kind"] | undefined): SegmentedItem<Viz>[] => vizFor(kind).map((v) => ({ value: v, label: VIZ[v].label, icon: VIZ[v].icon }));

/** A series' name: its labels, with service ids shown as names. */
export function labelText(labels: Record<string, string>, names: Record<string, string>): string {
  const e = Object.entries(labels);
  if (!e.length) return "all";
  if (e.length === 1) return names[e[0]![1]] ?? e[0]![1];
  return e.map(([k, v]) => `${k}=${names[v] ?? v}`).join(" ");
}

export function ResultView({
  r,
  viz,
  lines,
  names,
  height,
  syncKey,
}: {
  r: QueryResult;
  viz: Viz;
  lines: LineKey[];
  names: Record<string, string>;
  /** Caps the rows list; unset fills the parent. */
  height?: number;
  syncKey?: string;
}) {
  const palette = useObsSetting("ui.dashboards.palette");
  const zero = useSetting("ui.metrics.zero_fill");
  const fmt = (v: number) => fmtUnit(v, r.unit);
  const v = vizFor(r.kind).includes(viz) ? viz : vizFor(r.kind)[0];
  const lineColor = (k: LineKey) => seriesColor(palette, undefined, LINE_KEYS.indexOf(k), LINE_KEYS.length);

  if (r.kind === "histogram") {
    const g = heatGrid(r);
    if (v === "heatmap")
      return <Heatmap grid={g} lines={lines.map((key) => ({ key, color: lineColor(key) }))} unit={r.unit} stepMs={r.stepMs} incompleteFromMs={r.incompleteFromMs} className="h-full w-full" />;
    if (v === "histogram") return <HistogramBars bars={bars(g)} unit={r.unit} className="h-full w-full" />;
    if (v === "number") return <StatsRow r={r} />;
    const shown = lines.length ? lines : (["p50"] as LineKey[]);
    const data = [g.times, ...shown.map((k) => line(g, k))] as unknown as uPlot.AlignedData;
    return <PanelChart kind="line" data={data} series={shown.map((k) => ({ label: k, color: lineColor(k) }))} fmt={fmt} syncKey={syncKey} className="h-full" />;
  }
  if (v === "rows") return <Rows r={r} names={names} height={height} />;
  if (v === "number") return <Numbers r={r} names={names} />;
  const ps = r.series.map((s, i) => ({ label: labelText(s.labels, names), color: seriesColor(palette, undefined, i, r.series.length) }));
  if (v === "pie" || v === "table") {
    const rows = summarize(r.series.map((s, i) => ({ ...ps[i]!, points: s.points })));
    return v === "pie" ? <Donut rows={rows} unit={r.kind === "counter" && !r.unit ? "count" : r.unit} fmt={fmt} /> : <SeriesTable rows={rows} fmt={fmt} />;
  }
  const data = align(r.series, zeroGrid(r, zero)) as unknown as uPlot.AlignedData;
  return <PanelChart kind={v === "bar" || v === "stacked" || v === "step" ? v : "line"} data={data} series={ps} fmt={fmt} syncKey={syncKey} className="h-full" />;
}

/** Count, avg, p50, p90, p99 and max of a histogram result. */
export function StatsRow({ r, className }: { r: QueryResult; className?: string }) {
  const st = r.stats;
  const cells: [string, string][] = [
    ["Count", fmtUnit(st?.count ?? 0)],
    ["Avg", fmtUnit(st?.avg, r.unit)],
    ["P50", fmtUnit(st?.p50, r.unit)],
    ["P90", fmtUnit(st?.p90, r.unit)],
    ["P99", fmtUnit(st?.p99, r.unit)],
    ["Max", fmtUnit(st?.max, r.unit)],
  ];
  // Columns follow the card's width, not the window's: a narrow side panel gets 3 by 2.
  return (
    <div className="@container">
      <dl className={cn("grid grid-cols-3 gap-px overflow-hidden rounded-md bg-line @xl:grid-cols-6", className)} title={st && !st.exact ? "Estimated from the latency buckets" : undefined}>
        {cells.map(([k, val]) => (
          <div key={k} className="flex min-w-0 flex-col gap-0.5 bg-surface px-3 py-2">
            <dt className="text-2xs text-fg-subtle">{k}</dt>
            <dd className="truncate font-display text-lg leading-6 font-semibold text-fg tabular-nums" title={val}>
              {st && !st.exact && k !== "Count" ? "≈" : ""}
              {val}
            </dd>
          </div>
        ))}
      </dl>
    </div>
  );
}

/** The latest value of each series, large. */
function Numbers({ r, names }: { r: QueryResult; names: Record<string, string> }) {
  const spring = useSpring("bouncy");
  return (
    <div className="flex h-full flex-wrap content-center items-center gap-x-8 gap-y-4 px-2">
      <AnimatePresence initial={false}>
        {r.series.slice(0, 12).map((s) => {
          const last = s.points.at(-1)?.[1];
          const key = JSON.stringify(s.labels);
          return (
            <motion.div key={key} layout="position" initial={{ opacity: 0, scale: 0.96 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="flex flex-col gap-1">
              <span className="text-2xs text-fg-subtle">{labelText(s.labels, names)}</span>
              <span className="font-display text-3xl leading-none font-semibold text-fg tabular-nums">{fmtUnit(last, r.unit)}</span>
            </motion.div>
          );
        })}
      </AnimatePresence>
      {!r.series.length && <span className="text-2xs text-fg-subtle">No data in this range</span>}
    </div>
  );
}

const rowTime = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });

/** Listed events, newest first, with the source's fields as columns. */
function Rows({ r, names, height }: { r: QueryResult; names: Record<string, string>; height?: number }) {
  const cols = [...new Set(r.rows.slice(0, 50).flatMap((x) => Object.keys(x.fields ?? {})))].slice(0, 6);
  if (!r.rows.length && !(r.traces?.length ?? 0)) return <div className="grid h-full place-items-center text-2xs text-fg-subtle">Nothing matched in this range</div>;
  if (r.traces?.length)
    return (
      <div className="h-full overflow-auto text-xs" style={{ maxHeight: height }}>
        {r.traces.map((t) => (
          <div key={t.traceId} className="flex h-7 items-center gap-3 border-b border-line px-1">
            <span className="w-28 shrink-0 font-mono text-2xs text-fg-subtle">{rowTime.format(t.startMs)}</span>
            <span className={cn("min-w-0 flex-1 truncate", t.error && "text-danger")}>{t.rootName}</span>
            <span className="font-mono text-2xs text-fg-muted tabular-nums">{(t.durationUs / 1000).toFixed(1)}ms</span>
          </div>
        ))}
      </div>
    );
  return (
    <div className="h-full overflow-auto" style={{ maxHeight: height }}>
      <table className="w-full border-collapse text-left text-xs">
        <thead className="sticky top-0 bg-surface text-2xs text-fg-subtle">
          <tr>
            <th className="px-1 py-1 font-medium">Time</th>
            <th className="px-1 py-1 font-medium">Service</th>
            {cols.map((c) => (
              <th key={c} className="px-1 py-1 font-medium">
                {c}
              </th>
            ))}
            {!cols.length && <th className="px-1 py-1 font-medium">Message</th>}
          </tr>
        </thead>
        <tbody>
          {r.rows.map((x, i) => (
            <tr key={i} className={cn("border-t border-line", x.level === "error" && "text-danger", x.level === "warn" && "text-[var(--color-warning)]")}>
              <td className="px-1 py-1 font-mono text-2xs whitespace-nowrap text-fg-subtle">{rowTime.format(x.timeMs)}</td>
              <td className="px-1 py-1 whitespace-nowrap">{names[x.labels?.service ?? ""] ?? x.labels?.service ?? ""}</td>
              {cols.map((c) => (
                <td key={c} className="max-w-64 truncate px-1 py-1 font-mono">
                  {x.fields?.[c] ?? ""}
                </td>
              ))}
              {!cols.length && <td className="max-w-[40rem] truncate px-1 py-1 font-mono">{x.message}</td>}
            </tr>
          ))}
        </tbody>
      </table>
      {r.truncated && <p className="py-2 text-center text-2xs text-fg-subtle">Showing the newest {r.rows.length}. Narrow the filter or range for older ones.</p>}
    </div>
  );
}
