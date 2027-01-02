// The in-browser query backend (?mock=1): reads the query's shape with the
// client tokenizer and answers with plausible, stable data of that shape
// (series, a latency histogram, or rows), plus the checks the editor shows
// most (unknown source, stage or rollup, mixed AND/OR, `m` for minutes).
// Several graphs (;, &, as, compare) are joined the way the server does it.
import type { Diagnostic, QlResult, QueryAnswer, QueryInput, QueryWriteInput, SchemaView } from "@/gen/api/types.gen";
import { normalize, QueryError, type QueryApi } from "./api";
import { fmtEarlier, joinGraphs, readCompare, READY, SOURCES, splitParts, tokenize } from "./lang";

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

const label = (name: string, doc: string, values?: string[]) => ({ name, doc, numeric: false, label: true, values });
const flowFields = [label("workflow", "The workflow, by the name it has in the code."), label("service", "The Kild service"), label("environment", "The environment")];
const endFields = [...flowFields, label("deployment", "The version it ran in"), label("status", "How it ended", ["done", "failed", "cancelled"]), { name: "duration", doc: "From its start to its end", numeric: true, label: false, unit: "ms" }, label("error", "The first line of the error"), label("run_id", "The run")];
const stepFields = [...endFields.slice(0, 4), label("step", "The step, by the name it has in the code."), label("kind", "run: code of the app", ["run", "sleep", "wait", "call", "start", "send", "undo"]), ...endFields.slice(4)];
const FLOW_DOCS: Record<string, string> = {
  running_workflows: "Runs an app is working on right now. Runs that sleep, wait, are paused or stopped are not among them.",
  running_steps: "Steps an app is working on right now: code of a step that is running, not sleeps and waits.",
  sleeping_workflows: "Runs that sleep and do nothing else.",
  waiting_workflows: "Runs that wait for an event, for another run, for their turn, for their next try, or for an app that cannot be reached.",
  queued_workflows: "Runs that wait for their turn, because their workflow has a limit or a rate. They are in waiting_workflows too.",
  paused_workflows: "Runs that a person paused, and all runs of an environment that is paused.",
  stopped_workflows: "Runs that cannot go on until somebody decides, for example because their code has changed.",
  runs: "Runs that were started, each once, when it started.",
  ended_workflows: "Runs that ended: succeeded, failed and cancelled ones together.",
  succeeded_workflows: "Runs that ended with a result.",
  failed_workflows: "Runs that ended as failed.",
  cancelled_workflows: "Runs that somebody, another run or the deletion of their service ended.",
  steps: "Steps that ended, of every kind. Only code: steps{kind=run}.",
  succeeded_steps: "Steps that ended with a result.",
  failed_steps: "Steps that gave up after their last try. Failed tries before that are in retried_steps.",
  retried_steps: "Failed tries that are followed by another one, each of them.",
  workflow_duration: "How long runs took from their start to their end, with what they slept and waited.",
  step_duration: "How long the code of a step took from its first try to its end, with the time between tries.",
  workflow_delay: "How long runs waited before they began: for their turn, or for their app to start.",
};
const ready = Object.entries(READY).map(([name, kind]): NonNullable<SchemaView["ready"]>[number] => {
  const ends = kind === "histogram" ? " | p95" : "";
  return { name, group: "Workflows", kind, unit: kind === "histogram" ? "ms" : /step/.test(name) ? "steps" : "runs", doc: FLOW_DOCS[name]!, insert: name + ends, example: `${name} by workflow${ends}`, rollups: kind === "updown" ? ["max", "avg", "last"] : [], fields: kind === "updown" ? [...flowFields, ...(name === "running_steps" ? [stepFields[4]!] : [])] : /step/.test(name) ? stepFields : endFields };
});

export const mockSchema: SchemaView = {
  ready,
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
    { name: "workflow_runs", doc: "Runs of workflows that are over, one row each, with how they ended.", custom: false, message: false, rollups: true, fields: endFields },
    { name: "workflow_steps", doc: "Steps of workflows that are over, one row each.", custom: false, message: false, rollups: true, fields: stepFields },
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
  examples: [
    { title: "Failed runs by workflow", query: "failed_workflows by workflow" },
    { title: "Share of workflow runs that fail", query: "(failed_workflows / ended_workflows) | to %" },
    { title: "CPU and memory of each service", query: "metric cpu | sum by service ; metric memory | sum by service" },
    { title: "Requests now and a day earlier", query: "http rollup count | rate | compare 1d" },
  ],
  combine: [
    { name: ";", doc: "Another graph under this one, on the same time axis with its own unit." },
    { name: "&", doc: "Another line in this graph, of the same kind of unit." },
    { name: "compare", doc: "Adds the same line from an earlier time, dashed: compare 1d, or compare 1d, 7d." },
    { name: "as", doc: 'Names the graph or its line: as "Memory".' },
  ],
};

function check(q: string): Diagnostic[] {
  const parts = splitParts(q);
  return parts.flatMap((p) => checkOne(p.text, parts.length > 1).map((d) => ({ ...d, start: d.start + p.start, end: d.end + p.start, fixes: d.fixes?.map((f) => ({ ...f, query: q.slice(0, p.start) + f.query + q.slice(p.start + p.text.length) })) })));
}

function checkOne(q: string, several: boolean): Diagnostic[] {
  const ts = tokenize(q).filter((t) => t.kind !== "space" && t.kind !== "comment");
  const out: Diagnostic[] = [];
  const err = (code: string, start: number, end: number, message: string, fix: string, fixes: { label: string; query: string }[] = []): Diagnostic => ({ code, severity: "error", start, end, message, fix, fixes });
  const first = ts.find((t) => t.kind === "source" || t.kind === "ident");
  if (first && first.kind === "ident" && !ts.some((t) => t.kind === "source")) {
    const near = SOURCES.find((s) => s[0] === first.text[0]) ?? "http";
    out.push(err("E_UNKNOWN_SOURCE", first.start, first.end, `there is no source ${first.text}`, "Start with http, logs, build_logs, spans, traces, metric <name>, or a ready name such as failed_workflows.", [{ label: `Use ${near}`, query: q.slice(0, first.start) + near + q.slice(first.end) }]));
  }
  if (several && !ts.length) out.push(err("E_SYNTAX", 0, 1, "there is no query here", "Write a query, or remove the ; or & beside it."));
  if (/\bunreachable\b/.test(q)) return out; // fails when it runs: see run
  for (const t of ts) {
    if (t.kind === "stage" && t.text !== "compare" && !STAGES.includes(t.text)) out.push(err("E_SYNTAX", t.start, t.end, `there is no stage ${t.text}`, "Pick a stage from autocomplete, like p95, rate or sum by service."));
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

const WORKFLOWS = ["sign-up", "import-orders", "nightly-report", "export-my-data"];
const LO = (i: number) => Math.pow(10, i / 18);

type Kind = QlResult["kind"];
const isLines = (k: Kind) => !["rows", "traces", "spans", "histogram"].includes(k);

function run(input: QueryInput) {
  const q = input.query;
  const parts = splitParts(q);
  const names = parts.map((p) => /\bas\s+"([^"]+)"/i.exec(p.text)?.[1]);
  const backs = parts.map((p) => readCompare(p.text).back);
  const problems = parts.map((p) => check(q).filter((d) => d.start >= p.start && d.start <= p.start + p.text.length));
  if (problems.every((d) => d.length)) throw new QueryError(problems[0]![0]!.message, problems.flat());
  if (parts.length < 2 && !names[0] && !backs[0]!.length) return runOne(input);
  const end = input.end || Date.now();
  const start = input.start || end - 3_600_000;
  const done = parts.map((p, i) => {
    if (problems[i]!.length) return undefined;
    if (/\bunreachable\b/.test(p.text)) {
      problems[i] = [{ code: "E_GRAPH_FAILED", severity: "error", start: p.start, end: p.start + p.text.length, message: "this graph could not be read: the store did not answer", fix: "Run the query again. If it stays, look at the store in Settings → Components.", fixes: [] }];
      return undefined;
    }
    const text = readCompare(p.text).bare.replace(/\bas\s+"[^"]*"/i, "").trim();
    const r = runOne({ ...input, start, end, query: text });
    const title = names[i] ?? /^metric\s+(\w+)/.exec(text)?.[1] ?? text;
    r.series = r.series.map((s) => ({ ...s, part: i, name: names[i] ?? (parts.length > 1 ? title : undefined) }));
    for (const ms of backs[i]!) {
      const past = runOne({ ...input, start, end, query: `${text} -- ${fmtEarlier(ms)}` });
      r.series.push(...past.series.map((s) => ({ ...s, part: i, name: names[i] ?? (parts.length > 1 ? title : undefined), compareMs: ms, points: s.points.map(([t, v]) => [t, v * 0.8] as [number, number]) })));
    }
    return r;
  });
  // parts joined by & share a graph when their unit is one
  const groups: number[][] = [];
  const warnings: Diagnostic[] = [];
  let first = 0;
  parts.forEach((p, i) => {
    if (p.sep !== "&") first = groups.length;
    const r = done[i];
    const home = groups.slice(first).find((g) => {
      const o = done[g.find((k) => done[k]) ?? -1];
      return !o || !r || (o.unit === r.unit && isLines(o.kind) && isLines(r.kind));
    });
    if (home) home.push(i);
    else {
      if (p.sep === "&") warnings.push({ code: "W_DIFFERENT_UNITS", severity: "warning", start: p.start, end: p.start + p.text.length, message: `these cannot share one graph (they are in ${done[i - 1]?.unit ?? "no unit"} and ${r?.unit ?? "no unit"}), so each has its own`, fix: "Write ; instead of & to say so.", fixes: [] });
      groups.push([i]);
    }
  });
  const graphs = groups.map((g) => {
    const rs = g.map((i) => done[i]).filter((r) => r !== undefined);
    return { query: joinGraphs([g.map((i) => parts[i]!.text)]), parts: g, name: g.length === 1 ? names[g[0]!] : undefined, errors: g.flatMap((i) => problems[i]!), result: rs[0] && { ...rs[0], series: rs.flatMap((r) => r.series.map((s) => (g.length > 1 ? s : { ...s, name: names[g[0]!] }))) } };
  });
  const top = graphs.find((g) => g.result)?.result;
  if (!top) throw new QueryError(problems.flat()[0]!.message, problems.flat());
  return normalize({ ...(top as QlResult), warnings, graphs: graphs as QlResult["graphs"] });
}

function runOne(input: QueryInput) {
  const q = input.query;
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
  const metric = /^\s*metric\s+(\w+)/.exec(q)?.[1];
  const named = READY[source];
  const flows = !!named || source.startsWith("workflow_");
  const hasRollup = ts.some((t) => t.text === "rollup") || source === "metric" || !!named;
  const hist = named === "histogram" || ts.some((t) => t.kind === "fn" && t.text === "histogram");
  const stageWords = ts.filter((t) => t.kind === "stage").map((t) => t.text);
  const extracted = stageWords.some((s) => /^p\d+$|^quantile$|^avg$|^max$|^min$/.test(s));
  const byIdx = ts.findIndex((t) => t.text === "by");
  const by = byIdx >= 0 ? ts.slice(byIdx + 1).find((t) => t.kind === "field")?.text : undefined;
  const steps2 = [{ what: (q.split("|")[0] ?? "").trim(), call: hist ? "LogStats" : source === "metric" ? "QueryMetrics" : "LogStats", native: source === "metric" ? "sum by (service) (avg_over_time(cpu{project=\"mock\"}[60000ms]))" : `project:="mock" stream:="http" | stats by (_time:${step}ms) ${hist ? 'histogram("attr.duration_ms")' : "count()"} as "r0"`, filter: "project=mock stream=http", stepMs: step, series: 1, tookMs: 4 }];
  const base = { kind: "counter" as const, startMs: start, endMs: end, stepMs: step, incompleteFromMs: input.whole ? undefined : Math.floor(Date.now() / step) * step, labels: by ? [by] : [], warnings: [], plan: { source: "raw" as const, steps: steps2, tookMs: 6 }, series: [] };
  if (!hasRollup) {
    const rows = Array.from({ length: 40 }, (_, i): NonNullable<QlResult["rows"]>[number] => {
      if (flows) {
        const workflow = WORKFLOWS[Math.floor(rng0() * WORKFLOWS.length)]!;
        const failed = /failed/.test(q) || rng0() < 0.2;
        const error = failed ? "ConnectionError: connect ECONNREFUSED 10.89.0.7:5432 (postgres.internal)" : "";
        return { timeMs: end - i * 240_000, level: failed ? "error" : "info", message: failed ? `${workflow} failed: ${error}` : `${workflow} done`, labels: { service: "api" }, fields: { workflow, status: failed ? "failed" : "done", duration: String(Math.round(4000 + rng0() * 60_000)), error, run_id: `run_01jh2k8m4q9x${i}` } };
      }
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
  const few = named === "updown"; // how many at once: whole numbers, and none now and then
  const groups = by === "workflow" ? WORKFLOWS : by === "step" ? ["send the welcome mail", "save the orders", "draw the charts", "(other)"] : by === "http_status_class" ? ["2xx", "3xx", "4xx", "5xx"] : by ? ["api", "web", "worker"] : [""];
  const rate = stageWords.includes("rate");
  const share = q.includes("/") && q.includes("to %");
  const series = groups.map((g, gi) => ({
    labels: by ? { [by]: g } : {},
    points: times.map((t, i) => {
      const scale = share ? 2.5 : metric === "cpu" ? 0.6 / (gi + 1) : source === "metric" ? 400 * 2 ** 20 / (gi + 1) : extracted ? 40 : (rate ? 4 : 120) / (gi + 1) ** 1.6;
      if (few) return [t, Math.max(0, Math.round(3.4 / (gi + 1) + 2 * Math.sin(i / 9 + gi) + 2 * (rng0() - 0.5)))] as [number, number];
      if (flows && !share && !extracted) return [t, Math.round(rng0() ** (/failed|cancelled/.test(source) ? 9 : 2) * 9)] as [number, number];
      if (metric === "memory_limit") return [t, 2 ** 30] as [number, number];
      return [t, Math.max(0, scale * (1 + 0.35 * Math.sin(i / 7 + gi) + 0.2 * (rng0() - 0.5)))] as [number, number];
    }),
  }));
  const unit = share ? "%" : source === "metric" ? mockSchema.metrics?.find((m) => m.name === metric)?.unit : extracted ? "ms" : named ? ready.find((x) => x.name === source)!.unit : rate ? "req/s" : undefined;
  return normalize({ ...base, kind: extracted || share ? "gauge" : few ? "updown" : "counter", unit, series });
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
  if (/workflow|\bruns?\b|\bsteps?\b/.test(ask)) {
    const [query, what] = /fail/.test(ask) ? ["failed_workflows by workflow", "Runs that ended as failed, one line per workflow."] : /long|slow|p\d\d/.test(ask) ? ["step_duration by step | p95", "The time 95 of 100 steps stay under."] : ["running_workflows ; running_steps", "How many are in progress, over time."];
    return { query, kind: "counter", explanation: what };
  }
  if (/5xx|error/.test(ask)) return { query: cur.startsWith("http") && !cur.includes("{") ? cur.replace(/^http/, "http{http_status>=500}") : "http{http_status>=500} rollup count | rate", kind: "counter", explanation: "Keeps only responses with a 5xx status." };
  if (/service/.test(ask) && /rollup/.test(cur) && !/\bby\b/.test(head)) return { query: cur.replace(head, `${head} by service`), explanation: "Groups the rollup by service." };
  if (/cpu/.test(ask) && /memory|\bram\b/.test(ask)) return { query: 'metric cpu | sum as "CPU" ;\nmetric memory | sum as "Memory"', kind: "updown,updown", explanation: "CPU over memory: each keeps its own unit, on one time axis." };
  if (/day ago|yesterday|last week/.test(ask) && cur) return { query: `${cur} | compare ${/week/.test(ask) ? "7d" : "1d"}`, explanation: "Adds the same line from earlier, dashed." };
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
