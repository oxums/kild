// What the assistant is told about a query on the screen (D453): the query itself and a few words of what it
// answered, never the whole answer. The server cuts it at assistant.mentions.max_chars, and the assistant can run the
// query again.
import type { Mention } from "@/assistant/mentions";
import type { QueryResult } from "./api";
import { graphsOf, titleOf } from "./graphs";
import { fmtUnit, quantile } from "./heat";
import { seriesLabel } from "./ResultView";

/** Lines of one graph worth telling. */
const LINES = 12;

const oneLine = (s: string) => {
  const t = s.replace(/\s+/g, " ").trim();
  return t.length > 160 ? `${t.slice(0, 159)}…` : t;
};
const some = (lines: string[], what: string) => (lines.length > LINES ? [...lines.slice(0, LINES), `and ${lines.length - LINES} more ${what}`] : lines);

function graphLines(r: QueryResult, names: Record<string, string>): string[] {
  if (r.kind === "histogram") {
    const counts = r.buckets.map((_, b) => r.heat.reduce((n, h) => n + h.counts.reduce((m, at) => m + (at[b] ?? 0), 0), 0));
    const p = (q: number) => `p${q * 100} ${fmtUnit(quantile(counts, r.buckets, q), r.unit)}`;
    const n = counts.reduce((a, b) => a + b, 0);
    return n ? [`${n} values, ${p(0.5)}, ${p(0.95)}, ${p(0.99)}`] : ["no data"];
  }
  if (r.traces?.length) return [`${r.traces.length} traces`, ...some(r.traces.map((t) => `${t.traceId} ${oneLine(t.rootName)}, ${(t.durationUs / 1000).toFixed(1)}ms${t.error ? ", failed" : ""}`), "traces")];
  if (r.kind === "rows") return r.rows.length ? [`${r.rows.length} rows`, ...some(r.rows.map((x) => oneLine(`${new Date(x.timeMs).toISOString()} ${x.level ?? ""} ${x.message ?? ""}`)), "rows")] : ["no rows"];
  const lines = r.series.flatMap((s) => {
    const v = s.points.map((p) => p[1]).filter(Number.isFinite);
    if (!v.length) return [];
    const say = (n: number) => fmtUnit(n, r.unit);
    // no Math.min(...v): a long range has more points than a call takes arguments
    return [`${oneLine(seriesLabel(s, r.series, names))}: last ${say(v.at(-1)!)}, lowest ${say(v.reduce((a, b) => Math.min(a, b)))}, highest ${say(v.reduce((a, b) => Math.max(a, b)))}`];
  });
  return lines.length ? some(lines, "lines") : ["no data"];
}

/** What a query answered, in a few lines. */
export function resultSummary(r: QueryResult | undefined, names: Record<string, string>): string | undefined {
  if (!r) return undefined;
  const graphs = graphsOf(r);
  return graphs
    .flatMap((g) => [...(graphs.length > 1 ? [`${oneLine(titleOf(g))}:`] : []), ...(g.result ? graphLines(g.result, names) : ["could not be read"])])
    .join("\n")
    .slice(0, 10_000); // far below what the API takes
}

/** A query and what it shows. id: a saved one. */
export const queryMention = (name: string | undefined, query: string, at: { projectId: string; environmentId?: string; range?: string; id?: string }, result?: QueryResult, names: Record<string, string> = {}): Mention => ({
  kind: "query",
  name: name || oneLine(query).slice(0, 60),
  query,
  summary: resultSummary(result, names),
  ...at,
});
