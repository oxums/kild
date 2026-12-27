// One dashboard panel's content: a chart (line, area, bar, stacked, step), a
// breakdown by series (donut, table), the latest value (stat), or a list of
// log lines or traces. Data comes from usePanelData and
// refreshes with the dashboard.
import { CircleAlert } from "lucide-react";
import type { ReactNode } from "react";
import type uPlot from "uplot";
import { errText } from "@/traces/http";
import { LogRows, TraceRows } from "@/traces/parts";
import { useObsSetting } from "@/traces/settings";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { parseLines } from "@/explorer/heat";
import { graphsIn } from "@/explorer/graphs";
import { Graphs } from "@/explorer/GraphStack";
import type { Viz } from "@/explorer/ResultView";
import { useSetting } from "@/settings/store";
import { Donut, SeriesTable, Spark } from "./Breakdown";
import { align, fmtValue, isTimeKind, seriesColor, seriesName, summarize } from "./logic";
import { PanelChart } from "./PanelChart";
import { usePanelData } from "./queries";
import type { DashRange, Panel } from "./types";

export function PanelBody({
  projectId,
  env,
  panel,
  range,
  refreshMs,
  names,
  syncKey,
}: {
  projectId: string;
  env: string | undefined;
  panel: Panel;
  range: DashRange;
  refreshMs: number;
  names: Record<string, string>;
  syncKey?: string;
}) {
  const limit = useObsSetting("ui.dashboards.list_limit");
  const palette = useObsSetting("ui.dashboards.palette");
  const res = usePanelData(projectId, env, panel, range, refreshMs, limit);
  const least = useObsSetting("ui.dashboards.graph_min_height");
  const lines = parseLines(useSetting("ui.query.percentile_lines"));
  const fmt = (v: number) => fmtValue(v, panel.unit);

  if (res.error && !res.data)
    return (
      <div className="flex h-full items-start gap-2 overflow-auto p-1 text-xs text-fg-muted" role="alert">
        <CircleAlert size={13} className="mt-0.5 shrink-0 text-danger" />
        <span className="text-pretty">{errText(res.error)}</span>
      </div>
    );
  const d = res.data;
  if (!d) {
    if (panel.kind === "logs")
      return (
        <div className="flex h-full items-center justify-center gap-2 text-2xs text-fg-subtle">
          <SpinnerScan size={14} /> Fetching logs…
        </div>
      );
    return <Skeleton className="h-full w-full rounded-sm" />;
  }
  if (d.type === "query")
    return (
      <div className="h-full overflow-hidden">
        <Graphs r={d.result} viz={panelViz(panel)} lines={lines} names={names} syncKey={syncKey ?? `panel-${panel.id}`} size={{ least }} />
      </div>
    );
  if (d.type === "logs")
    return d.items.length ? (
      <div className="h-full overflow-y-auto">
        <LogRows items={d.items} projectId={projectId} names={names} dense />
      </div>
    ) : (
      <Empty>No matching log lines in the last {range}.</Empty>
    );
  if (d.type === "traces")
    return d.items.length ? (
      <div className="h-full overflow-y-auto">
        <TraceRows items={d.items} projectId={projectId} />
      </div>
    ) : (
      <Empty>No traces in the last {range}.</Empty>
    );

  const series = d.series;
  if (panel.kind === "stat") {
    // The latest point of the first (or summed) series.
    const last = series.map((s) => s.points?.at(-1)?.[1]).filter((v): v is number => v !== undefined);
    const v = last.length ? last.reduce((a, b) => a + b, 0) : undefined;
    const pts = series[0]?.points ?? [];
    const color = seriesColor(palette, panel.color, 0, 1);
    return (
      <div className="flex h-full flex-col justify-end">
        <div className="font-display text-3xl leading-none font-semibold text-fg tabular-nums">
          {v === undefined ? "–" : fmt(v)}
        </div>
        <Spark points={pts} color={color} />
      </div>
    );
  }
  const ps = series.map((s, i) => ({ label: seriesName(s, panel.groupBy, names), color: seriesColor(palette, panel.color, i, series.length) }));
  if (panel.kind === "pie" || panel.kind === "table") {
    const rows = summarize(series.map((s, i) => ({ ...ps[i]!, points: s.points })));
    return panel.kind === "pie" ? <Donut rows={rows} unit={panel.unit} fmt={fmt} /> : <SeriesTable rows={rows} fmt={fmt} />;
  }
  const data = align(series) as unknown as uPlot.AlignedData;
  return <PanelChart kind={isTimeKind(panel.kind) ? panel.kind : "line"} data={data} series={ps} fmt={fmt} bytes={panel.unit === "bytes"} syncKey={syncKey} className="h-full" />;
}

/** How a query panel's kind shows its result (ResultView falls back when the result can't). */
const VIZ: Record<Panel["kind"], Viz> = { line: "line", area: "line", bar: "bar", stacked: "stacked", step: "step", indexed: "indexed", pie: "pie", table: "table", stat: "number", logs: "rows", traces: "rows", heatmap: "heatmap", histogram: "histogram" };

/** A panel's views as Graphs reads them: one for all, or one per graph. A graph without its own takes the panel's kind; a line panel's takes what fits it, so a histogram among lines is a heatmap. */
export function panelViz(p: Pick<Panel, "kind" | "views" | "query">): string {
  const n = graphsIn(p.query);
  const all = p.kind === "line" && (n > 1 || p.views?.length) ? "" : VIZ[p.kind];
  if (!p.views?.length) return all;
  // one more than the graphs: a list always has a comma
  return Array.from({ length: Math.max(p.views.length, n) + 1 }, (_, i) => (p.views![i] ? VIZ[p.views![i] as Panel["kind"]] : all)).join(",");
}

function Empty({ children }: { children: ReactNode }) {
  return <div className="grid h-full place-items-center text-center text-2xs text-fg-subtle">{children}</div>;
}
