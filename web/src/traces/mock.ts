// The in-browser telemetry backend (?mock=1): traces with realistic shapes
// (an HTTP server span fanning out to database, cache and downstream calls,
// some failing), the log lines of each trace, metric series per service and
// log counts, all derived from the mock server's projects and services and
// seeded so a reload shows the same data. Filters follow the Kild filter
// syntax closely enough for the UI: name=…, @attr=…, status=error, kind=…,
// service=…, level>=…, "quoted words" and plain words.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { mockTraceId, mockWorkflows } from "@/workflows/mock";
import { isOver } from "@/workflows/logic";
import type { WorkflowRun, WorkflowRunView } from "@/workflows/types";
import type { TelemetryApi } from "./api";
import type { LogRecord, Series, Span, SpanKind, TraceSummary } from "./types";

const MIN = 60_000;
const H = 60 * MIN;
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;

/** mulberry32: a tiny seeded PRNG, so the mock data is stable across reloads. */
function rng(seed: number) {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}
const hex = (r: () => number, n: number) => Array.from({ length: n }, () => Math.floor(r() * 16).toString(16)).join("");
const hash = (s: string) => [...s].reduce((h, c) => (Math.imul(h, 31) + c.charCodeAt(0)) | 0, 7);

// ---------------------------------------------------------------- filters

const LEVELS = ["trace", "debug", "info", "warn", "error", "fatal"];

/** Splits a filter into tokens, keeping "quoted words" together. */
export function tokens(q: string): string[] {
  // key="quoted value" and "quoted words" keep their spaces.
  return [...(q ?? "").matchAll(/([^\s"]*)"([^"]*)"|(\S+)/g)].map((m) => (m[2] !== undefined ? `${m[1]}${m[2]}` : m[3]!)).filter(Boolean);
}

/** Does a record match the filter? `get` answers a key (name, service, @attr…), `text` the free-text haystack. */
export function matches(q: string | undefined, get: (key: string) => string | undefined, text: string): boolean {
  for (const t of tokens(q ?? "")) {
    const m = /^(@?[\w.-]+)(>=|<=|!=|=|>|<)(.*)$/.exec(t);
    if (!m) {
      if (!text.toLowerCase().includes(t.toLowerCase())) return false;
      continue;
    }
    const [, key, op, want] = m as unknown as [string, string, string, string];
    const have = get(key) ?? "";
    if (key === "level" && op !== "=" && op !== "!=") {
      const a = LEVELS.indexOf(have);
      const b = LEVELS.indexOf(want);
      const ok = op === ">=" ? a >= b : op === ">" ? a > b : op === "<=" ? a <= b : a < b;
      if (!ok) return false;
      continue;
    }
    const num = Number(want);
    if ((op === ">" || op === "<" || op === ">=" || op === "<=") && Number.isFinite(num)) {
      const h = Number(have);
      if (!(op === ">" ? h > num : op === "<" ? h < num : op === ">=" ? h >= num : h <= num)) return false;
      continue;
    }
    const eq = have.toLowerCase() === want.toLowerCase() || (want.endsWith("*") && have.toLowerCase().startsWith(want.slice(0, -1).toLowerCase()));
    if (op === "=" ? !eq : !!eq) return false;
  }
  return true;
}

// ---------------------------------------------------------------- traces

interface World {
  traces: { summary: TraceSummary; spans: Span[] }[];
  logs: LogRecord[];
  services: { id: string; name: string; envId: string; projectId: string }[];
}

const ROUTES = ["GET /orders", "POST /orders", "GET /orders/{id}", "GET /users/me", "POST /checkout", "GET /health", "GET /products", "PUT /cart"];

function servicesOf(server: MockServer): World["services"] {
  const out: World["services"] = [];
  for (const e of server.state.environments)
    for (const r of (server.state.resources[e.id] ?? []) as Resource[])
      if (r.kind !== "volume" && r.kind !== "bucket") out.push({ id: r.id, name: r.name, envId: e.id, projectId: e.projectId });
  return out;
}

function makeWorld(server: MockServer): World {
  const services = servicesOf(server);
  const traces: World["traces"] = [];
  const logs: LogRecord[] = [];
  const now = Date.now();
  const byEnv = new Map<string, World["services"]>();
  for (const s of services) byEnv.set(s.envId, [...(byEnv.get(s.envId) ?? []), s]);
  for (const [envId, svcs] of byEnv) {
    const r = rng(hash(envId));
    const n = 140;
    for (let i = 0; i < n; i++) {
      const front = svcs[0]!;
      const back = svcs[1 % svcs.length]!;
      const db = svcs.find((s) => /postgres|db|mysql|sql/i.test(s.name)) ?? svcs[2 % svcs.length]!;
      const cache = svcs.find((s) => /redis|cache/i.test(s.name));
      const traceId = hex(r, 32);
      const startMs = now - Math.floor((i / n) * 24 * H + r() * 4 * MIN);
      const route = ROUTES[Math.floor(r() * ROUTES.length)]!;
      const fails = r() < 0.12;
      const slow = r() < 0.08;
      const spans: Span[] = [];
      const span = (svc: World["services"][number], parent: Span | null, name: string, kind: SpanKind, startUs: number, durationUs: number, attrs: Record<string, string>, error = false): Span => {
        const s: Span = {
          traceId,
          spanId: hex(r, 16),
          parentSpanId: parent?.spanId,
          name,
          service: svc.name,
          resourceId: svc.id,
          environmentId: envId,
          deploymentId: `dep_${svc.id.slice(-6)}`,
          kind,
          startUs: Math.round(startUs),
          durationUs: Math.max(20, Math.round(durationUs)),
          error,
          statusMessage: error ? "" : undefined,
          attributes: attrs,
          resource: { "service.name": svc.name, "kild.service.id": svc.id, "kild.environment.id": envId, "host.name": `${svc.name}-${Math.floor(r() * 3)}`, "telemetry.sdk.language": r() < 0.5 ? "nodejs" : "go" },
          events: [],
        };
        spans.push(s);
        return s;
      };
      const t0 = startMs * 1000;
      const total = (slow ? 900_000 : 20_000 + r() * 160_000) * (route === "GET /health" ? 0.05 : 1);
      const [method, path] = route.split(" ") as [string, string];
      const root = span(front, null, route, "server", t0, total, { "http.method": method, "http.route": path, "http.status_code": fails ? "500" : "200", "url.scheme": "https", "client.address": `10.0.${Math.floor(r() * 255)}.${Math.floor(r() * 255)}` }, fails);
      let cursor = t0 + total * 0.04;
      if (route !== "GET /health") {
        if (cache) {
          const d = total * (0.02 + r() * 0.05);
          span(cache, root, "GET session", "client", cursor, d, { "db.system": "redis", "db.operation": "GET" });
          cursor += d + total * 0.01;
        }
        const callDur = total * (0.45 + r() * 0.3);
        const call = span(front, root, `${method} ${back.name}${path}`, "client", cursor, callDur, { "http.method": method, "server.address": back.name, "http.status_code": fails ? "500" : "200" }, fails);
        const handler = span(back, call, route, "server", cursor + callDur * 0.05, callDur * 0.9, { "http.method": method, "http.route": path }, fails);
        const queries = 1 + Math.floor(r() * 4);
        let qc = handler.startUs + handler.durationUs * 0.05;
        for (let k = 0; k < queries; k++) {
          const d = (handler.durationUs * 0.8) / queries * (0.5 + r() * 0.5);
          const failQ = fails && k === queries - 1;
          const op = method === "GET" ? "SELECT" : k === 0 ? "INSERT" : "SELECT";
          const q = span(db, handler, `${op} ${["orders", "users", "products", "carts"][k % 4]}`, "client", qc, d, { "db.system": "postgresql", "db.operation": op, "db.statement": `${op} * FROM ${["orders", "users", "products", "carts"][k % 4]} WHERE id = $1` }, failQ);
          if (failQ) {
            q.statusMessage = "canceling statement due to statement timeout";
            q.events = [{ timeUs: q.startUs + q.durationUs - 10, name: "exception", attributes: { "exception.type": "QueryCanceledError", "exception.message": "canceling statement due to statement timeout" } }];
          }
          qc += d + 50;
        }
        if (fails) {
          handler.statusMessage = "upstream query failed";
          handler.events = [{ timeUs: handler.startUs + handler.durationUs - 5, name: "exception", attributes: { "exception.type": "Error", "exception.message": "upstream query failed", "exception.stacktrace": "Error: upstream query failed\n    at handler (src/orders.ts:42:11)\n    at async route (src/app.ts:18:5)" } }];
          root.statusMessage = "500 Internal Server Error";
        }
        cursor += callDur + total * 0.02;
        span(front, root, "render json", "internal", cursor, total * 0.05, { "response.bytes": String(Math.floor(r() * 9000)) });
        // An orphan now and then: a span whose parent never arrived.
        if (r() < 0.1) span(back, null, "background flush", "internal", cursor, total * 0.1, {}).parentSpanId = hex(r, 16);
      }
      const svcNames = [...new Set(spans.map((s) => s.service))];
      traces.push({ summary: { traceId, rootName: root.name, service: front.name, resourceId: front.id, environmentId: envId, startMs, durationUs: Math.round(total), spans: spans.length, error: fails, services: svcNames }, spans });
      logs.push({ timeMs: startMs, level: "info", body: `${route} started`, resourceId: front.id, traceId, labels: { service: front.id, environment: envId }, attributes: { "http.route": path } });
      if (fails) logs.push({ timeMs: startMs + Math.round(total / 1000) - 1, level: "error", body: "canceling statement due to statement timeout (query took 30001ms)", resourceId: db.id, traceId, labels: { service: db.id, environment: envId }, attributes: { "db.system": "postgresql" } });
      logs.push({ timeMs: startMs + Math.round(total / 1000), level: fails ? "error" : "info", body: `${route} ${fails ? 500 : 200} in ${Math.round(total / 1000)}ms`, resourceId: front.id, traceId, labels: { service: front.id, environment: envId }, attributes: { "http.status_code": fails ? "500" : "200" } });
      if (r() < 0.2) logs.push({ timeMs: startMs - 5000, level: "warn", body: "connection pool at 80% (16/20)", resourceId: back.id, labels: { service: back.id, environment: envId }, attributes: {} });
    }
  }
  logs.sort((a, b) => b.timeMs - a.timeMs);
  return { traces, logs, services };
}

// ---------------------------------------------------------------- metrics

const BASE: Record<string, (r: () => number, t: number) => number> = {
  cpu: (r, t) => 0.15 + 0.12 * Math.sin(t / (40 * MIN)) + r() * 0.05,
  memory: (r, t) => 180e6 + 40e6 * Math.sin(t / (90 * MIN)) + r() * 8e6,
  net_rx_bps: (r, t) => 60e3 + 40e3 * Math.sin(t / (25 * MIN)) + r() * 15e3,
  net_tx_bps: (r, t) => 90e3 + 50e3 * Math.sin(t / (30 * MIN)) + r() * 20e3,
  io_write_bps: (r) => (r() < 0.2 ? r() * 2e6 : r() * 1e5),
  oom_kills: (r) => (r() < 0.01 ? 1 : 0),
  http_requests: (r, t) => 20 + 12 * Math.sin(t / (20 * MIN)) + r() * 4,
};

function metricSeries(w: World, projectId: string, q: string, env: string | undefined, start: number, end: number, step: number, agg: string, groupBy: string): Series[] {
  const [name = "", ...rest] = tokens(q);
  if (!name || name.includes("=")) throw new ApiError(400, "That isn't a metric query", `“${q}” has no metric name; start with one, like: cpu service=…. Known in the mock: ${Object.keys(BASE).join(", ")}.`, "bad_query");
  const gen = BASE[name] ?? BASE.cpu!;
  const filter = rest.join(" ");
  const svcs = w.services.filter((s) => s.projectId === projectId && (!env || s.envId === env) && matches(filter, (k) => (k === "service" ? s.id : k === "environment" ? s.envId : undefined), s.name));
  const raw: { labels: Record<string, string>; pts: [number, number][] }[] = [];
  for (const s of svcs) {
    const replicas = /web|api/i.test(s.name) ? 2 : 1;
    for (let rep = 0; rep < replicas; rep++) {
      const pts: [number, number][] = [];
      for (let t = Math.floor(start / step) * step; t <= end; t += step) {
        const r = rng(hash(`${s.id}${rep}${name}${t}`));
        pts.push([t, Math.max(0, gen(r, t + hash(s.id)) / replicas)]);
      }
      raw.push({ labels: { service: s.id, replica: String(rep), environment: s.envId }, pts });
    }
  }
  if (agg === "none") return raw.map((x) => ({ name, labels: x.labels, points: x.pts }));
  const groups = new Map<string, [number, number[]][]>();
  for (const x of raw) {
    const key = groupBy ? (x.labels[groupBy] ?? "") : "";
    const g = groups.get(key) ?? x.pts.map(([t]) => [t, []] as [number, number[]]);
    x.pts.forEach(([, v], i) => g[i]?.[1].push(v));
    groups.set(key, g);
  }
  const reduce = (vs: number[]) => (agg === "avg" ? vs.reduce((a, b) => a + b, 0) / (vs.length || 1) : agg === "max" ? Math.max(...vs) : agg === "min" ? Math.min(...vs) : vs.reduce((a, b) => a + b, 0));
  return [...groups].map(([key, pts]) => ({ name, labels: groupBy ? { [groupBy]: key } : {}, points: pts.map(([t, vs]) => [t, reduce(vs)] as [number, number]) }));
}

// ---------------------------------------------------------------- api

// ---------------------------------------------------------------- runs of workflows

const us = (iso: string) => Date.parse(iso) * 1000;

/** The trace of a run as core/api/workflow_signals.go writes it: the run, its steps, their tries, and what the app sent in them. */
function runSpans(r: WorkflowRunView): Span[] {
  const traceId = mockTraceId(r.id);
  const now = Date.now() * 1000;
  const over = isOver(r);
  const id = (...k: (string | number)[]) => mockTraceId([r.id, ...k].join("/")).slice(0, 16);
  const span = (o: Partial<Span> & Pick<Span, "spanId" | "name" | "startUs" | "durationUs">): Span => ({ traceId, service: r.serviceName, resourceId: r.serviceId, environmentId: r.environmentId, deploymentId: r.deploymentId, kind: "internal", error: false, resource: {}, events: [], ...o, attributes: { "kild.workflow.name": r.workflow, "kild.workflow.run.id": r.id, ...o.attributes } });
  const root = id();
  const out = [span({ spanId: root, name: r.workflow, startUs: us(r.createdAt), durationUs: (r.endedAt ? us(r.endedAt) : now) - us(r.createdAt), running: !over || undefined, error: r.status === "failed", statusMessage: r.error?.message, attributes: { "kild.workflow.cause": r.event, "kild.workflow.status": r.status } })];
  for (const s of r.timeline) {
    if (s.state === "skipped" || s.takenOver) continue;
    const from = us(s.startedAt ?? s.askedAt);
    const to = s.endedAt ? us(s.endedAt) : now;
    const step = id(s.position);
    out.push(span({ spanId: step, parentSpanId: root, name: s.name, startUs: from, durationUs: to - from, running: !s.endedAt || undefined, error: s.state === "failed", statusMessage: s.error?.message, attributes: { "kild.workflow.step": s.name, "kild.workflow.step.kind": s.kind, "kild.workflow.status": s.state, ...(s.event && { "kild.workflow.event": s.event }), ...(s.runId && { "kild.workflow.child.run.id": s.runId, "kild.workflow.child.name": s.workflow! }) } }));
    if (s.kind !== "run") continue;
    const tries = s.tries.map((t) => ({ at: us(t.at), took: t.ms * 1000, error: t.error.message as string | undefined }));
    const last = s.tries.at(-1);
    if (s.state !== "failed" && (s.endedAt || s.busy)) tries.push({ at: last ? us(last.at) + last.ms * 1000 + 5_000_000 : from, took: 0, error: undefined });
    tries.forEach((t, k) => {
      const took = Math.max(t.took || to - t.at, 1000);
      const at = { spanId: id(s.position, k), startUs: t.at, durationUs: took };
      out.push(span({ ...at, parentSpanId: step, name: `try ${k + 1}`, kind: "client", error: !!t.error, statusMessage: t.error, running: (!t.took && !s.endedAt) || undefined, attributes: { "kild.workflow.step": s.name, "kild.workflow.attempt": String(k + 1) } }));
      // What the app itself sends over OpenTelemetry hangs under the try that called it.
      if (t.took || s.endedAt) out.push({ ...span({ spanId: id(s.position, k, "db"), parentSpanId: at.spanId, name: /mail/.test(s.name) ? "POST api.mail.example" : "SELECT orders", kind: "client", startUs: t.at + took * 0.15, durationUs: took * 0.6, error: !!t.error, statusMessage: t.error }), attributes: { "db.system": "postgresql" } });
    });
  }
  return out;
}

const runSummary = (r: WorkflowRun, spans: number): TraceSummary => ({ traceId: mockTraceId(r.id), rootName: r.workflow, service: r.serviceName, resourceId: r.serviceId, environmentId: r.environmentId, startMs: Date.parse(r.createdAt), durationUs: (r.endedAt ? us(r.endedAt) : Date.now() * 1000) - us(r.createdAt), spans, error: r.status === "failed", services: [r.serviceName], run: { id: r.id, workflow: r.workflow, status: r.status, running: !isOver(r) || undefined } });

let instance: TelemetryApi | null = null;
export function mockTelemetry(): TelemetryApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockTelemetry(server));
}

export function createMockTelemetry(server: MockServer, opts: { latency?: number } = {}): TelemetryApi {
  let world: World | null = null;
  const w = () => (world ??= makeWorld(server));
  const wait = () => sleep(opts.latency ?? 120 + Math.random() * 200);
  const envsOf = (projectId: string) => new Set(server.state.environments.filter((e) => e.projectId === projectId).map((e) => e.id));
  const range = (start?: number, end?: number, def = H) => {
    const e = end || Date.now();
    return [start || e - def, e] as const;
  };
  // Tests give a server of their own, which has no workflows.
  const runs = async (projectId: string) => (server === mockServer() ? await Promise.all((await mockWorkflows().runs(projectId, {})).items.map(async (r) => runSummary(r, runSpans(await mockWorkflows().run(projectId, r.id)).length))) : []);
  return {
    async traces(projectId, q) {
      await wait();
      const envs = envsOf(projectId);
      const [start, end] = range(q.start, q.end);
      const out = w()
        .traces.filter(({ summary: s, spans }) => {
          if (q.workflow || !envs.has(s.environmentId ?? "") || (q.environment && s.environmentId !== q.environment)) return false;
          if (s.startMs < start || s.startMs > end) return false;
          if (q.errors && !s.error) return false;
          if (q.minDurationMs && !spans.some((x) => x.durationUs >= q.minDurationMs! * 1000)) return false;
          if (q.service && !spans.some((x) => x.resourceId === q.service)) return false;
          if (q.serviceName && !spans.some((x) => x.service === q.serviceName)) return false;
          return !q.q || spans.some((x) => matches(q.q, (k) => spanField(x, k), x.name));
        })
        .map((t) => t.summary)
        .concat((await runs(projectId)).filter((s) => (!q.workflow || q.workflow === "*" || q.workflow === s.run!.workflow) && (!q.environment || s.environmentId === q.environment) && s.startMs >= start && s.startMs <= end && (!q.errors || s.error) && (!q.minDurationMs || !s.run!.running && s.durationUs >= q.minDurationMs * 1000) && (!q.service || s.resourceId === q.service) && (!q.q || matches(q.q, (k) => (k === "name" ? s.rootName : k === "status" ? (s.error ? "error" : "ok") : undefined), s.rootName))))
        .sort((a, b) => b.startMs - a.startMs)
        .slice(0, q.limit || 50);
      return clone(out);
    },
    async trace(projectId, traceId) {
      await wait();
      if (!/^[0-9a-f]{32}$/.test(traceId)) throw new ApiError(400, "That isn't a trace id", `“${traceId}” should be 32 hexadecimal characters, like the traceparent header's second part or the X-Kild-Trace-Id response header.`, "bad_trace_id");
      const envs = envsOf(projectId);
      const t = w().traces.find((x) => x.summary.traceId === traceId && envs.has(x.summary.environmentId ?? ""));
      const r = !t && (await runs(projectId)).find((s) => s.traceId === traceId)?.run;
      if (r) {
        const run = await mockWorkflows().run(projectId, r.id);
        return { traceId, run: { ...r, status: run.status, running: !isOver(run) || undefined }, spans: runSpans(run).sort((a, b) => a.startUs - b.startUs) };
      }
      if (!t) throw new ApiError(404, "Trace not found", `No spans of trace ${traceId} in this project. It may be older than telemetry.traces.retention, still arriving (spans are batched for a few seconds), or sent by another project.`, "not_found");
      return { traceId, spans: clone(t.spans).sort((a, b) => a.startUs - b.startUs) };
    },
    async metrics(projectId, q) {
      await wait();
      const [start, end] = range(q.start, q.end);
      const step = q.step || Math.max(10_000, Math.round((end - start) / 120));
      return metricSeries(w(), projectId, q.q, q.environment, start, end, step, q.aggregate || "sum", q.groupBy ?? "");
    },
    async logCount(projectId, q) {
      await wait();
      const [start, end] = range(q.start, q.end);
      const step = q.step || Math.max(10_000, Math.round((end - start) / 60));
      const envs = envsOf(projectId);
      const buckets = new Map<number, number>();
      let total = 0;
      for (const l of w().logs) {
        const env = l.labels?.environment ?? "";
        if (l.timeMs < start || l.timeMs > end || !envs.has(env) || (q.environment && env !== q.environment)) continue;
        if (!matches(q.q, (k) => logField(l, k), l.body)) continue;
        const b = Math.floor(l.timeMs / step) * step;
        buckets.set(b, (buckets.get(b) ?? 0) + 1);
        total++;
      }
      return { points: [...buckets].sort((a, b) => a[0] - b[0]), total };
    },
    async logs(projectId, q) {
      await wait();
      const envs = envsOf(projectId);
      const [start, end] = q.traceId ? [0, Infinity] : range(q.start, q.end);
      const offset = Number(q.cursor) || 0;
      const limit = q.limit || 100;
      let all = w().logs.filter((l) => {
        const env = l.labels?.environment ?? "";
        if (!envs.has(env) || (q.environment && env !== q.environment)) return false;
        if (q.traceId && l.traceId !== q.traceId) return false;
        if (l.timeMs < start || l.timeMs > end) return false;
        return matches(q.q, (k) => logField(l, k), l.body);
      });
      if (q.ascending) all = [...all].reverse();
      const items = all.slice(offset, offset + limit);
      return { items: clone(items), next: offset + limit < all.length ? String(offset + limit) : undefined };
    },
    async otlp(resourceId) {
      await wait();
      const s = w().services.find((x) => x.id === resourceId);
      if (!s) throw new ApiError(404, "Service not found", `No service ${resourceId}. It may have been deleted; reload the canvas.`, "not_found");
      return {
        endpoint: "https://kild.example.com/otlp",
        enabled: true,
        env: {
          OTEL_EXPORTER_OTLP_ENDPOINT: "https://kild.example.com/otlp",
          OTEL_EXPORTER_OTLP_PROTOCOL: "http/protobuf",
          OTEL_EXPORTER_OTLP_HEADERS: `authorization=Bearer kild_otlp_${hash(resourceId).toString(36)}`,
          OTEL_SERVICE_NAME: s.name,
          OTEL_RESOURCE_ATTRIBUTES: `kild.service.id=${s.id},kild.environment.id=${s.envId}`,
        },
      };
    },
  };
}

function spanField(s: Span, k: string): string | undefined {
  if (k.startsWith("@")) return s.attributes?.[k.slice(1)] ?? s.resource?.[k.slice(1)];
  switch (k) {
    case "name":
      return s.name;
    case "service":
      return s.resourceId;
    case "status":
      return s.error ? "error" : "ok";
    case "kind":
      return s.kind;
    case "duration":
      return String(s.durationUs / 1000);
  }
  return undefined;
}

function logField(l: LogRecord, k: string): string | undefined {
  if (k.startsWith("@")) return l.attributes?.[k.slice(1)];
  if (k === "level") return l.level;
  if (k === "service") return l.resourceId;
  if (k === "trace") return l.traceId;
  return l.labels?.[k];
}
