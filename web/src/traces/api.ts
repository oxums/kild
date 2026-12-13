// Telemetry reads: trace search and trace, project metrics, log counts and
// log search, and a service's OTLP variables (core/api/ops_traces.go).
import * as sdk from "@/gen/api/sdk.gen";
import { arr, backendOf, o } from "./http";
import type { LogCount, LogPage, LogQuery, MetricQuery, Otlp, Series, Trace, TraceQuery, TraceSummary } from "./types";

export interface TelemetryApi {
  traces(projectId: string, q: TraceQuery): Promise<TraceSummary[]>;
  trace(projectId: string, traceId: string): Promise<Trace>;
  metrics(projectId: string, q: MetricQuery): Promise<Series[]>;
  logCount(projectId: string, q: { q?: string; environment?: string; start?: number; end?: number; step?: number }): Promise<LogCount>;
  logs(projectId: string, q: LogQuery): Promise<LogPage>;
  otlp(resourceId: string): Promise<Otlp>;
}

/** [ms, value] pairs; the server never sends a null pair. */
const pairs = (v: ([number, number] | null)[] | null) => arr(v).filter((p): p is [number, number] => p !== null);

const live: TelemetryApi = {
  traces: async (id, q) => arr((await sdk.searchTraces({ ...o, path: { id }, query: q })).data.items),
  trace: async (id, traceId) => {
    const { data } = await sdk.getTrace({ ...o, path: { id, traceId } });
    return { ...data, spans: arr(data.spans) };
  },
  metrics: async (id, q) => arr((await sdk.queryProjectMetrics({ ...o, path: { id }, query: q })).data.series).map((s) => ({ ...s, points: pairs(s.points) })),
  logCount: async (id, q) => {
    const { data } = await sdk.countProjectLogs({ ...o, path: { id }, query: q });
    return { ...data, points: arr(data.points) as [number, number][] };
  },
  logs: async (id, q) => {
    const { data } = await sdk.searchProjectLogs({ ...o, path: { id }, query: q });
    return { items: arr(data.items), next: data.next || undefined };
  },
  otlp: async (resourceId) => (await sdk.serviceOtlp({ ...o, path: { id: resourceId } })).data,
};

const b = backendOf<TelemetryApi>(live, () => import("./mock").then((m) => m.mockTelemetry()));
export const telemetry = b.api;
/** Tests: replace the backend. */
export const setTelemetryApi = b.setOverride;
