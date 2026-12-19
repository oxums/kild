// Telemetry queries (core/api/ops_query.go): run, check while typing, the
// language's schema for autocomplete and help, and the spark button's query
// from plain words (ops_query_ai.go). A query that cannot run comes
// back as a QueryError with the server's diagnostics.
import { ApiError } from "@/api/api";
import * as sdk from "@/gen/api/sdk.gen";
import type { Diagnostic, QlResult, QueryAnswer, QueryInput, QueryWriteInput, SchemaView } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type QlSchema = SchemaView;
export type { Diagnostic, QueryAnswer, QueryWriteInput };

/** A result with lists that are never null. */
export interface QueryResult extends Omit<QlResult, "series" | "labels" | "warnings" | "buckets" | "heat" | "rows" | "plan"> {
  series: { labels: Record<string, string>; points: [number, number][] }[];
  labels: string[];
  warnings: Diagnostic[];
  buckets: { lo: number; hi: number }[];
  heat: { labels: Record<string, string>; times: number[]; counts: number[][] }[];
  rows: NonNullable<QlResult["rows"]>;
  plan: Omit<QlResult["plan"], "steps"> & { steps: NonNullable<QlResult["plan"]["steps"]> };
}

/** The query cannot run: its diagnostics say where, why and how to fix it. */
export class QueryError extends Error {
  readonly diagnostics: Diagnostic[];
  constructor(message: string, diagnostics: Diagnostic[]) {
    super(message);
    this.diagnostics = diagnostics;
  }
}

export interface QueryApi {
  run(projectId: string, input: QueryInput): Promise<QueryResult>;
  validate(projectId: string, query: string, environment?: string): Promise<Diagnostic[]>;
  schema(): Promise<QlSchema>;
  /** Asks the model once for a query; `query` is empty when it explains why there is none. */
  write(projectId: string, input: QueryWriteInput, signal?: AbortSignal): Promise<QueryAnswer>;
}

export function normalize(r: QlResult): QueryResult {
  return {
    ...r,
    series: arr(r.series).map((s) => ({ labels: s.labels ?? {}, points: arr(s.points).filter((p): p is [number, number] => p !== null) })),
    labels: arr(r.labels),
    warnings: arr(r.warnings),
    buckets: arr(r.buckets),
    heat: arr(r.heat).map((h) => ({ labels: h.labels ?? {}, times: arr(h.times), counts: arr(h.counts).map((c) => arr(c)) })),
    rows: arr(r.rows),
    plan: { ...r.plan, steps: arr(r.plan?.steps) },
  };
}

const live: QueryApi = {
  run: async (id, body) => {
    try {
      return normalize((await sdk.queryTelemetry({ ...o, path: { id }, body })).data);
    } catch (e) {
      const ds = e instanceof ApiError ? (e.problem?.diagnostics as Diagnostic[] | undefined) : undefined;
      if (ds?.[0]) throw new QueryError(ds[0].message, ds);
      throw e;
    }
  },
  validate: async (id, query, environment) => arr((await sdk.validateTelemetryQuery({ ...o, path: { id }, body: { query, environment } })).data.diagnostics),
  schema: async () => (await sdk.getTelemetryQuerySchema({ ...o })).data,
  write: async (id, body, signal) => (await sdk.writeTelemetryQuery({ ...o, path: { id }, body, signal })).data,
};

const b = backendOf<QueryApi>(live, () => import("./mock").then((m) => m.mockQuery()));
export const queryApi = b.api;
/** Tests: replace the backend. */
export const setQueryApi = b.setOverride;
