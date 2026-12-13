// Metrics page (docs/18-ui-design.md "Metrics page"): small multiples of CPU,
// memory and network for every resource in the environment, cursors linked
// across all of them, and a basic log explorer: one service's logs at a time in
// the same LogView as a deployment's (search, levels, time, share).
// shortcut: one service at a time; a merged all-services view needs a cross-resource log query API.
import { ChartSpline, ScrollText } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import type uPlot from "uplot";
import { api } from "@/api/api";
import { useEnvironmentView } from "@/api/queries";
import { useTopic } from "@/live/LiveProvider";
import { useLogLines } from "@/live/logs";
import { LogView } from "@/logs/LogView";
import { SpinnerScan } from "@/ui/spinners";
import type { Resource } from "@/api/types";
import { cpuSeries, memSeries, netSeries, RANGES, useMetricSeries, type Range } from "@/panel/MetricsTab";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { TimeChart } from "@/panel/TimeChart";
import { getSetting, useSetting } from "@/settings/store";
import { EmptyState } from "@/ui/empty-state";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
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
      <LogExplorer resources={resources} />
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

function LogExplorer({ resources }: { resources: Resource[] }) {
  const height = useSetting("ui.metrics.log_height");
  const [picked, setPicked] = useState<string | null>(null);
  const r = resources.find((x) => x.id === picked) ?? resources[0];
  return (
    <section className="flex flex-col gap-3">
      <header className="flex items-center justify-between gap-3">
        <h2 className="flex items-center gap-2 font-display text-[15px] font-semibold">
          <ScrollText size={16} className="text-fg-muted" aria-hidden />
          Logs
        </h2>
        {r && (
          <Select
            aria-label="Service"
            className="w-56"
            value={r.id}
            onChange={setPicked}
            items={resources.map((x) => ({ value: x.id, label: x.name, icon: <ResourceIcon icon={x.icon} size={14} name={x.name} /> }))}
          />
        )}
      </header>
      <div style={{ height }}>
        {r ? (
          <ServiceLogs key={r.id} r={r} />
        ) : (
          <EmptyState icon={ScrollText} title="No logs yet" body="Logs show up here once a service runs." />
        )}
      </div>
    </section>
  );
}

function ServiceLogs({ r }: { r: Resource }) {
  useTopic(`resource.${r.id}.logs`);
  const { ring, version } = useLogLines(r.id);
  // oxlint-disable-next-line react/memo-dependencies, react-hooks/exhaustive-deps -- the ring is mutable; version changes on every append
  const lines = useMemo(() => ring.toArray(), [ring, version]);
  const [waited, setWaited] = useState(false);
  useEffect(() => {
    const t = setTimeout(() => setWaited(true), getSetting("ui.live.pill_delay"));
    return () => clearTimeout(t);
  }, []);
  return (
    <LogView
      viewKey={`metrics:${r.id}`}
      lines={lines}
      resourceId={r.id}
      name={`${r.name} logs`}
      loadOlder={(beforeSeq, q) => api.logs(r.id, { ...q, beforeSeq })}
      className="h-full"
      empty={
        <div className="flex flex-col items-center gap-2 text-xs text-fg-subtle">
          {!waited && <SpinnerScan size={20} className="text-fg-muted" />}
          {waited ? `No logs from ${r.name} yet. New lines show up here as it writes them.` : `Fetching ${r.name}'s logs…`}
        </div>
      }
    />
  );
}
