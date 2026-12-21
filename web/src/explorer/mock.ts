// The in-browser query backend (?mock=1): reads the query's shape with the
// client tokenizer and answers with plausible, stable data of that shape
// (series, a latency histogram, or rows), plus the checks the editor shows
// most (unknown source, stage or rollup, mixed AND/OR, `m` for minutes).
import type { Diagnostic, QueryAnswer, QueryInput, QueryWriteInput, SchemaView } from "@/gen/api/types.gen";
import { normalize, QueryError, type QueryApi } from "./api";
import { SOURCES, tokenize } from "./lang";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const STAGES = ["sum", "avg", "min", "max", "merge", "p50", "p75", "p90", "p95", "p99", "quantile", "count", "count_series", "rate", "cumsum", "to", "top", "bottom", "fill"];
const ROLLUPS = ["count", "sum", "avg", "min", "max", "first", "last", "count_distinct", "histogram"];

const httpFields = [
  ["method", "GET POST …", false, true],
  ["path", "The request path", false, false],
  ["host", "The requested host", false, true],
  ["http_status", "Status code", true, false],
  ["http_status_class", "1xx … 5xx", false, true],
  ["total_duration", "Time to answer, ms", true, false],
  ["upstream_req_duration", "Time in your service, ms", true, false],
  ["tx_bytes", "Bytes sent", true, false],
  ["rx_bytes", "Bytes received", true, false],
  ["src_ip", "Client address", false, false],
  ["client_ua", "User agent", false, false],
  ["service", "The Kild service", false, true],
  ["environment", "The environment", false, true],
  ["preview", "true for a request to a static site's deployment preview", false, true],
] as const;

export const mockSchema: SchemaView = {
  sources: [
    {
      name: "http",
      doc: "Every request through Kild's router. Requests to static sites' deployment previews are left out: http{include_previews} brings them in.",
      custom: false,
      message: false,
      rollups: true,
      fields: httpFields.map(([name, doc, numeric, label]) => ({ name, doc, numeric, label, values: name === "http_status_class" ? ["1xx", "2xx", "3xx", "4xx", "5xx"] : name === "method" ? ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"] : name === "preview" ? ["true", "false"] : undefined })),
      options: [{ name: "include_previews", doc: "Also read requests to static sites' deployment previews, which http leaves out so charts, alerts and rollups show real traffic. Filtering on preview brings them in too: http{preview=true}.", example: "http{include_previews} rollup count by preview" }],
    },
    { name: "logs", doc: "Your services' log lines", custom: true, message: true, rollups: true, fields: [{ name: "level", doc: "debug … fatal", numeric: false, label: true, values: ["debug", "info", "warn", "error", "fatal"] }, { name: "service", doc: "The Kild service", numeric: false, label: true }] },
    { name: "build_logs", doc: "Build output", custom: true, message: true, rollups: true, fields: [{ name: "service", doc: "The Kild service", numeric: false, label: true }] },
    { name: "spans", doc: "Spans of one trace", custom: true, message: false, rollups: false, fields: [{ name: "trace_id", doc: "The trace", numeric: false, label: false }] },
    { name: "traces", doc: "Traces, newest first", custom: true, message: false, rollups: false, fields: [{ name: "status", doc: "ok or error", numeric: false, label: false, values: ["ok", "error"] }] },
    { name: "metric", doc: "A metric: built-in or one your services send over OTLP", custom: false, message: false, rollups: true, fields: [] },
  ],
  metrics: [
    { name: "cpu", kind: "updown", unit: "cores", doc: "CPU in use" },
    { name: "memory", kind: "updown", unit: "B", doc: "Memory in use" },
    { name: "memory_limit", kind: "gauge", unit: "B", doc: "Memory limit" },
    { name: "net_rx_bps", kind: "updown", unit: "B/s", doc: "Network in" },
    { name: "net_tx_bps", kind: "updown", unit: "B/s", doc: "Network out" },
  ],
  rollups: ROLLUPS,
  stages: STAGES.map((name) => ({ name, doc: "" })),
  units: ["ms", "s", "min", "h", "d", "B", "kB", "MB", "GB", "KiB", "MiB", "GiB", "%"],
  codes: [],
  examples: [],
};

function check(q: string): Diagnostic[] {
  const ts = tokenize(q).filter((t) => t.kind !== "space" && t.kind !== "comment");
  const out: Diagnostic[] = [];
  const err = (code: string, start: number, end: number, message: string, fix: string, fixes: { label: string; query: string }[] = []): Diagnostic => ({ code, severity: "error", start, end, message, fix, fixes });
  const first = ts.find((t) => t.kind === "source" || t.kind === "ident");
  if (first && first.kind === "ident" && !ts.some((t) => t.kind === "source")) {
    const near = SOURCES.find((s) => s[0] === first.text[0]) ?? "http";
    out.push(err("E_UNKNOWN_SOURCE", first.start, first.end, `there is no source ${first.text}`, "Start with http, logs, build_logs, spans, traces or metric <name>.", [{ label: `Use ${near}`, query: q.slice(0, first.start) + near + q.slice(first.end) }]));
  }
  for (const t of ts) {
    if (t.kind === "stage" && !STAGES.includes(t.text)) out.push(err("E_SYNTAX", t.start, t.end, `there is no stage ${t.text}`, "Pick a stage from autocomplete, like p95, rate or sum by service."));
    if (t.kind === "fn" && !ROLLUPS.includes(t.text)) out.push(err("E_SYNTAX", t.start, t.end, `there is no rollup ${t.text}`, "Use count, sum, avg, min, max, first, last, count_distinct or histogram."));
    if (t.kind === "number" && /\dm$/.test(t.text)) {
      const fixed = q.slice(0, t.start) + t.text + "in" + q.slice(t.end);
      out.push(err("E_UNKNOWN_UNIT", t.start, t.end, `${t.text}: m is not a unit`, "Minutes are min: 5min.", [{ label: `Use ${t.text}in`, query: fixed }]));
    }
  }
  return out;
}

// a stable pseudo-random stream per query
function rng(seed: string) {
  let h = 2166136261;
  for (const c of seed) h = Math.imul(h ^ c.charCodeAt(0), 16777619);
  return () => {
    h = Math.imul(h ^ (h >>> 15), 2246822507);
    h = Math.imul(h ^ (h >>> 13), 3266489909);
    return ((h ^= h >>> 16) >>> 0) / 4294967296;
  };
}

const LO = (i: number) => Math.pow(10, i / 18);

function run(input: QueryInput) {
  const q = input.query;
  const diags = check(q);
  if (diags[0]) throw new QueryError(diags[0].message, diags);
  const ts = tokenize(q);
  const end = input.end || Date.now();
  const start = input.start || end - 3_600_000;
  const rng0 = rng(q);
  const steps = [30_000, 60_000, 120_000, 300_000, 600_000, 900_000, 1_800_000, 3_600_000, 10_800_000, 21_600_000, 86_400_000];
  const step = input.whole ? end - start : (input.step || steps.find((s) => s >= (end - start) / 300) || 86_400_000);
  const s0 = Math.floor(start / step) * step;
  const n = Math.max(1, Math.ceil((end - s0) / step));
  const times = Array.from({ length: n }, (_, i) => s0 + i * step);
  const source = ts.find((t) => t.kind === "source")?.text ?? "http";
  const hasRollup = ts.some((t) => t.text === "rollup") || source === "metric";
  const hist = ts.some((t) => t.kind === "fn" && t.text === "histogram");
  const stageWords = ts.filter((t) => t.kind === "stage").map((t) => t.text);
  const extracted = stageWords.some((s) => /^p\d+$|^quantile$|^avg$|^max$|^min$/.test(s));
  const byIdx = ts.findIndex((t) => t.text === "by");
  const by = byIdx >= 0 ? ts.slice(byIdx + 1).find((t) => t.kind === "field")?.text : undefined;
  const steps2 = [{ what: (q.split("|")[0] ?? "").trim(), call: hist ? "LogStats" : source === "metric" ? "QueryMetrics" : "LogStats", native: source === "metric" ? "sum by (service) (avg_over_time(cpu{project=\"mock\"}[60000ms]))" : `project:="mock" stream:="http" | stats by (_time:${step}ms) ${hist ? 'histogram("attr.duration_ms")' : "count()"} as "r0"`, filter: "project=mock stream=http", stepMs: step, series: 1, tookMs: 4 }];
  const base = { kind: "counter" as const, startMs: start, endMs: end, stepMs: step, incompleteFromMs: input.whole ? undefined : Math.floor(Date.now() / step) * step, labels: by ? [by] : [], warnings: [], plan: { source: "raw" as const, steps: steps2, tookMs: 6 }, series: [] };
  if (!hasRollup) {
    const rows = Array.from({ length: 40 }, (_, i) => {
      const st = [200, 200, 200, 201, 304, 404, 500][Math.floor(rng0() * 7)]!;
      const d = Math.round(5 + rng0() ** 3 * 900);
      return { timeMs: end - i * 17_000, level: st >= 500 ? "error" : st >= 400 ? "warn" : "info", message: `GET /api/items/${i} ${st} ${d}ms`, labels: { service: "api" }, fields: { method: "GET", path: `/api/items/${i}`, http_status: String(st), http_status_class: `${String(st)[0]}xx`, total_duration: String(d) } };
    });
    return normalize({ ...base, kind: "rows", rows });
  }
  if (hist && !extracted) {
    const groups = by ? ["api", "web"] : [""];
    const heat = groups.map((g) => ({
      labels: by ? { [by]: g } : {},
      times,
      counts: times.map((t, i) => {
        const row = new Array(80).fill(0);
        const load = 40 + 30 * Math.sin(i / 9) + rng0() * 10;
        for (let k = 0; k < load; k++) {
          const v = 8 * Math.exp((rng0() + rng0() + rng0() - 1.5) * 1.6) * (t % 7 === 0 ? 3 : 1);
          row[Math.max(0, Math.min(79, Math.floor(Math.log10(v) * 18) + 18))]++;
        }
        return row;
      }),
    }));
    const buckets = Array.from({ length: 80 }, (_, i) => ({ lo: LO(i - 18), hi: LO(i - 17) }));
    return normalize({ ...base, kind: "histogram", unit: "ms", buckets, heat, stats: { count: 12840, avg: 31.2, p50: 9.8, p90: 48, p99: 310, max: 2900, exact: true } });
  }
  const groups = by === "http_status_class" ? ["2xx", "3xx", "4xx", "5xx"] : by ? ["api", "web", "worker"] : [""];
  const rate = stageWords.includes("rate");
  const share = q.includes("/") && q.includes("to %");
  const series = groups.map((g, gi) => ({
    labels: by ? { [by]: g } : {},
    points: times.map((t, i) => {
      const scale = share ? 2.5 : extracted ? 40 : (rate ? 4 : 120) / (gi + 1) ** 1.6;
      return [t, Math.max(0, scale * (1 + 0.35 * Math.sin(i / 7 + gi) + 0.2 * (rng0() - 0.5)))] as [number, number];
    }),
  }));
  const unit = share ? "%" : extracted ? "ms" : rate ? "req/s" : source === "metric" ? "B" : undefined;
  return normalize({ ...base, kind: extracted || share ? "gauge" : "counter", unit, series });
}

// The spark button without a model: a few requests it understands, so the flow can be tried.
function write(input: QueryWriteInput): QueryAnswer {
  const ask = input.request.toLowerCase();
  const cur = (input.query ?? "").trim();
  const field = /histogram\((\w+)\)/.exec(cur)?.[1] ?? "total_duration";
  const head = cur.split("|")[0]!.trim();
  if (/heat\s?map|distribution/.test(ask)) {
    const query = /histogram\(/.test(head) ? head : `http rollup histogram(${field})`;
    return { query, viz: "heatmap", kind: "histogram", explanation: "Ends in the histogram itself, so it draws as a heatmap." };
  }
  if (/p\d\d|latency|slow/.test(ask)) return { query: `http rollup histogram(total_duration) | ${/p\d\d/.exec(ask)?.[0] ?? "p95"}`, kind: "gauge", explanation: "Reads the percentile from the latency histogram." };
  if (/5xx|error/.test(ask)) return { query: cur.startsWith("http") && !cur.includes("{") ? cur.replace(/^http/, "http{http_status>=500}") : "http{http_status>=500} rollup count | rate", kind: "counter", explanation: "Keeps only responses with a 5xx status." };
  if (/service/.test(ask) && /rollup/.test(cur) && !/\bby\b/.test(head)) return { query: cur.replace(head, `${head} by service`), explanation: "Groups the rollup by service." };
  if (/memory|cpu/.test(ask)) return { query: `metric ${/cpu/.test(ask) ? "cpu" : "memory"} | sum by service`, kind: "updown", explanation: "One line per service." };
  return { query: "", explanation: "This is the in-browser demo without a model: it understands heatmap, p95, errors, by service, memory and cpu. With a model provider set up, any request works." };
}

export function mockQuery(): QueryApi {
  return {
    run: async (_p, input) => {
      await sleep(180 + Math.random() * 220);
      return run(input);
    },
    validate: async (_p, q) => {
      await sleep(40);
      return check(q);
    },
    schema: async () => mockSchema,
    write: async (_p, input) => {
      await sleep(900);
      return write(input);
    },
  };
}
