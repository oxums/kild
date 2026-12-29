// Request charts from the router's access logs, for the Metrics page (every
// service) and a service's Metrics tab: requests per second by status class,
// the share of 5xx, and latency as a heatmap with percentile lines, a
// histogram or percentile lines, with the count / avg / p50 / p90 / p99 / max
// row. Each is a query; "Open in explorer" carries it to the explorer.
import { ArrowUpRight, Grid3x3, ChartColumn, ChartLine } from "lucide-react";
import type uPlot from "uplot";
import { chartMention, mentionItem } from "@/assistant/mention-menu";
import { PanelChart } from "@/dashboards/PanelChart";
import { align, classColor, zeroGrid } from "@/dashboards/logic";
import { useObsSetting } from "@/traces/settings";
import { IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { useState, type ReactNode } from "react";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { fmtUnit, parseLines } from "./heat";
import { useQueryRun, type QRange } from "./queries";
import { ResultView, StatsRow, type Viz } from "./ResultView";

/** The three queries, for every service or one. */
export function requestQueries(serviceId?: string) {
  const f = serviceId ? `{service=${serviceId}}` : "";
  const and = serviceId ? ` service=${serviceId}` : "";
  return {
    rate: `http${f} rollup count by http_status_class | rate`,
    errors: `((http{http_status>=500${and}} rollup count) / (http${f} rollup count)) | to %`,
    latency: `http${f} rollup histogram(total_duration)`,
  };
}

export function RequestCharts({
  projectId,
  envId,
  serviceId,
  range,
  height,
  onOpen,
}: {
  projectId: string;
  envId: string;
  serviceId?: string;
  range: QRange;
  height: number;
  /** Opens a query in the explorer. */
  onOpen?(q: string): void;
}) {
  const live = useSetting("ui.metrics.live_tail");
  const qs = requestQueries(serviceId);
  const rate = useQueryRun({ projectId, envId, query: qs.rate, range, live });
  const errors = useQueryRun({ projectId, envId, query: qs.errors, range, live });
  const latency = useQueryRun({ projectId, envId, query: qs.latency, range, live });
  const palette = useObsSetting("ui.dashboards.palette");
  const linesSpec = useSetting("ui.query.percentile_lines");
  const zero = useSetting("ui.metrics.zero_fill");
  const [view, setView] = useState<Viz>("heatmap");
  const menu = (title: string, q: string) => (): MenuEntry[] => [
    mentionItem(chartMention(title, q, { projectId, environmentId: envId, resourceId: serviceId, range })),
    ...(onOpen ? [{ kind: "item" as const, label: "Open in explorer", icon: ArrowUpRight, onSelect: () => onOpen(q) }] : []),
  ];
  const color = (cls: string) => classColor(palette, cls) ?? "#8b8b90";

  const rateChart = rate.data && (
    <PanelChart
      kind="line"
      data={align(rate.data.series, zeroGrid(rate.data, zero)) as unknown as uPlot.AlignedData}
      series={rate.data.series.map((s) => {
        const c = s.labels.http_status_class ?? "other";
        return { label: c, color: color(c) };
      })}
      fmt={(v) => fmtUnit(v, "req/s")}
      syncKey={`requests-${envId}`}
      className="h-full"
    />
  );
  const errChart = errors.data && (
    <PanelChart kind="area" data={align(errors.data.series, zeroGrid(errors.data, zero)) as unknown as uPlot.AlignedData} series={errors.data.series.map(() => ({ label: "5xx", color: color("5xx") }))} fmt={(v) => fmtUnit(v, "%")} syncKey={`requests-${envId}`} className="h-full" />
  );
  return (
    <div className="@container flex flex-col gap-3">
      <div className="grid grid-cols-1 gap-3 @3xl:grid-cols-2">
        <Card title="Requests per second" menu={menu("Requests per second", qs.rate)} onOpen={onOpen && (() => onOpen(qs.rate))} height={height} error={rate.error}>
          {rateChart}
        </Card>
        <Card title="Error share (5xx)" menu={menu("Error share (5xx)", qs.errors)} onOpen={onOpen && (() => onOpen(qs.errors))} height={height} error={errors.error}>
          {errChart}
        </Card>
      </div>
      <Card
        title="Latency"
        menu={menu("Latency", qs.latency)}
        onOpen={onOpen && (() => onOpen(qs.latency))}
        height={height * 1.6}
        error={latency.error}
        tools={
          <Segmented
            size="sm"
            aria-label="Latency view"
            value={view}
            onChange={setView}
            showLabel="active"
            items={[
              { value: "heatmap", label: "Heatmap", icon: Grid3x3 },
              { value: "histogram", label: "Histogram", icon: ChartColumn },
              { value: "line", label: "Percentiles", icon: ChartLine },
            ]}
          />
        }
        footer={latency.data ? <StatsRow r={latency.data} /> : <Skeleton className="h-[52px] rounded-md" />}
      >
        {latency.data && <ResultView r={latency.data} viz={view} lines={view === "line" ? ["p50", "p95", "p99"] : parseLines(linesSpec)} names={{}} height={height * 1.6} syncKey={`requests-${envId}`} />}
      </Card>
    </div>
  );
}

function Card({ title, menu, children, onOpen, height, error, tools, footer }: { title: string; menu: () => MenuEntry[]; children?: ReactNode; onOpen?: () => void; height: number; error: unknown; tools?: ReactNode; footer?: ReactNode }) {
  const onMenu = useContextMenu(menu);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; Open in explorer is a button
    <article onContextMenu={onMenu} className="flex flex-col gap-2 rounded-lg bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)]">
      <header className="flex h-7 items-center gap-2">
        <h3 className="min-w-0 flex-1 truncate font-display text-[15px] font-semibold">{title}</h3>
        {tools}
        {onOpen && <IconButton label="Open in explorer" size="icon-sm" icon={ArrowUpRight} onClick={onOpen} />}
      </header>
      <div style={{ height }} className="min-h-0">
        {children ??
          (error ? (
            <p role="alert" className="text-xs text-pretty text-danger">
              {errText(error)}
            </p>
          ) : (
            <Skeleton className="h-full w-full rounded-md" />
          ))}
      </div>
      {footer}
    </article>
  );
}
