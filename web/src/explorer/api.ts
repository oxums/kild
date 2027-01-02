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
export interface QueryResult extends Omit<QlResult, "series" | "labels" | "warnings" | "buckets" | "heat" | "rows" | "plan" | "graphs"> {
  series: ResultSeries[];
  labels: string[];
  warnings: Diagnostic[];
  buckets: { lo: number; hi: number }[];
  heat: { labels: Record<string, string>; times: number[]; counts: number[][] }[];
  rows: NonNullable<QlResult["rows"]>;
  plan: Omit<QlResult["plan"], "steps"> & { steps: NonNullable<QlResult["plan"]["steps"]> };
  /** Several graphs, a name or a comparison; absent for every other query. */
  graphs?: ResultGraph[];
  /** The query it answers (useQueryRun). */
  asked?: string;
}

export interface ResultSeries {
  labels: Record<string, string>;
  points: [number, number][];
  /** The query it comes from, when a graph draws several or gives a name. */
  name?: string;
  /** That query's place in the text. */
  part?: number;
  /** compare: the same line this much earlier, moved onto the graph's time. */
  compareMs?: number;
}

/** One graph of a query with several (D392). */
export interface ResultGraph {
  name?: string;
  /** Its text alone, which runs by itself. */
  query: string;
  /** Which queries of the text it draws (splitParts). */
  parts: number[];
  /** Why it, or a line of it, could not be read. */
  errors: Diagnostic[];
  result?: QueryResult;
}

/** A problem in one line: what is wrong and what to do. */
export const problemText = (d: Diagnostic) => [d.message, d.fix].filter(Boolean).join(". ");

/** The query cannot run: its diagnostics say where, why and how to fix it. */
export class QueryError extends ApiError {
  readonly diagnostics: Diagnostic[];
  constructor(message: string, diagnostics: Diagnostic[]) {
    super(400, message);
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
    series: arr(r.series).map((s) => ({ ...s, labels: s.labels ?? {}, points: arr(s.points).filter((p): p is [number, number] => p !== null) })),
    labels: arr(r.labels),
    warnings: arr(r.warnings),
    buckets: arr(r.buckets),
    heat: arr(r.heat).map((h) => ({ labels: h.labels ?? {}, times: arr(h.times), counts: arr(h.counts).map((c) => arr(c)) })),
    rows: arr(r.rows),
    plan: { ...r.plan, steps: arr(r.plan?.steps) },
    graphs: r.graphs?.map((g) => ({ ...g, parts: arr(g.parts), errors: arr(g.errors), result: g.result && normalize(g.result) })),
  };
}

/** The server counts a problem's place in bytes, the browser in UTF-16 units: a name like "Zürich" before it would move the underline. */
export function placeDiagnostics(q: string, ds: Diagnostic[]): Diagnostic[] {
  // oxlint-disable-next-line no-control-regex -- the point is what is not ASCII
  if (/^[\x00-\x7f]*$/.test(q)) return ds;
  const bytes = new TextEncoder().encode(q);
  const text = new TextDecoder();
  const at = (n: number) => text.decode(bytes.subarray(0, n)).length;
  return ds.map((d) => ({ ...d, start: at(d.start), end: at(d.end) }));
}

const live: QueryApi = {
  run: async (id, body) => {
    try {
      return normalize((await sdk.queryTelemetry({ ...o, path: { id }, body })).data);
    } catch (e) {
      const ds = e instanceof ApiError ? (e.problem?.diagnostics as Diagnostic[] | undefined) : undefined;
      if (ds?.[0]) throw new QueryError(ds[0].message, placeDiagnostics(body.query, ds));
      throw e;
    }
  },
  validate: async (id, query, environment) => placeDiagnostics(query, arr((await sdk.validateTelemetryQuery({ ...o, path: { id }, body: { query, environment } })).data.diagnostics)),
  schema: async () => (await sdk.getTelemetryQuerySchema({ ...o })).data,
  write: async (id, body, signal) => (await sdk.writeTelemetryQuery({ ...o, path: { id }, body, signal })).data,
};

const b = backendOf<QueryApi>(live, () => import("./mock").then((m) => m.mockQuery()));
export const queryApi = b.api;
/** Tests: replace the backend. */
export const setQueryApi = b.setOverride;
