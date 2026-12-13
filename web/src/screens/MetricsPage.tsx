// Metrics page (docs/18-ui-design.md "Metrics page"): small multiples of CPU,
// memory and network for every resource in the environment, cursors linked
// across all of them, and the log explorer's place (P1).
import { ChartSpline, ScrollText } from "lucide-react";
import { useState } from "react";
import type uPlot from "uplot";
import { useEnvironmentView } from "@/api/queries";
import type { Resource } from "@/api/types";
import { cpuSeries, memSeries, netSeries, RANGES, useMetricSeries, type Range } from "@/panel/MetricsTab";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { TimeChart } from "@/panel/TimeChart";
import { useSetting } from "@/settings/store";
import { EmptyState } from "@/ui/empty-state";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";

export function MetricsPage({ envId }: { envId: string }) {
  const { data: view, isPending } = useEnvironmentView(envId);
  const initial = useSetting("ui.metrics.default_range");
  const [range, setRange] = useState<Range>(initial);
  const resources = (view?.resources ?? []).filter((r) => r.kind !== "volume");

  return (
    <div className="flex h-full flex-col gap-5 overflow-y-auto px-2 pt-5 pb-16">
      <header className="flex items-center justify-between">
        <div>
          <h1 className="font-display text-2xl font-semibold">Metrics</h1>
          <p className="text-[13px] text-fg-muted">
            {view ? `Every service in ${view.environment.name}, over the last ${range}.` : " "}
          </p>
        </div>
        <Segmented size="sm" aria-label="Range" value={range} onChange={setRange} items={RANGES.map((r) => ({ value: r, label: r }))} />
      </header>
      {isPending ? (
        <div className="grid grid-cols-1 gap-3 xl:grid-cols-2">
          {[0, 1].map((i) => (
            <Skeleton key={i} className="h-[180px] rounded-lg" />
          ))}
        </div>
      ) : resources.length === 0 ? (
        <EmptyState icon={ChartSpline} title="No services yet" body="Charts appear here once something runs in this environment." />
      ) : (
        <div className="grid grid-cols-1 gap-3 xl:grid-cols-2">
          {resources.map((r) => (
            <ResourceCharts key={r.id} r={r} range={range} envId={envId} />
          ))}
        </div>
      )}
      <section className="mt-2 rounded-xl border border-dashed border-line-strong">
        <EmptyState icon={ScrollText} title="Log explorer arrives in P1" body="Search every service's logs with one query language, jump to context and share a link to a line." />
      </section>
    </div>
  );
}

function ResourceCharts({ r, range, envId }: { r: Resource; range: Range; envId: string }) {
  const height = useSetting("ui.metrics.page_chart_height");
  const { series } = useMetricSeries(r.id, range);
  const key = `page-${envId}`;
  return (
    <article className="flex flex-col gap-3 rounded-lg bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)]">
      <h2 className="flex items-center gap-2 font-display text-[15px] font-semibold">
        <ResourceIcon icon={r.icon} size={18} name={r.name} />
        {r.name}
      </h2>
      {series ? (
        <div className="grid grid-cols-3 gap-3">
          <TimeChart title="CPU" data={[series.t, series.cpu] as uPlot.AlignedData} series={cpuSeries} height={height} syncKey={key} compact />
          <TimeChart title="Memory" data={[series.t, series.mem] as uPlot.AlignedData} series={memSeries} height={height} syncKey={key} compact />
          <TimeChart title="Network" data={[series.t, series.rx, series.tx] as uPlot.AlignedData} series={netSeries} height={height} syncKey={key} compact />
        </div>
      ) : (
        <div className="grid grid-cols-3 gap-3" style={{ height: height + 24 }}>
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} className="h-full rounded-md" />
          ))}
        </div>
      )}
    </article>
  );
}
