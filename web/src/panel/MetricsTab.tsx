// Metrics tab: CPU, memory and network in uPlot, in the metric colours, over a
// chosen range. History comes from api.metrics; new 1 s samples from the live
// metrics store are appended as they arrive (ui.metrics.live_tail).
import { useQuery } from "@tanstack/react-query";
import { ChartSpline, RefreshCw, RotateCw } from "lucide-react";
import { useEffect, useState } from "react";
import type uPlot from "uplot";
import { api } from "@/api/api";
import { qk, useResource } from "@/api/queries";
import { chartMention, mentionItem } from "@/assistant/mention-menu";
import { bytes, cores, rate } from "@/lib/format";
import { metricsStore } from "@/live/stores";
import type { SettingValues } from "@/settings/defs.gen";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { useNavigate } from "@tanstack/react-router";
import { useAppContext } from "@/app/context";
import { quoteValue } from "@/explorer/lang";
import { RequestCharts } from "@/explorer/RequestCharts";
import { ServiceGpus } from "@/gpu/ServiceGpus";
import { errorText } from "./ops";
import { TimeChart, type ChartSeries } from "./TimeChart";

export type Range = SettingValues["ui.metrics.default_range"];
export const RANGES: Range[] = ["15m", "1h", "6h", "24h", "7d"];
export const rangeMs: Record<Range, number> = { "15m": 9e5, "1h": 36e5, "6h": 216e5, "24h": 864e5, "7d": 6048e5 };

export interface Series {
  t: number[];
  cpu: number[];
  mem: number[];
  /** What of it was moved to disk, beside mem. */
  swap?: number[];
  /** How busy its GPUs were, 0 to 100, and the memory used of them. */
  gpu?: number[];
  gpuMemory?: number[];
  rx: number[];
  tx: number[];
}

export const callSeries: ChartSeries[] = [
  { label: "Invocations", color: "ui.color.invocations", fmt: (v) => `${Math.round(v)}` },
  { label: "Failed", color: "ui.color.invocation_errors", fmt: (v) => `${Math.round(v)}` },
];
/** Static sites: requests kild static-serve answered per step, and the 5xx ones (D307). */
export const requestSeries: ChartSeries[] = [
  { label: "Requests", color: "ui.color.requests", fmt: (v) => `${Math.round(v)}` },
  { label: "5xx", color: "ui.color.crashed", fmt: (v) => `${Math.round(v)}` },
];
/** Static sites: requests to deployment previews, kept apart from the site's own traffic (D310). */
export const previewRequestSeries: ChartSeries[] = [
  { label: "Preview requests", color: "ui.color.preview_requests", fmt: (v) => `${Math.round(v)}` },
  { label: "5xx", color: "ui.color.crashed", fmt: (v) => `${Math.round(v)}` },
];
/** Whether a site's previews had any request in the range: no chart for a site nobody previewed. */
export const hasPreviewTraffic = (previewRequests?: number[]) => (previewRequests ?? []).some((n) => n > 0);
export const cpuSeries: ChartSeries[] = [{ label: "CPU", color: "ui.color.cpu", fmt: cores }];
export const memSeries: ChartSeries[] = [{ label: "RAM", color: "ui.color.ram", fmt: (v) => bytes(v) }];
export const gpuSeries: ChartSeries[] = [{ label: "GPU", color: "ui.color.gpu", fmt: (v) => `${Math.round(v)}%`, top: 100 }];
export const gpuMemSeries: ChartSeries[] = [{ label: "Used", color: "ui.color.gpu", fmt: (v) => bytes(v) }];
/** It had a GPU at some moment. */
export const usesGpu = (s: Series) => [s.gpu, s.gpuMemory].some((l) => l?.some((v) => v > 0));
const memSwapSeries: ChartSeries[] = [...memSeries, { label: "Swap", color: "ui.color.swap", fmt: (v) => bytes(v) }];
/** It had something in swap at some moment. */
export const swaps = (s: Series) => !!s.swap?.some((v) => v > 0);
/** The Memory chart of a service: what it has in swap lies on top of its memory, since both together are what it needs. Only where there is some. */
export const memoryChart = (s: Series) => (swaps(s) ? { data: [s.t, s.mem, s.swap] as uPlot.AlignedData, series: memSwapSeries, stacked: true } : { data: [s.t, s.mem] as uPlot.AlignedData, series: memSeries });
export const netSeries: ChartSeries[] = [
  { label: "In", color: "ui.color.net_in", fmt: rate },
  { label: "Out", color: "ui.color.net_out", fmt: rate },
];

const empty: Series & { of?: unknown } = { t: [], cpu: [], mem: [], rx: [], tx: [] };

/** History for a range plus the live tail, trimmed to the range window. */
export function useMetricSeries(resourceId: string, range: Range) {
  const query = useQuery({ queryKey: qk.metrics(resourceId, range), queryFn: () => api.metrics(resourceId, range) });
  const liveTail = useSetting("ui.metrics.live_tail");
  const base = query.data;
  // The tail belongs to one fetched history; a new history starts a new tail.
  const [tailState, setTail] = useState<Series & { of?: unknown }>(empty);
  const tail = tailState.of === base ? tailState : empty;

  useEffect(() => {
    if (!liveTail || !base) return;
    return metricsStore.subscribe(resourceId, () => {
      const w = metricsStore.get(resourceId);
      const i = w.latest();
      if (i < 0) return;
      const t = w.t[i]!;
      setTail((prev) => {
        const s = prev.of === base ? prev : empty;
        const last = s.t.at(-1) ?? base.t.at(-1) ?? 0;
        if (t <= last) return prev;
        return {
          of: base,
          t: [...s.t, t],
          cpu: [...s.cpu, w.cpu[i]!],
          mem: [...s.mem, w.mem[i]!],
          swap: [...(s.swap ?? []), w.swap[i]!],
          gpu: [...(s.gpu ?? []), w.gpu[i]!],
          gpuMemory: [...(s.gpuMemory ?? []), w.gpuMem[i]!],
          rx: [...s.rx, w.netIn[i]!],
          tx: [...s.tx, w.netOut[i]!],
        };
      });
    });
  }, [resourceId, base, liveTail]);

  let series: Series | undefined;
  if (base) {
    const none = base.t.map(() => 0);
    const all = { t: [...base.t, ...tail.t], cpu: [...base.cpu, ...tail.cpu], mem: [...base.mem, ...tail.mem], swap: [...(base.swap ?? none), ...(tail.swap ?? [])], gpu: [...(base.gpu ?? none), ...(tail.gpu ?? [])], gpuMemory: [...(base.gpuMemory ?? none), ...(tail.gpuMemory ?? [])], rx: [...base.rx, ...tail.rx], tx: [...base.tx, ...tail.tx] };
    const from = (all.t.at(-1) ?? 0) - rangeMs[range];
    const k = all.t.findIndex((t) => t >= from);
    series = k > 0 ? { t: all.t.slice(k), cpu: all.cpu.slice(k), mem: all.mem.slice(k), swap: all.swap.slice(k), gpu: all.gpu.slice(k), gpuMemory: all.gpuMemory.slice(k), rx: all.rx.slice(k), tx: all.tx.slice(k) } : all;
  }
  return { query, series };
}

/** The query explorer's query for one service's CPU over its memory, on one time axis. */
export function cpuAndMemory(service: string): string {
  const s = quoteValue(service);
  return `metric cpu{service=${s}} | sum as "CPU" ;\nmetric memory{service=${s}} | sum as "Memory"`;
}

/** The query of each chart of one service, for the explorer and the assistant. */
export function chartQueries(service: string) {
  const s = `{service=${quoteValue(service)}}`;
  return {
    cpu: `metric cpu${s} | sum as "CPU"`,
    memory: `metric memory${s} | sum as "Memory"`,
    memoryAndSwap: `metric memory${s} | sum as "Memory" & metric memory_swap${s} | sum as "Swap"`,
    gpu: `metric gpu_percent${s} | avg as "GPU"`,
    gpuMemory: `metric gpu_memory${s} | sum as "Used"`,
    network: `metric net_rx_bps${s} | sum as "In" & metric net_tx_bps${s} | sum as "Out"`,
    requests: `http${s} rollup count by http_status_class`,
    previews: `http{preview=true and service=${quoteValue(service)}} rollup count by http_status_class`,
  };
}

export function MetricsTab({ resourceId, requests, process = true }: { resourceId: string; /** Also show the router's request charts (services and functions). */ requests?: boolean; /** CPU, memory and network charts; false for a static site, which runs no process. */ process?: boolean }) {
  const initial = useSetting("ui.metrics.default_range");
  const [range, setRange] = useState<Range>(initial);
  const height = useSetting("ui.metrics.chart_height");
  const { projectId, envId } = useAppContext();
  const requestCharts = useSetting("ui.query.request_charts");
  const explorer = useSetting("ui.query.explorer");
  const name = useResource(envId ?? "", resourceId)?.name;
  const navigate = useNavigate();
  const { query, series } = useMetricSeries(resourceId, range);
  const queries = chartQueries(resourceId);
  const chart = (title: string, q: string) => (): MenuEntry[] => [
    mentionItem(chartMention(`${title} of ${name ?? "the service"}`, q, { projectId, environmentId: envId, resourceId, range })),
    ...(explorer && projectId && envId ? [{ kind: "item" as const, label: "Open in explorer", icon: ChartSpline, onSelect: () => void navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId, envId }, search: { q, range } }) }] : []),
    { kind: "item", label: "Refresh charts", icon: RefreshCw, onSelect: () => void query.refetch() },
  ];

  return (
    <div className="flex flex-col gap-4">
      <div className="flex items-center justify-between">
        <span className="text-xs text-fg-subtle">Last {range}</span>
        <div className="flex items-center gap-1">
          {process && explorer && projectId && envId && (
            <IconButton label="CPU and memory in one graph" size="icon-sm" icon={ChartSpline} onClick={() => void navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId, envId }, search: { q: cpuAndMemory(name ?? resourceId), range } })} />
          )}
          <IconButton label="Refresh charts" size="icon-sm" icon={RefreshCw} disabled={!series} onClick={() => query.refetch()} />
          <Segmented
            size="sm"
            aria-label="Range"
            value={range}
            onChange={setRange}
            items={RANGES.map((r) => ({ value: r, label: r }))}
          />
        </div>
      </div>
      {query.error ? (
        <EmptyState
          icon={ChartSpline}
          title="Couldn't load metrics"
          body={errorText(query.error)}
          action={<Button size="sm" icon={RotateCw} onClick={() => query.refetch()}>Try again</Button>}
        />
      ) : !series ? (
        [0, 1, 2].map((i) => (
          <div key={i} style={{ height: height + 24 }}>
            <Skeleton className="h-full rounded-md" />
          </div>
        ))
      ) : (
        <>
          {query.data?.invocations && (
            <TimeChart
              title="Invocations"
              data={[query.data.t, query.data.invocations, query.data.invocationErrors ?? query.data.invocations.map(() => 0)] as uPlot.AlignedData}
              series={callSeries}
              height={height}
              menu={chart("Invocations", queries.requests)}
              syncKey={`m-${resourceId}`}
            />
          )}
          {!query.data?.invocations && query.data?.requests && (
            <TimeChart
              title="Requests"
              data={[query.data.t, query.data.requests, query.data.requestErrors ?? query.data.requests.map(() => 0)] as uPlot.AlignedData}
              series={requestSeries}
              height={height}
              menu={chart("Requests", queries.requests)}
              syncKey={`m-${resourceId}`}
            />
          )}
          {!query.data?.invocations && query.data?.previewRequests && hasPreviewTraffic(query.data.previewRequests) && (
            <TimeChart
              title="Preview requests"
              data={[query.data.t, query.data.previewRequests, query.data.previewRequestErrors ?? query.data.previewRequests.map(() => 0)] as uPlot.AlignedData}
              series={previewRequestSeries}
              height={height}
              menu={chart("Preview requests", queries.previews)}
              syncKey={`m-${resourceId}`}
            />
          )}
          {!process && !query.data?.requests && (
            <EmptyState icon={ChartSpline} title="No request history yet" body="kild static-serve counts this site's requests, and their history is kept by a telemetry component. None is running: add one in Settings › Components (telemetry), then requests show here. Live requests per second show on the canvas card meanwhile." />
          )}
          {process && (
            <>
              <ServiceGpus resourceId={resourceId} />
              <TimeChart title="CPU" data={[series.t, series.cpu] as uPlot.AlignedData} series={cpuSeries} height={height} syncKey={`m-${resourceId}`} menu={chart("CPU", queries.cpu)} />
              <TimeChart title="Memory" {...memoryChart(series)} height={height} syncKey={`m-${resourceId}`} menu={chart("Memory", swaps(series) ? queries.memoryAndSwap : queries.memory)} />
              {usesGpu(series) && (
                <>
                  <TimeChart title="GPU" data={[series.t, series.gpu] as uPlot.AlignedData} series={gpuSeries} height={height} syncKey={`m-${resourceId}`} menu={chart("GPU", queries.gpu)} />
                  <TimeChart title="GPU memory" data={[series.t, series.gpuMemory] as uPlot.AlignedData} series={gpuMemSeries} height={height} syncKey={`m-${resourceId}`} menu={chart("GPU memory", queries.gpuMemory)} />
                </>
              )}
              <TimeChart title="Network" data={[series.t, series.rx, series.tx] as uPlot.AlignedData} series={netSeries} height={height} syncKey={`m-${resourceId}`} menu={chart("Network", queries.network)} />
            </>
          )}
        </>
      )}
      {requests && requestCharts && projectId && envId && (
        <RequestCharts
          projectId={projectId}
          envId={envId}
          serviceId={resourceId}
          range={range}
          height={height}
          onOpen={(q) => void navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId, envId }, search: { q } })}
        />
      )}
    </div>
  );
}
