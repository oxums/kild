// Kild's telemetry prelude (D130), part of every isolate function's bundle
// (bootstrap.ts imports it). It installs the global `kild` API (the types are
// core/functions/kild.d.ts, shipped in every function as .kild/kild.d.ts) and
// tags console lines, so a function is traced and its logs are correlated
// with no import and no setup.
//
// What KILD_TELEMETRY (JSON: traces, logs, metrics, sample) turns on:
//   - logs: every console.* and kild.log line starts with a tag the runner
//     takes out again (ring.go): "\x1e" + {"l":level,"t":traceId,"s":spanId,"a":attrs} + "\x1f ".
//     The line keeps its text; Kild's log view links it to its trace.
//   - traces, metrics on f/deno: Deno's built-in OpenTelemetry (OTEL_DENO,
//     set by the runner) traces Deno.serve, fetch and console and exports to
//     Kild's OTLP receiver; kild.trace/span/metric use Deno.telemetry's
//     tracer and meter, so their spans nest under Deno's.
//     docs.deno.com/runtime/fundamentals/open_telemetry
//   - traces, metrics on f/workerd: this file is the tracer (no OTel SDK):
//     a server span per request continuing its traceparent, a client span per
//     outgoing fetch (which carries traceparent on), spans for kild.trace,
//     and gauges for kild.metric, held in AsyncLocalStorage and sent as
//     OTLP/HTTP JSON after each invocation through the KILD_OTLP service
//     binding, a channel to the receiver only (no egress opened).
//     opentelemetry.io/docs/specs/otlp/#otlphttp, w3.org/TR/trace-context
//
// Sampling keeps a trace when the last 56 bits of its id are below
// sample × 2^56: OTel's TraceIdRatioBased, the same rule as Kild's core and
// receiver (core/otlp/sample.go), so every part of a trace agrees.
import { AsyncLocalStorage } from "node:async_hooks";

type Attrs = Record<string, unknown>;
type Env = Record<string, unknown>;

export interface KildSpan {
  readonly traceId: string;
  readonly spanId: string;
  setAttribute(key: string, value: unknown): KildSpan;
  setAttributes(attributes: Attrs): KildSpan;
  addEvent(name: string, attributes?: Attrs): KildSpan;
  recordException(error: unknown): KildSpan;
  setStatus(status: "ok" | "error", message?: string): KildSpan;
  end(): void;
}

type Level = "debug" | "info" | "warn" | "error";
type Signals = { traces: boolean; logs: boolean; metrics: boolean; sample: number };

// deno-lint-ignore no-explicit-any
declare const Deno: any;
const isDeno = typeof Deno !== "undefined";

let sig: Signals = { traces: false, logs: false, metrics: false, sample: 1 };
let configured = false;

// The console as it was, for kild.log and the prelude's own messages (never tagged twice).
const out: Record<Level, (...a: unknown[]) => void> = {
  debug: console.debug.bind(console),
  info: console.info.bind(console),
  warn: console.warn.bind(console),
  error: console.error.bind(console),
};
const log0 = console.log.bind(console);

// ---- helpers ----

const ZERO = /^0+$/;
function hex(bytes: number): string {
  for (;;) {
    const b = crypto.getRandomValues(new Uint8Array(bytes));
    const h = Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
    if (!ZERO.test(h)) return h;
  }
}

function sampled(traceId: string): boolean {
  if (sig.sample >= 1) return true;
  if (sig.sample <= 0) return false;
  return BigInt("0x" + traceId.slice(18)) < BigInt(Math.floor(sig.sample * 2 ** 56));
}

const TP = /^([0-9a-f]{2})-([0-9a-f]{32})-([0-9a-f]{16})-([0-9a-f]{2})(-.*)?$/;
function parseTraceparent(v: string | null): { traceId: string; spanId: string } | undefined {
  const m = v ? TP.exec(v.trim()) : null;
  if (!m || m[1] === "ff" || (m[1] === "00" && m[5]) || ZERO.test(m[2]!) || ZERO.test(m[3]!)) return undefined;
  return { traceId: m[2]!, spanId: m[3]! };
}

const text = (e: unknown) => (e instanceof Error ? `${e.name}: ${e.message}` : String(e));

// An OTel attribute value: primitives as they are, the rest as JSON.
function attrValue(v: unknown): string | number | boolean | (string | number | boolean)[] {
  if (typeof v === "string" || typeof v === "number" || typeof v === "boolean") return v;
  if (Array.isArray(v) && v.every((x) => ["string", "number", "boolean"].includes(typeof x))) return v as (string | number | boolean)[];
  if (v instanceof Error) return text(v);
  try {
    return JSON.stringify(v) ?? String(v);
  } catch {
    return String(v);
  }
}

function clean(attrs: Attrs | undefined): Record<string, ReturnType<typeof attrValue>> | undefined {
  if (!attrs) return undefined;
  const o: Record<string, ReturnType<typeof attrValue>> = {};
  for (const [k, v] of Object.entries(attrs)) if (v !== undefined && v !== null) o[k] = attrValue(v);
  return o;
}

// ---- spans ----

const NOOP: KildSpan = {
  traceId: "",
  spanId: "",
  setAttribute: () => NOOP,
  setAttributes: () => NOOP,
  addEvent: () => NOOP,
  recordException: () => NOOP,
  setStatus: () => NOOP,
  end() {},
};

// Deno: Deno.telemetry's spans (an OpenTelemetry.js Span) behind KildSpan.
const SPAN_KEY = Symbol.for("OpenTelemetry Context Key SPAN");
// deno-lint-ignore no-explicit-any
function denoSpan(s: any): KildSpan {
  const c = s.spanContext();
  const w: KildSpan = {
    traceId: c.traceId,
    spanId: c.spanId,
    setAttribute: (k, v) => (s.setAttribute(k, attrValue(v)), w),
    setAttributes: (a) => (s.setAttributes(clean(a)), w),
    addEvent: (n, a) => (s.addEvent(n, clean(a)), w),
    recordException: (e) => (s.recordException(e instanceof Error ? e : String(e)), w),
    setStatus: (st, m) => (s.setStatus({ code: st === "error" ? 2 : 1, message: m }), w),
    end: () => s.end(),
  };
  return w;
}
// deno-lint-ignore no-explicit-any
let denoTracer: any;
const tracer = () => (denoTracer ??= Deno.telemetry.tracerProvider.getTracer("kild"));

// workerd: the prelude's own spans, in AsyncLocalStorage while they run.
const SERVER = 2;
const CLIENT = 3;
const INTERNAL = 1;
const als = new AsyncLocalStorage<LiteSpan>();
const pending = { spans: [] as unknown[], points: [] as unknown[] };

class LiteSpan implements KildSpan {
  readonly attrs: Attrs = {};
  readonly events: { t: number; name: string; attrs?: Attrs }[] = [];
  readonly start = Date.now(); // workerd advances clocks only across I/O (a Spectre mitigation), so durations are I/O time
  status = 0;
  message = "";
  done = false;
  constructor(
    readonly name: string,
    readonly kind: number,
    readonly traceId: string,
    readonly spanId: string,
    readonly parent: string,
    readonly keep: boolean,
    attrs?: Attrs,
  ) {
    if (attrs) this.setAttributes(attrs);
  }
  setAttribute(k: string, v: unknown) {
    if (v !== undefined && v !== null) this.attrs[k] = v;
    return this;
  }
  setAttributes(a: Attrs) {
    for (const [k, v] of Object.entries(a)) this.setAttribute(k, v);
    return this;
  }
  addEvent(name: string, attrs?: Attrs) {
    this.events.push({ t: Date.now(), name, attrs });
    return this;
  }
  recordException(e: unknown) {
    return this.addEvent("exception", {
      "exception.type": e instanceof Error ? e.name : typeof e,
      "exception.message": e instanceof Error ? e.message : String(e),
      "exception.stacktrace": e instanceof Error ? e.stack : undefined,
    });
  }
  setStatus(st: "ok" | "error", m?: string) {
    this.status = st === "error" ? 2 : 1;
    this.message = m ?? "";
    return this;
  }
  end() {
    if (this.done) return;
    this.done = true;
    if (this.keep && sig.traces) pending.spans.push(this.otlp(Date.now()));
  }
  otlp(end: number) {
    return {
      traceId: this.traceId,
      spanId: this.spanId,
      parentSpanId: this.parent || undefined,
      name: this.name,
      kind: this.kind,
      startTimeUnixNano: ns(this.start),
      endTimeUnixNano: ns(end),
      attributes: kv(this.attrs),
      events: this.events.map((e) => ({ timeUnixNano: ns(e.t), name: e.name, attributes: kv(e.attrs ?? {}) })),
      status: this.status ? { code: this.status, message: this.message || undefined } : undefined,
    };
  }
}

const ns = (ms: number) => `${Math.round(ms)}000000`;
function anyValue(v: unknown): unknown {
  const x = attrValue(v);
  if (Array.isArray(x)) return { arrayValue: { values: x.map(anyValue) } };
  if (typeof x === "boolean") return { boolValue: x };
  if (typeof x === "number") return Number.isSafeInteger(x) ? { intValue: x } : { doubleValue: x };
  return { stringValue: x };
}
const kv = (a: Attrs) => Object.entries(a).filter(([, v]) => v !== undefined && v !== null).map(([key, v]) => ({ key, value: anyValue(v) }));

function lite(name: string, kind: number, attrs?: Attrs, parent = als.getStore()): LiteSpan {
  const traceId = parent?.traceId ?? hex(16);
  return new LiteSpan(name, kind, traceId, hex(8), parent?.spanId ?? "", parent ? parent.keep : sampled(traceId), attrs);
}

type Mode = "off" | "deno" | "lite";
let mode: Mode = "off";

/** The span code runs in now, if any. */
function current(): KildSpan | undefined {
  if (!sig.traces) return undefined;
  if (mode === "deno") {
    const s = Deno.telemetry.contextManager.active()?.getValue(SPAN_KEY);
    const c = s?.spanContext?.();
    return c && !ZERO.test(c.traceId) && typeof s.addEvent === "function" ? denoSpan(s) : undefined;
  }
  return mode === "lite" ? als.getStore() : undefined;
}

function settle<T>(s: KildSpan, fn: (s: KildSpan) => T): T {
  const fail = (e: unknown) => {
    s.recordException(e).setStatus("error", text(e));
    s.end();
  };
  let r: T;
  try {
    r = fn(s);
  } catch (e) {
    fail(e);
    throw e;
  }
  if (r && typeof (r as { then?: unknown }).then === "function") {
    return (r as unknown as Promise<unknown>).then(
      (v) => (s.end(), v),
      (e) => {
        fail(e);
        throw e;
      },
    ) as T;
  }
  s.end();
  return r;
}

function trace<T>(name: string, a: Attrs | ((s: KildSpan) => T), f?: (s: KildSpan) => T): T {
  const fn = (typeof a === "function" ? a : f) as (s: KildSpan) => T;
  const attrs = typeof a === "function" ? undefined : a;
  if (typeof fn !== "function") throw new TypeError("kild.trace(name, fn) or kild.trace(name, attributes, fn): fn must be a function");
  if (sig.traces && mode === "deno") return tracer().startActiveSpan(name, { attributes: clean(attrs) }, (s: unknown) => settle(denoSpan(s), fn));
  if (sig.traces && mode === "lite") {
    const s = lite(name, INTERNAL, attrs);
    return als.run(s, () => settle(s, fn));
  }
  return fn(NOOP);
}

function span(name: string, attrs?: Attrs): KildSpan {
  if (sig.traces && mode === "deno") return denoSpan(tracer().startSpan(name, { attributes: clean(attrs) }));
  if (sig.traces && mode === "lite") return lite(name, INTERNAL, attrs);
  return NOOP;
}

// ---- logs ----

function tagged(level: Level, args: unknown[], attrs?: Attrs): unknown[] {
  if (!sig.logs) return args;
  const t: Record<string, unknown> = { l: level };
  const s = current();
  if (s?.traceId) {
    t.t = s.traceId;
    t.s = s.spanId;
  }
  if (attrs) {
    const a: Record<string, string> = {};
    for (const [k, v] of Object.entries(attrs)) if (v !== undefined) a[k] = typeof v === "string" ? v : JSON.stringify(attrValue(v));
    if (Object.keys(a).length) t.a = a;
  }
  // No "%" in the tag: console would read it as a format specifier.
  const head = "\x1e" + JSON.stringify(t).replace(/%/g, "\\u0025") + "\x1f";
  return typeof args[0] === "string" ? [head + " " + args[0], ...args.slice(1)] : [head, ...args];
}

function logAt(level: Level) {
  return (message: unknown, attributes?: Attrs) => {
    out[level](...tagged(level, [message], attributes));
    if (sig.traces) current()?.addEvent(typeof message === "string" ? message : text(message), { "log.severity": level, ...attributes });
  };
}

function wrapConsole() {
  const c = console as unknown as Record<string, (...a: unknown[]) => void>;
  for (const [name, level, orig] of [
    ["debug", "debug", out.debug],
    ["log", "info", log0],
    ["info", "info", out.info],
    ["warn", "warn", out.warn],
    ["error", "error", out.error],
  ] as const) {
    c[name] = (...args: unknown[]) => orig(...tagged(level, args));
  }
}

// ---- metrics ----

// deno-lint-ignore no-explicit-any
const gauges = new Map<string, any>();
function metric(name: string, value: number, attrs?: Attrs) {
  if (!sig.metrics || typeof value !== "number" || !Number.isFinite(value)) return;
  if (mode === "deno") {
    let g = gauges.get(name);
    if (!g) gauges.set(name, (g = Deno.telemetry.meterProvider.getMeter("kild").createGauge(name)));
    g.record(value, clean(attrs));
  } else if (mode === "lite") {
    pending.points.push({ name, gauge: { dataPoints: [{ asDouble: value, timeUnixNano: ns(Date.now()), attributes: kv(attrs ?? {}) }] } });
  }
}

// ---- workerd: export ----

type Exporter = { otlp: { fetch(url: string, init: RequestInit): Promise<Response> }; headers: Record<string, string>; resource: unknown[] };
let exporter: Exporter | undefined;
let warnedAt = 0;

function pairs(v: unknown): [string, string][] {
  if (typeof v !== "string" || !v) return [];
  return v.split(",").flatMap((p) => {
    const i = p.indexOf("=");
    if (i <= 0) return [];
    try {
      return [[p.slice(0, i).trim(), decodeURIComponent(p.slice(i + 1).trim())] as [string, string]];
    } catch {
      return [];
    }
  });
}

async function post(path: string, doc: unknown) {
  try {
    const res = await exporter!.otlp.fetch("http://kild-otlp" + path, {
      method: "POST",
      headers: { ...exporter!.headers, "content-type": "application/json" },
      body: JSON.stringify(doc),
    });
    const body = await res.text();
    if (!res.ok) throw new Error(`HTTP ${res.status}: ${body.slice(0, 300)}`);
  } catch (e) {
    if (Date.now() - warnedAt > 60_000) {
      warnedAt = Date.now();
      out.warn(
        `Kild could not send this function's ${path.slice(4)} to its OTLP receiver (${text(e)}). Telemetry is dropped until it can; the function itself is fine. ` +
          "Check that the receiver runs (Settings → telemetry.otlp.enabled) and redeploy the function after changing telemetry.otlp.token_key.",
      );
    }
  }
}

/** Sends what this isolate's invocations recorded (workerd; call through ctx.waitUntil). */
export async function flush(): Promise<void> {
  if (mode !== "lite" || !exporter || (!pending.spans.length && !pending.points.length)) return;
  const spans = pending.spans.splice(0);
  const metrics = pending.points.splice(0);
  const resource = { attributes: exporter.resource };
  const scope = { name: "kild" };
  await Promise.all([
    spans.length ? post("/v1/traces", { resourceSpans: [{ resource, scopeSpans: [{ scope, spans }] }] }) : undefined,
    metrics.length ? post("/v1/metrics", { resourceMetrics: [{ resource, scopeMetrics: [{ scope, metrics }] }] }) : undefined,
  ]);
}

// The content type and length of a request or an answer (what a stream sends has no length).
function content(s: KildSpan, kind: "request" | "response", h: Headers) {
  const type = h.get("content-type");
  const size = Number(h.get("content-length") ?? "");
  if (type) s.setAttribute(`http.${kind}.header.content-type`, type);
  if (size > 0) s.setAttribute(`http.${kind}.body.size`, size);
}

// Outgoing fetch: a client span, and the trace context passed on.
function wrapFetch() {
  const orig = globalThis.fetch;
  globalThis.fetch = function (input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
    if (!sig.traces || !als.getStore()) return orig(input, init);
    const req = new Request(input, init);
    const u = new URL(req.url);
    const s = lite(req.method, CLIENT, { "http.request.method": req.method, "url.full": u.origin + u.pathname, "url.scheme": u.protocol.slice(0, -1), "server.address": u.hostname });
    content(s, "request", req.headers);
    req.headers.set("traceparent", `00-${s.traceId}-${s.spanId}-${s.keep ? "01" : "00"}`);
    return als.run(s, () => orig(req)).then(
      (res) => {
        s.setAttribute("http.response.status_code", res.status);
        content(s, "response", res.headers);
        if (res.status >= 400) s.setStatus("error");
        s.end();
        return res;
      },
      (e) => {
        s.recordException(e).setStatus("error", text(e));
        s.end();
        throw e;
      },
    );
  } as typeof fetch;
}

/**
 * Runs one request: on workerd, inside a server span that continues the
 * request's traceparent. Deno traces requests itself, and gets the content's
 * type and length added to its span.
 */
export function serve(req: Request, run: () => Promise<Response>): Promise<Response> {
  if (mode === "deno" && sig.traces) {
    const s = current();
    if (!s) return run();
    content(s, "request", req.headers);
    return run().then((res) => (content(s, "response", res.headers), res));
  }
  if (mode !== "lite" || !sig.traces) return run();
  const url = new URL(req.url);
  const p = parseTraceparent(req.headers.get("traceparent"));
  const traceId = p?.traceId ?? hex(16);
  const s = new LiteSpan(req.method, SERVER, traceId, hex(8), p?.spanId ?? "", sampled(traceId), {
    "http.request.method": req.method,
    "url.path": url.pathname,
    "url.scheme": url.protocol.slice(0, -1),
    "server.address": url.hostname,
    "user_agent.original": req.headers.get("user-agent"),
  });
  content(s, "request", req.headers);
  return als.run(s, async () => {
    try {
      const res = await run();
      s.setAttribute("http.response.status_code", res.status);
      content(s, "response", res.headers);
      if (res.status >= 500) s.setStatus("error");
      return res;
    } catch (e) {
      s.recordException(e).setStatus("error", text(e));
      throw e;
    } finally {
      s.end();
    }
  });
}

/** Reads KILD_TELEMETRY and the OTEL_* variables once (Deno at load, workerd at the first request). */
export function configure(env: Env) {
  if (configured) return;
  configured = true;
  try {
    const raw = env.KILD_TELEMETRY;
    if (typeof raw === "string" && raw) sig = { ...sig, ...JSON.parse(raw) };
  } catch {
    out.warn("KILD_TELEMETRY is not valid JSON: tracing and log tags are off. Redeploy the function; if it persists, report it.");
  }
  if (isDeno) {
    // Deno panics on Deno.telemetry's tracer when its tracing is off (OTEL_DENO_TRACING=false), so traces are only used when on.
    mode = (sig.traces || sig.metrics) && Deno.telemetry ? "deno" : "off";
    if (!Deno.telemetry) sig = { ...sig, traces: false, metrics: false };
  } else if (sig.traces || sig.metrics) {
    const otlp = env.KILD_OTLP as Exporter["otlp"] | undefined;
    if (otlp && typeof otlp.fetch === "function") {
      const res = new Map<string, string>(pairs(env.OTEL_RESOURCE_ATTRIBUTES));
      if (typeof env.OTEL_SERVICE_NAME === "string") res.set("service.name", env.OTEL_SERVICE_NAME);
      res.set("telemetry.sdk.name", "kild").set("telemetry.sdk.language", "js").set("process.runtime.name", "workerd");
      exporter = { otlp, headers: Object.fromEntries(pairs(env.OTEL_EXPORTER_OTLP_HEADERS)), resource: kv(Object.fromEntries(res)) };
      mode = "lite";
      wrapFetch();
    } else sig = { ...sig, traces: false, metrics: false };
  }
  if (sig.logs) wrapConsole();
}

/** The global kild API (kild.d.ts). */
export const api = {
  trace,
  span,
  log: { debug: logAt("debug"), info: logAt("info"), warn: logAt("warn"), error: logAt("error") },
  metric,
  get traceId() {
    return current()?.traceId || undefined;
  },
  get enabled() {
    return { traces: sig.traces, logs: sig.logs, metrics: sig.metrics };
  },
};
(globalThis as unknown as { kild: typeof api }).kild = api;

if (isDeno) {
  const env: Env = {};
  for (const k of ["KILD_TELEMETRY"]) {
    try {
      env[k] = Deno.env.get(k);
    } catch {
      // not in --allow-env: telemetry stays off
    }
  }
  configure(env);
}
