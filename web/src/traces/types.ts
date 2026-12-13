// Shapes of core/api/ops_traces.go, from the generated client (`bun run gen:api`).
// Narrowed where ./api.ts normalizes: lists the server may send as null become [].
import type * as G from "@/gen/api/types.gen";

export type TraceSummary = G.TraceView;
export type SpanEvent = G.SpanEventView;
export type Span = G.SpanView;
export type SpanKind = NonNullable<Span["kind"]>;
export type Trace = Omit<G.GetTraceResponse, "spans"> & { spans: Span[] };
export type TraceQuery = NonNullable<G.SearchTracesData["query"]>;

export type Series = Omit<G.SeriesView, "points"> & {
  /** [ms, value], oldest first. */
  points: [number, number][] | null;
};
export type Aggregate = NonNullable<G.Panel["aggregate"]>;
export type MetricQuery = NonNullable<G.QueryProjectMetricsData["query"]> & { aggregate?: Aggregate };

export type LogCount = Omit<G.CountProjectLogsResponse, "points"> & { points: [number, number][] | null };
export type LogRecord = G.LogRecordView;
export type LogQuery = NonNullable<G.SearchProjectLogsData["query"]>;
export interface LogPage {
  items: LogRecord[];
  next?: string;
}

export type Otlp = G.ServiceOtlpResponse;
