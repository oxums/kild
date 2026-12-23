// @kild/component-sdk: write Kild components in TypeScript (D99).
//
// A component is a process the Kild host spawns. This runtime does the parts
// every component shares, the same way the Go SDK (sdk/go) does:
//   - the handshake: refuse to run without the host's magic cookie, listen,
//     print `kild|1|<unix|tcp>|<address>` on stdout;
//   - Connect-protocol HTTP/2 (h2c) serving with the per-instance bearer token;
//   - kild.component.v1 (GetInfo, ValidateConfig, Configure, TestConfig,
//     ResolveOptions, MigrateConfig, Reconcile) from your plugin's hooks;
//   - the gRPC health service (SERVING once configured);
//   - structured JSON logs on stderr, which the host shows in the component's log view;
//   - a graceful stop when the host closes stdin.
// You write the info, configure, and your kind's service methods.
//
//   import { serve, service } from "@kild/component-sdk";
//   import { EgressService } from "@kild/component-sdk/gen/kild/egress/v1/egress_pb.js";
//   serve((env) => ({ info: {...}, configure(cfg) {...}, services: [service(EgressService, { ... })] }));

import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import type { DescMessage, DescMethod, DescService, MessageInitShape, MessageShape } from "@bufbuild/protobuf";
import type { GenService, GenServiceMethods } from "@bufbuild/protobuf/codegenv2";
import { createServer as createH2Server } from "node:http2";
import type { Http2ServerRequest, Http2ServerResponse, ServerHttp2Session } from "node:http2";
import { timingSafeEqual } from "node:crypto";
import { rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

import {
  ConfigReload,
  ConfigureResponseSchema,
  ConfigureRequestSchema,
  ContractVersionSchema,
  DiagnosticsSchema,
  FieldErrorSchema,
  GetInfoRequestSchema,
  GetInfoResponseSchema,
  MigrateConfigRequestSchema,
  MigrateConfigResponseSchema,
  ReconcileRequestSchema,
  ReconcileResponseSchema,
  ResolveOptionsRequestSchema,
  ResolveOptionsResponseSchema,
  TestConfigRequestSchema,
  TestConfigResponseSchema,
  ValidateConfigRequestSchema,
  ValidateConfigResponseSchema,
} from "./gen/kild/component/v1/component_pb.js";
import type { Diagnostics, FieldError, OptionSchema, ResolveOptionsRequest } from "./gen/kild/component/v1/component_pb.js";

/** The handshake protocol and the environment the host sets (sdk/go/main.go). */
export const PROTOCOL_VERSION = 1;
export const COMPONENT_CONTRACT = "1.0";
const MAGIC = "6f1d3c2e-kild-component-v1";

export type Json = null | boolean | number | string | Json[] | { [k: string]: Json };

/** What GetInfo answers. The "component" contract is added for you. */
export interface Info {
  id: string; // "e/hello-ts"
  kind: string; // "egress"
  role?: string; // ingress only
  version: string;
  displayName?: string;
  description?: string;
  icon?: string;
  docsUrl?: string;
  /** Kind contract → versions, e.g. { egress: ["1.0"] }. */
  contracts: Record<string, string[]>;
  /** JSON Schema 2020-12 (the subset the form renders). Give every field a default. */
  instanceSchema?: Record<string, Json>;
  bindingSchema?: Record<string, Json>;
  configVersion?: number;
  /** configure may be called on a running instance. */
  liveReload?: boolean;
  provides?: string[];
  /** "stable" (default), "beta" or "experimental": with the package's signature it gives the support tier. */
  stability?: "stable" | "beta" | "experimental";
}

/** What a plugin gets from the runtime. */
export interface Env {
  instanceId: string;
  stateDir: string; // persistent per instance
  log: Logger;
}

export interface Logger {
  debug(msg: string, attrs?: Record<string, unknown>): void;
  info(msg: string, attrs?: Record<string, unknown>): void;
  warn(msg: string, attrs?: Record<string, unknown>): void;
  error(msg: string, attrs?: Record<string, unknown>): void;
}

export interface CallContext {
  signal: AbortSignal;
  headers: Record<string, string | string[] | undefined>;
}

/** A config problem, addressed by JSON pointer ("/token", "" for the whole document). */
export interface Issue {
  path: string;
  message: string;
  code?: string; // "required", "format", "unreachable"…
}

/** A running component. Only info and configure are required. */
export interface Plugin<C = Record<string, Json>> {
  info: Info;
  /** Applies a validated config. Throw to keep the old one. */
  configure(config: C): void | Promise<void>;
  /** Checks the schema cannot express; runs after the schema checks passed. */
  validate?(config: C, binding: boolean): Issue[] | Promise<Issue[]>;
  /** The "Test connection" button. Default: the schema checks only. */
  test?(config: C): MessageInitShape<typeof TestConfigResponseSchema> | Promise<MessageInitShape<typeof TestConfigResponseSchema>>;
  resolveOptions?(req: ResolveOptionsRequest): MessageInitShape<typeof OptionSchema>[] | Promise<MessageInitShape<typeof OptionSchema>[]>;
  migrate?(from: number, config: Json): { config: Json; notes?: string[] } | Promise<{ config: Json; notes?: string[] }>;
  reconcile?(desired: Json | undefined): string[] | Promise<string[]>;
  /** Polled by the host's health checks once configured; throw when unhealthy. */
  health?(): void | Promise<void>;
  /** Runs on a stop, after the running calls ended or graceMs is over. It has one second. */
  close?(): void | Promise<void>;
  /** How long a stop waits for running calls before it cancels them. Default 3000; keep it below the host's component.stop.timeout. */
  graceMs?: number;
  /** Your kind's services: service(EgressService, { ensure(req) { … } }). */
  services?: ServiceRegistration[];
}

/** A Connect error: code is a Connect/gRPC code name. */
export class ConnectError extends Error {
  readonly code: Code;
  constructor(code: Code, message: string) {
    super(message);
    this.code = code;
  }
}

export type Code =
  | "canceled" | "unknown" | "invalid_argument" | "deadline_exceeded" | "not_found" | "already_exists"
  | "permission_denied" | "resource_exhausted" | "failed_precondition" | "aborted" | "out_of_range"
  | "unimplemented" | "internal" | "unavailable" | "data_loss" | "unauthenticated";

const httpStatus: Record<Code, number> = {
  canceled: 499, unknown: 500, invalid_argument: 400, deadline_exceeded: 504, not_found: 404, already_exists: 409,
  permission_denied: 403, resource_exhausted: 429, failed_precondition: 400, aborted: 409, out_of_range: 400,
  unimplemented: 501, internal: 500, unavailable: 503, data_loss: 500, unauthenticated: 401,
};

// ---- services ----

type Handler = {
  kind: "unary" | "server_streaming";
  input: DescMessage;
  output: DescMessage;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  fn: (req: any, ctx: CallContext) => any;
};

export interface ServiceRegistration {
  typeName: string;
  handlers: Map<string, Handler>; // method name → handler
}

type Impl<M extends GenServiceMethods> = {
  [K in keyof M]?: M[K]["methodKind"] extends "unary"
    ? (req: MessageShape<M[K]["input"]>, ctx: CallContext) => MessageInitShape<M[K]["output"]> | Promise<MessageInitShape<M[K]["output"]>>
    : M[K]["methodKind"] extends "server_streaming"
      ? (req: MessageShape<M[K]["input"]>, ctx: CallContext) => AsyncIterable<MessageInitShape<M[K]["output"]>>
      : never;
};

/** Implements methods of a generated service; the ones left out answer Unimplemented. */
export function service<M extends GenServiceMethods>(desc: GenService<M>, impl: Impl<M>): ServiceRegistration {
  const handlers = new Map<string, Handler>();
  for (const m of (desc as unknown as DescService).methods as DescMethod[]) {
    const fn = (impl as Record<string, Handler["fn"] | undefined>)[m.localName];
    if (!fn) continue;
    if (m.methodKind !== "unary" && m.methodKind !== "server_streaming") {
      throw new Error(`${desc.typeName}.${m.name}: ${m.methodKind} methods need the Go SDK (this runtime serves unary and server-streaming calls)`);
    }
    handlers.set(m.name, { kind: m.methodKind, input: m.input, output: m.output, fn: fn.bind(impl) });
  }
  return { typeName: desc.typeName, handlers };
}

// ---- logs ----

const levels = { debug: 0, info: 1, warn: 2, error: 3 } as const;

function newLogger(level: string): Logger {
  const min = levels[level as keyof typeof levels] ?? 1;
  const write = (lvl: keyof typeof levels) => (msg: string, attrs?: Record<string, unknown>) => {
    if (levels[lvl] < min) return;
    process.stderr.write(JSON.stringify({ time: new Date().toISOString(), level: lvl.toUpperCase(), msg, ...attrs }) + "\n");
  };
  return { debug: write("debug"), info: write("info"), warn: write("warn"), error: write("error") };
}

// ---- schema checks: the keywords and messages of sdk/BEHAVIOUR.md, the same as sdk/go/schema's ----

const isObject = (v: unknown): v is Record<string, Json> => typeof v === "object" && v !== null && !Array.isArray(v);
const jsonType = (v: unknown): string => (v === null ? "null" : Array.isArray(v) ? "array" : typeof v);
const display = (v: Json): string => (typeof v === "string" ? `'${v}'` : JSON.stringify(v));
const canonical = (v: unknown): string => JSON.stringify(v, (_, x) => (isObject(x) ? Object.fromEntries(Object.entries(x).sort(([a], [b]) => (a < b ? -1 : 1))) : x));
const sameJson = (a: unknown, b: unknown): boolean => canonical(a) === canonical(b);
const pointer = (path: string, key: string): string => `${path}/${key.replaceAll("~", "~0").replaceAll("/", "~1")}`;

/** Checks config against a schema; errors are addressed by JSON pointer. */
export function checkSchema(schema: Record<string, Json> | undefined, config: unknown, path = ""): FieldError[] {
  const root = schema ?? { type: "object" };
  return check(root, root, config, path);
}

function check(root: Record<string, Json>, s: Record<string, Json>, v: unknown, path: string): FieldError[] {
  const errs: FieldError[] = [];
  const err = (code: string, message: string) => errs.push(create(FieldErrorSchema, { path, message, code }));
  if (typeof s.$ref === "string") {
    const target = isObject(root.$defs) ? root.$defs[s.$ref.replace("#/$defs/", "")] : undefined;
    if (isObject(target)) errs.push(...check(root, target, v, path));
  }
  const got = jsonType(v);
  if (s.type !== undefined) {
    const want = (Array.isArray(s.type) ? s.type : [s.type]) as string[];
    if (!want.some((w) => w === got || (w === "integer" && Number.isInteger(v)))) {
      err("type", `got ${got}, want ${want.join(" or ")}`);
      return errs; // nothing below fits a value of another type
    }
  }
  if ("const" in s && !sameJson(s.const, v)) err("const", `value must be ${display(s.const)}`);
  if (Array.isArray(s.enum) && !s.enum.some((e) => sameJson(e, v))) err("enum", s.enum.length === 1 ? `value must be ${display(s.enum[0])}` : `value must be one of ${s.enum.map(display).join(", ")}`);
  const limit = (code: string, got: number, bad: (want: number) => boolean) => {
    const want = s[code];
    if (typeof want === "number" && bad(want)) err(code, `${code}: got ${got}, want ${want}`);
  };
  if (typeof v === "number") {
    limit("minimum", v, (w) => v < w);
    limit("maximum", v, (w) => v > w);
    limit("exclusiveMinimum", v, (w) => v <= w);
    limit("exclusiveMaximum", v, (w) => v >= w);
  } else if (typeof v === "string") {
    const n = [...v].length; // characters, not UTF-16 units
    limit("minLength", n, (w) => n < w);
    limit("maxLength", n, (w) => n > w);
  } else if (Array.isArray(v)) {
    limit("minItems", v.length, (w) => v.length < w);
    limit("maxItems", v.length, (w) => v.length > w);
    if (isObject(s.items)) for (const [i, x] of v.entries()) errs.push(...check(root, s.items, x, `${path}/${i}`));
  } else if (isObject(v)) {
    const missing = (Array.isArray(s.required) ? s.required : []).filter((r) => !Object.hasOwn(v, String(r))).map(display);
    if (missing.length) err("required", `missing ${missing.length === 1 ? "property" : "properties"} ${missing.join(", ")}`);
    const props = isObject(s.properties) ? s.properties : {};
    const extra = Object.keys(v).filter((k) => !Object.hasOwn(props, k));
    if (s.additionalProperties === false && extra.length) err("additionalProperties", `additional properties ${extra.map(display).join(", ")} not allowed`);
    for (const [k, x] of Object.entries(v)) {
      const sub = Object.hasOwn(props, k) ? props[k] : s.additionalProperties;
      if (isObject(sub)) errs.push(...check(root, sub, x, pointer(path, k)));
    }
  }
  return errs;
}

// ---- the Connect protocol (unary and server streaming, binary Protobuf) ----

type Raw = (body: Uint8Array, ctx: CallContext) => Promise<Uint8Array>;

function readBody(req: Http2ServerRequest): Promise<Uint8Array> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => resolve(Buffer.concat(chunks)));
    req.on("error", reject).on("close", () => reject(new ConnectError("canceled", "the caller went away")));
  });
}

function toConnectError(e: unknown): ConnectError {
  if (e instanceof ConnectError) return e;
  return new ConnectError("unknown", e instanceof Error ? e.message : String(e));
}

function sendError(res: Http2ServerResponse, e: unknown) {
  const ce = toConnectError(e);
  res.writeHead(httpStatus[ce.code], { "content-type": "application/json" });
  res.end(JSON.stringify({ code: ce.code, message: ce.message }));
}

function envelope(flags: number, data: Uint8Array): Buffer {
  const head = Buffer.alloc(5);
  head.writeUInt8(flags, 0);
  head.writeUInt32BE(data.length, 1);
  return Buffer.concat([head, Buffer.from(data)]);
}

// ---- the runtime ----

/** Runs a component in process mode. Call it once from your entry point. */
export function serve<C = Record<string, Json>>(factory: (env: Env) => Plugin<C> | Promise<Plugin<C>>): void {
  main(factory as (env: Env) => Plugin | Promise<Plugin>).catch((e) => {
    newLogger("error").error("start failed", { err: String(e instanceof Error ? e.message : e) });
    process.exit(1);
  });
}

async function main(factory: (env: Env) => Plugin | Promise<Plugin>) {
  const e = process.env;
  if (e.KILD_COMPONENT_MAGIC !== MAGIC) {
    process.stderr.write(`This is a Kild component. It is started by kild, not by hand.\nTo test it, run:  kild conformance ${[process.execPath, ...process.argv.slice(1)].join(" ")}\n`);
    process.exit(1);
  }
  const speaks = (e.KILD_COMPONENT_PROTOCOL ?? "").split(",").map((s) => Number(s.trim()));
  if (e.KILD_COMPONENT_PROTOCOL && !speaks.includes(PROTOCOL_VERSION)) {
    process.stderr.write(`kild host speaks protocol "${e.KILD_COMPONENT_PROTOCOL}"; this component speaks ${PROTOCOL_VERSION}. Update one of them.\n`);
    process.exit(1);
  }
  const token = e.KILD_COMPONENT_TOKEN ?? "";
  if (!token) throw new Error("KILD_COMPONENT_TOKEN is empty: the host gives every component a token, and this one does not serve without it. Start it through kild, or test it with `kild conformance`");
  for (const out of [process.stdout, process.stderr]) out.on("error", () => {}); // the host died: what is printed goes nowhere, and close still runs
  const log = newLogger(e.KILD_COMPONENT_LOG_LEVEL ?? "info");
  const env: Env = { instanceId: e.KILD_COMPONENT_INSTANCE ?? "", stateDir: e.KILD_COMPONENT_STATE_DIR ?? "", log };
  const plugin = await factory(env);
  const info = plugin.info;
  let configured = false;
  let configuring = Promise.resolve();

  const enc = new TextEncoder();
  const dec = new TextDecoder();
  const parse = (b: Uint8Array): Json | undefined => {
    const text = dec.decode(b).trim();
    return text ? (JSON.parse(text) as Json) : undefined;
  };
  const validate = async (cfg: Uint8Array, binding: boolean): Promise<Diagnostics> => {
    let value: Json;
    try {
      const sent = parse(cfg);
      value = sent === undefined ? {} : sent; // null is a value of the wrong type
    } catch (err) {
      return create(DiagnosticsSchema, { errors: [{ path: "", message: `config is not valid JSON: ${err instanceof Error ? err.message : String(err)}`, code: "json" }] });
    }
    const errors = checkSchema(binding ? info.bindingSchema : info.instanceSchema, value);
    if (errors.length === 0 && plugin.validate) errors.push(...(await plugin.validate(value as never, binding)).map((x) => create(FieldErrorSchema, x)));
    return create(DiagnosticsSchema, { errors });
  };

  // kild.component.v1, kept as raw handlers keyed by path.
  const routes = new Map<string, { kind: "unary" | "server_streaming"; run: Raw | ((b: Uint8Array, ctx: CallContext) => AsyncIterable<Uint8Array>) }>();
  const unary = <I extends DescMessage, O extends DescMessage>(path: string, input: I, output: O, f: (req: MessageShape<I>, ctx: CallContext) => Promise<MessageInitShape<O>>) =>
    routes.set(path, { kind: "unary", run: async (b, ctx) => toBinary(output, create(output, await f(fromBinary(input, b), ctx))) });
  const cs = "/kild.component.v1.ComponentService/";
  unary(cs + "GetInfo", GetInfoRequestSchema, GetInfoResponseSchema, async () => ({
    id: info.id, kind: info.kind, role: info.role ?? "", version: info.version, displayName: info.displayName ?? "", description: info.description ?? "",
    icon: info.icon ?? "", docsUrl: info.docsUrl ?? "", provides: info.provides ?? [], stability: info.stability ?? "",
    contracts: [create(ContractVersionSchema, { name: "component", versions: [COMPONENT_CONTRACT] }),
      ...Object.entries(info.contracts).map(([name, versions]) => create(ContractVersionSchema, { name, versions }))],
    instanceSchema: enc.encode(JSON.stringify(info.instanceSchema ?? { type: "object" })),
    bindingSchema: info.bindingSchema ? enc.encode(JSON.stringify(info.bindingSchema)) : new Uint8Array(),
    configVersion: info.configVersion ?? 1,
    configReload: info.liveReload ? ConfigReload.LIVE : ConfigReload.RESTART,
  }));
  unary(cs + "ValidateConfig", ValidateConfigRequestSchema, ValidateConfigResponseSchema, async (r) => ({ diagnostics: await validate(r.config, r.binding) }));
  unary(cs + "Configure", ConfigureRequestSchema, ConfigureResponseSchema, (r) => {
    const run = configuring.then(async () => {
      if (r.configVersion && r.configVersion !== (info.configVersion ?? 1)) {
        throw new ConnectError("failed_precondition", `config version ${r.configVersion}, want ${info.configVersion ?? 1}: migrate first`);
      }
      const d = await validate(r.config, false);
      if (d.errors.length) throw new ConnectError("invalid_argument", d.errors.map((x) => `${x.path} ${x.message}`.trim()).join("; "));
      try {
        await plugin.configure((parse(r.config) ?? {}) as never);
      } catch (err) {
        throw new ConnectError("failed_precondition", err instanceof Error ? err.message : String(err));
      }
      configured = true;
      return {};
    });
    configuring = run.then(() => undefined, () => undefined); // one Configure at a time
    return run;
  });
  unary(cs + "TestConfig", TestConfigRequestSchema, TestConfigResponseSchema, async (r) => {
    const t0 = Date.now();
    const d = await validate(r.config, false);
    const step = { name: "Config is valid", ok: d.errors.length === 0, message: d.errors.map((x) => `${x.path} ${x.message}`.trim()).join("; "), durationMs: BigInt(Date.now() - t0) };
    if (!step.ok || !plugin.test) return { ok: step.ok, message: step.ok ? "Config is valid" : step.message, steps: [step] };
    const res = await plugin.test((parse(r.config) ?? {}) as never);
    return { ok: res.ok ?? true, message: res.message ?? "", steps: [step, ...(res.steps ?? [])] };
  });
  unary(cs + "ResolveOptions", ResolveOptionsRequestSchema, ResolveOptionsResponseSchema, async (r) => {
    if (!plugin.resolveOptions) throw new ConnectError("unimplemented", "this component has no dynamic options");
    return { options: await plugin.resolveOptions(r) };
  });
  unary(cs + "MigrateConfig", MigrateConfigRequestSchema, MigrateConfigResponseSchema, async (r) => {
    const cur = info.configVersion ?? 1;
    if (r.fromVersion === cur) return { config: r.config, configVersion: cur };
    if (r.fromVersion > cur) throw new ConnectError("failed_precondition", `config version ${r.fromVersion} is newer than this component (${cur})`);
    if (!plugin.migrate) throw new ConnectError("unimplemented", `cannot migrate config from version ${r.fromVersion}`);
    const out = await plugin.migrate(r.fromVersion, parse(r.config) ?? {});
    return { config: enc.encode(JSON.stringify(out.config)), configVersion: cur, notes: out.notes ?? [] };
  });
  unary(cs + "Reconcile", ReconcileRequestSchema, ReconcileResponseSchema, async (r) => ({
    actions: plugin.reconcile ? await plugin.reconcile(parse(r.desired)) : [],
  }));
  // grpc.health.v1.Health/Check, hand-encoded: HealthCheckResponse{status = 1 (SERVING) | 2 (NOT_SERVING)}.
  routes.set("/grpc.health.v1.Health/Check", {
    kind: "unary",
    run: async () => {
      let ok = configured;
      if (ok && plugin.health) {
        try {
          await plugin.health();
        } catch (err) {
          log.warn("unhealthy", { err: String(err) });
          ok = false;
        }
      }
      return Uint8Array.of(0x08, ok ? 1 : 2);
    },
  });
  for (const svc of plugin.services ?? []) {
    for (const [name, h] of svc.handlers) {
      const path = `/${svc.typeName}/${name}`;
      if (h.kind === "unary") {
        routes.set(path, { kind: "unary", run: async (b, ctx) => toBinary(h.output, create(h.output, await h.fn(fromBinary(h.input, b), ctx))) });
      } else {
        routes.set(path, {
          kind: "server_streaming",
          run: async function* (b, ctx) {
            for await (const m of h.fn(fromBinary(h.input, b), ctx) as AsyncIterable<MessageInitShape<DescMessage>>) yield toBinary(h.output, create(h.output, m));
          },
        });
      }
    }
  }

  const want = Buffer.from(`Bearer ${token}`);
  const authorized = (h: string | undefined) => {
    const got = Buffer.from(h ?? "");
    return got.length === want.length && timingSafeEqual(got, want);
  };
  const running = new Map<AbortController, Promise<void>>(); // the calls a stop waits for
  // An exception that is not a ConnectError is a bug in the component: its log says where.
  const failed = (path: string, err: unknown) => {
    if (!(err instanceof ConnectError)) log.error("handler failed", { method: path, err: err instanceof Error ? (err.stack ?? err.message) : String(err) });
    return toConnectError(err);
  };
  const sessions = new Set<ServerHttp2Session>();
  const server = createH2Server((req, res) => {
    const ac = new AbortController();
    req.on("close", () => ac.abort());
    const sent = new Promise<void>((r) => res.once("close", r)); // or the caller went away: res.end() alone has not written the answer yet
    running.set(ac, handle(req, res, ac, sent).then(() => sent).finally(() => running.delete(ac)));
  });
  server.on("session", (s) => {
    sessions.add(s);
    s.once("close", () => sessions.delete(s));
  });
  const handle = async (req: Http2ServerRequest, res: Http2ServerResponse, ac: AbortController, sent: Promise<void>) => {
    if (!authorized(req.headers.authorization)) {
      res.writeHead(401, { "content-type": "text/plain" });
      res.end("missing or wrong component token");
      return;
    }
    const route = routes.get(req.url.split("?")[0]);
    if (req.method !== "POST" || !route) {
      sendError(res, new ConnectError("unimplemented", `${req.url} is not implemented by ${info.id}`));
      return;
    }
    const ctx: CallContext = { signal: ac.signal, headers: req.headers };
    try {
      const body = await readBody(req);
      if (route.kind === "unary") {
        const out = await (route.run as Raw)(body, ctx);
        res.writeHead(200, { "content-type": "application/proto" });
        res.end(Buffer.from(out));
        return;
      }
      // Server streaming: the request is one enveloped message; answers are envelopes, then the end-of-stream frame.
      const msg = body.length >= 5 ? body.subarray(5, 5 + Buffer.from(body).readUInt32BE(1)) : new Uint8Array();
      res.writeHead(200, { "content-type": "application/connect+proto" });
      try {
        for await (const m of (route.run as (b: Uint8Array, c: CallContext) => AsyncIterable<Uint8Array>)(msg, ctx)) {
          if (ac.signal.aborted) break;
          if (!res.write(envelope(0, m))) await Promise.race([new Promise((r) => res.once("drain", r)), sent]); // a slow reader fills no memory
        }
        res.end(envelope(2, enc.encode("{}")));
      } catch (err) {
        const ce = failed(req.url, err);
        res.end(envelope(2, enc.encode(JSON.stringify({ error: { code: ce.code, message: ce.message } }))));
      }
    } catch (err) {
      const ce = failed(req.url, err);
      if (!res.headersSent) sendError(res, ce);
      else res.end();
    }
  };

  // Listen: a unix socket where the platform has them for node (not Windows: node uses named pipes there), else loopback TCP.
  const transport = e.KILD_COMPONENT_TRANSPORT || "auto";
  const listen = (...where: [string] | [number, string]) =>
    new Promise<void>((resolve, reject) => {
      server.once("error", reject);
      server.listen(...(where as [number, string]), () => {
        server.off("error", reject);
        resolve();
      });
    });
  let handshake = "";
  if (transport !== "tcp" && process.platform !== "win32") {
    const sock = e.KILD_COMPONENT_SOCKET || join(tmpdir(), `kild-c-${process.pid}.sock`);
    const max = process.platform === "darwin" ? 103 : 107; // libuv cuts a longer path short without an error
    try {
      if (Buffer.byteLength(sock) > max) throw new Error(`the path is ${Buffer.byteLength(sock)} bytes long; this system allows ${max}`);
      rmSync(sock, { force: true }); // a stale socket from a crashed run
      await listen(sock);
      handshake = `kild|${PROTOCOL_VERSION}|unix|${sock}`;
      process.on("exit", () => rmSync(sock, { force: true }));
    } catch (err) {
      const why = err instanceof Error ? err.message : String(err);
      if (transport === "unix") throw new Error(`cannot listen on the unix socket ${sock}: ${why}. Set component.socket.dir to a short folder this user can write to, or component.transport to auto or tcp`);
      log.warn("no unix socket; using loopback TCP", { socket: sock, err: why });
    }
  }
  if (!handshake) {
    if (transport === "unix") throw new Error("unix sockets are not available to node on this platform: set component.transport to auto or tcp");
    await listen(0, "127.0.0.1");
    const addr = server.address();
    handshake = `kild|${PROTOCOL_VERSION}|tcp|127.0.0.1:${typeof addr === "object" && addr ? addr.port : 0}`;
  }
  process.stdout.write(handshake + "\n");

  // stdin EOF (or SIGINT/SIGTERM) asks for a graceful stop.
  let stopping = false;
  const stop = async () => {
    if (stopping) return;
    stopping = true;
    const within = (ms: number, p: unknown) => Promise.race([p, new Promise((r) => setTimeout(r, ms))]);
    const closed = new Promise<void>((r) => server.close(() => r()));
    await within(plugin.graceMs ?? 3000, Promise.allSettled(running.values()));
    for (const ac of running.keys()) ac.abort();
    for (const s of sessions) s.close();
    await within(250, closed); // the last answers leave
    try {
      await within(1000, plugin.close?.());
    } catch (err) {
      log.error("close failed", { err: String(err) });
    }
    process.exit(0);
  };
  process.stdin.on("end", stop).on("close", stop).resume();
  process.on("SIGINT", stop).on("SIGTERM", stop);
}
