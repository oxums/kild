// One query result, drawn the way the visualisation switcher says: series as
// line, bar, stacked area, step, indexed, a donut, a table or numbers; a histogram as a heatmap with percentile lines, as
// bars, as lines (p50 p99 avg…), or as the stats row; events as rows. It draws
// one graph; GraphStack.tsx puts several under each other.
import { ArrowDownRight, ArrowUpRight, BarChart3, ChartLine, ChartPie, Grid3x3, Hash, Layers, Percent, Rows3, ChartColumn, Table2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import type uPlot from "uplot";
import { getAppContext } from "@/app/context";
import { mentionItem, traceMention } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { ChartStep, Donut, SeriesTable } from "@/dashboards/Breakdown";
import type { AxisGroup } from "@/dashboards/axisGroup";
import { align, classColor, seriesColor, summarize, withSpan, zeroGrid } from "@/dashboards/logic";
import { PanelChart } from "@/dashboards/PanelChart";
import { useSetting } from "@/settings/store";
import { useObsSetting } from "@/traces/settings";
import { openContextMenu } from "@/ui/context-menu";
import type { SegmentedItem } from "@/ui/segmented";
import type { QueryResult, ResultSeries } from "./api";
import { bars, fmtUnit, heatGrid, spanGrid, line, LINE_KEYS, type LineKey } from "./heat";
import { Heatmap, HistogramBars } from "./Heatmap";
import { fmtEarlier } from "./lang";

export type Viz = "line" | "bar" | "stacked" | "step" | "indexed" | "pie" | "table" | "number" | "heatmap" | "histogram" | "rows";

export const VIZ: Record<Viz, { label: string; icon: SegmentedItem<Viz>["icon"] }> = {
  heatmap: { label: "Heatmap", icon: Grid3x3 },
  histogram: { label: "Histogram", icon: ChartColumn },
  line: { label: "Line", icon: ChartLine },
  bar: { label: "Bar", icon: BarChart3 },
  stacked: { label: "Stacked", icon: Layers },
  step: { label: "Step", icon: ChartStep },
  indexed: { label: "Indexed", icon: Percent },
  pie: { label: "Donut", icon: ChartPie },
  table: { label: "Table", icon: Table2 },
  number: { label: "Number", icon: Hash },
  rows: { label: "Rows", icon: Rows3 },
};

/** The views a result can take, the first being its default (core/assistant VizFor is the same table). */
export function vizFor(kind: QueryResult["kind"] | undefined): Viz[] {
  if (kind === "histogram") return ["heatmap", "histogram", "line", "number"];
  if (kind === "rows" || kind === "traces" || kind === "spans") return ["rows"];
  return ["line", "bar", "stacked", "step", "indexed", "pie", "table", "number"];
}

export const vizItems = (kind: QueryResult["kind"] | undefined): SegmentedItem<Viz>[] => vizFor(kind).map((v) => ({ value: v, label: VIZ[v].label, icon: VIZ[v].icon }));

/** A series' name: its labels, with service ids shown as names. */
export function labelText(labels: Record<string, string>, names: Record<string, string>): string {
  const e = Object.entries(labels);
  if (!e.length) return "all";
  if (e.length === 1) return names[e[0]![1]] ?? e[0]![1];
  return e.map(([k, v]) => `${k}=${names[v] ?? v}`).join(" ");
}

/** What tells one line from the next: its labels, and its query where a graph draws several or the line has no labels. */
export const seriesId = (s: ResultSeries, several: boolean) => (several || !Object.keys(s.labels).length ? `${s.part ?? 0} ` : "") + JSON.stringify(s.labels);

/** A line's name in the legend: its query's name when that tells it apart, then its labels. */
export function seriesLabel(s: ResultSeries, all: ResultSeries[], names: Record<string, string>): string {
  const several = all.some((x) => (x.part ?? 0) !== (all[0]?.part ?? 0));
  const labels = Object.keys(s.labels).length ? labelText(s.labels, names) : "";
  const own = [several ? s.name : "", labels].filter(Boolean).join(" ");
  if (!s.compareMs) return own || (all.some((x) => x.compareMs) ? "now" : (s.name ?? "all"));
  return [own, fmtEarlier(s.compareMs)].filter(Boolean).join(", ");
}

export interface ViewProps {
  /** At the start of its top row: the graph's name. */
  lead?: ReactNode;
  /** At the end of its top row: the graph's buttons. */
  trail?: ReactNode;
  /** The graphs it shares its time axis with, and that axis's ends. */
  axes?: AxisGroup;
  span?: [number, number];
  clock?: boolean;
  ticks?: boolean;
  onZoom?(from: number, to: number): void;
  /** The place of a line's colour in the palette (seriesId), so a service keeps its colour in every graph. */
  colorAt?: Map<string, number>;
}

export function ResultView(p: {
  r: QueryResult;
  viz: Viz;
  lines: LineKey[];
  names: Record<string, string>;
  /** Caps the rows list; unset fills the parent. */
  height?: number;
  syncKey?: string;
} & ViewProps) {
  const v = vizFor(p.r.kind).includes(p.viz) ? p.viz : vizFor(p.r.kind)[0]!;
  // a chart has a row for its legend already; every other view gets one for the name and the buttons
  const chart = p.r.kind === "histogram" ? v === "line" : ["line", "bar", "stacked", "step", "indexed"].includes(v);
  if (chart || (!p.lead && !p.trail)) return <View {...p} viz={v} />;
  return (
    <div className="flex h-full min-h-0 flex-col gap-1">
      <div className={cn("flex min-w-0 shrink-0 items-center gap-3 text-2xs", p.trail ? "h-6" : "h-4")}>
        {p.lead}
        <span className="flex-1" />
        {p.trail}
      </div>
      <div className="min-h-0 flex-1">
        <View {...p} viz={v} />
      </div>
    </div>
  );
}

function View({
  r,
  viz: v,
  lines,
  names,
  height,
  syncKey,
  colorAt,
  span,
  ...shared
}: {
  r: QueryResult;
  viz: Viz;
  lines: LineKey[];
  names: Record<string, string>;
  /** Caps the rows list; unset fills the parent. */
  height?: number;
  syncKey?: string;
} & ViewProps) {
  const palette = useObsSetting("ui.dashboards.palette");
  const zero = useSetting("ui.metrics.zero_fill");
  const fmt = (v: number) => fmtUnit(v, r.unit);
  const bytes = r.unit === "B";
  const lineColor = (k: LineKey) => seriesColor(palette, undefined, LINE_KEYS.indexOf(k), LINE_KEYS.length);

  if (r.kind === "histogram") {
    const g = span ? spanGrid(heatGrid(r), span, r.stepMs) : heatGrid(r);
    if (v === "heatmap")
      return <Heatmap grid={g} lines={lines.map((key) => ({ key, color: lineColor(key) }))} unit={r.unit} stepMs={r.stepMs} incompleteFromMs={r.incompleteFromMs} syncKey={syncKey} axes={shared.axes} ticks={shared.ticks} onZoom={shared.onZoom} className="h-full w-full" />;
    if (v === "histogram") return <HistogramBars bars={bars(g)} unit={r.unit} className="h-full w-full" />;
    if (v === "number") return <StatsRow r={r} />;
    const shown = lines.length ? lines : (["p50"] as LineKey[]);
    const data = [g.times, ...shown.map((k) => line(g, k))] as unknown as uPlot.AlignedData;
    return <PanelChart kind="line" data={data} series={shown.map((k) => ({ label: k, color: lineColor(k) }))} fmt={fmt} bytes={bytes} syncKey={syncKey} className="h-full" {...shared} />;
  }
  if (v === "rows") return <Rows r={r} names={names} height={height} />;
  if (v === "number") return <Numbers r={r} names={names} named={!!shared.lead} />;
  // lines from an earlier time come last: they are drawn over the others and take their colours
  const all = [...r.series.filter((s) => !s.compareMs), ...r.series.filter((s) => s.compareMs)];
  const several = all.some((s) => (s.part ?? 0) !== (all[0]?.part ?? 0));
  const backs = [...new Set(all.map((s) => s.compareMs ?? 0))].filter(Boolean).sort((a, b) => a - b);
  const order = colorAt ?? colorOrder([r.series]);
  // status classes look as they do in the request charts (5xx is red), where a graph has no other lines
  const classes = !several && all.every((s) => s.labels.http_status_class && Object.keys(s.labels).length === 1);
  const colorOf = (s: ResultSeries) => (classes && classColor(palette, s.labels.http_status_class!)) || seriesColor(palette, undefined, order.get(seriesId(s, several)) ?? order.size, order.size);
  const ps = all.map((s) => ({ label: seriesLabel(s, all, names), color: colorOf(s), past: s.compareMs ? backs.indexOf(s.compareMs) + 1 : undefined }));
  if (v === "pie" || v === "table") {
    // a donut shows the shares of one time, so what was before is left out
    const rows = summarize(all.map((s, i) => ({ ...ps[i]!, points: s.points })).filter((s) => v === "table" || !s.past));
    return v === "pie" ? <Donut rows={rows} unit={r.kind === "counter" && !r.unit ? "count" : r.unit} fmt={fmt} /> : <SeriesTable rows={rows} fmt={fmt} />;
  }
  const own = align(all, v === "indexed" ? null : zeroGrid(r, zero));
  // before an earlier line begins its data may be gone: that is not 0
  all.forEach((s, i) => {
    const from = s.points[0]?.[0] ?? Infinity;
    if (s.compareMs) own[i + 1] = own[i + 1]!.map((y, k) => ((own[0][k] ?? 0) < from ? null : y));
  });
  const data = (span ? withSpan(own, span) : own) as unknown as uPlot.AlignedData;
  return <PanelChart kind={v === "bar" || v === "stacked" || v === "step" || v === "indexed" ? v : "line"} data={data} series={ps} fmt={fmt} bytes={bytes} syncKey={syncKey} className="h-full" {...shared} />;
}

/** The palette's order over all graphs: a service has one colour everywhere, and lines without labels go on through the palette. */
export function colorOrder(graphs: ResultSeries[][]): Map<string, number> {
  const out = new Map<string, number>();
  for (const g of graphs) {
    const several = g.some((s) => (s.part ?? 0) !== (g[0]?.part ?? 0));
    for (const s of g) {
      const id = seriesId(s, several);
      if (!out.has(id)) out.set(id, out.size);
    }
  }
  return out;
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

const fmtChange = (share: number) => `${share < 0.1 ? (share * 100).toFixed(1) : Math.round(share * 100)}%`;

/** How much a line changed since an earlier one, as a share, at the newest complete time both have; undefined when there is nothing to divide by. */
export function changeSince(now: ResultSeries, past: ResultSeries, incompleteFromMs?: number): number | undefined {
  const then = new Map(past.points);
  const p = now.points.findLast(([t]) => (incompleteFromMs == null || t < incompleteFromMs) && then.has(t));
  const before = p && then.get(p[0]);
  return p && before ? (p[1] - before) / Math.abs(before) : undefined;
}

const NUMBERS_MAX = 12;

/** The latest value of each series, large. `named`: its name is above it already. */
function Numbers({ r, names, named }: { r: QueryResult; names: Record<string, string>; named: boolean }) {
  const spring = useSpring("bouncy");
  const now = r.series.filter((s) => !s.compareMs);
  return (
    <div className="flex h-full flex-wrap [align-content:safe_center] items-center gap-x-8 gap-y-4 overflow-y-auto px-2">
      <AnimatePresence initial={false}>
        {now.slice(0, NUMBERS_MAX).map((s) => {
          const key = seriesId(s, true);
          const changes = r.series.filter((x) => x.compareMs && seriesId(x, true) === key).map((x) => ({ ms: x.compareMs!, by: changeSince(s, x, r.incompleteFromMs) }));
          // beside a change it is the value the change is about, not the one of the step that is still filling up
          const last = ((changes.length > 0 && s.points.findLast(([t]) => t < (r.incompleteFromMs ?? Infinity))) || s.points.at(-1))?.[1];
          return (
            <motion.div key={key} layout="position" initial={{ opacity: 0, scale: 0.96 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="flex flex-col gap-1">
              {!(named && now.length === 1 && !Object.keys(s.labels).length) && <span className="text-2xs text-fg-subtle">{seriesLabel(s, now, names)}</span>}
              <span className="font-display text-3xl leading-none font-semibold text-fg tabular-nums">{fmtUnit(last, r.unit)}</span>
              {changes.map((c) => (
                <span key={c.ms} className="inline-flex items-center gap-1 text-2xs text-fg-muted tabular-nums">
                  {c.by == null ? null : c.by >= 0 ? <ArrowUpRight aria-hidden size={11} /> : <ArrowDownRight aria-hidden size={11} />}
                  {c.by == null ? `No value ${fmtEarlier(c.ms)}` : `${fmtChange(Math.abs(c.by))} ${c.by >= 0 ? "more" : "less"} than ${fmtEarlier(c.ms)}`}
                </span>
              ))}
            </motion.div>
          );
        })}
      </AnimatePresence>
      {now.length > NUMBERS_MAX && <span className="text-2xs text-fg-subtle">and {now.length - NUMBERS_MAX} more: the table shows them all</span>}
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
          <div key={t.traceId} onContextMenu={(e) => openContextMenu(e, [mentionItem(traceMention(getAppContext().projectId ?? "", { traceId: t.traceId, name: t.rootName }))])} className="flex h-7 items-center gap-3 border-b border-line px-1">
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
