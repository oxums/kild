// One dashboard panel's content: a chart (line, area, bar), the latest value
// (stat), or a list of log lines or traces. Data comes from usePanelData and
// refreshes with the dashboard.
import { CircleAlert } from "lucide-react";
import type { ReactNode } from "react";
import type uPlot from "uplot";
import { cn } from "@/lib/cn";
import { errText } from "@/traces/http";
import { LogRows, TraceRows } from "@/traces/parts";
import { useObsSetting } from "@/traces/settings";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { parseLines } from "@/explorer/heat";
import { ResultView, type Viz } from "@/explorer/ResultView";
import { useSetting } from "@/settings/store";
import { align, fmtValue, seriesColor, seriesName } from "./logic";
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
        <ResultView r={d.result} viz={VIZ[panel.kind]} lines={lines} names={names} syncKey={syncKey} />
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
  const data = align(series) as unknown as uPlot.AlignedData;
  const ps = series.map((s, i) => ({ label: seriesName(s, panel.groupBy, names), color: seriesColor(palette, panel.color, i, series.length) }));
  return <PanelChart kind={panel.kind === "area" || panel.kind === "bar" ? panel.kind : "line"} data={data} series={ps} fmt={fmt} syncKey={syncKey} className="h-full" />;
}

/** How a query panel's kind shows its result (ResultView falls back when the result can't). */
const VIZ: Record<Panel["kind"], Viz> = { line: "line", area: "line", bar: "bar", stat: "number", logs: "rows", traces: "rows", heatmap: "heatmap", histogram: "histogram" };

function Empty({ children }: { children: ReactNode }) {
  return <div className="grid h-full place-items-center text-center text-2xs text-fg-subtle">{children}</div>;
}

/** A tiny sparkline under a stat (SVG, no axes). */
function Spark({ points, color }: { points: [number, number][]; color: string }) {
  if (points.length < 2) return <div className="h-6" />;
  const xs = points.map((p) => p[0]);
  const ys = points.map((p) => p[1]);
  const [x0, x1] = [Math.min(...xs), Math.max(...xs)];
  const [y0, y1] = [Math.min(0, ...ys), Math.max(...ys)];
  const path = points.map(([x, y], i) => `${i ? "L" : "M"}${((x - x0) / (x1 - x0 || 1)) * 100},${24 - ((y - y0) / (y1 - y0 || 1)) * 22}`).join(" ");
  return (
    <svg viewBox="0 0 100 24" preserveAspectRatio="none" className={cn("mt-1 h-6 w-full")} aria-hidden>
      <path d={path} fill="none" stroke={color} strokeWidth={1.5} vectorEffect="non-scaling-stroke" />
    </svg>
  );
}
