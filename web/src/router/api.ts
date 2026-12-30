// The router REST seam (core/api/ops_router.go, ops_certs.go): rule format,
// Try a request, hit counts, maintenance, project pages and uploaded
// certificates. Rules and a service's own pages are service config
// (config.routerRules, config.errorPages) and are staged through panel/ops.
// Mock (?mock=1): src/mock/router.ts, loaded on first use.
// shortcut: hand-written while gen/openapi lags the server; swap for sdk.gen calls after `bun run gen:api`.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";

export type Field = "path" | "host" | "method" | "query" | "header" | "cookie" | "ip" | "country" | "user_agent";
export type Op = "equals" | "glob" | "prefix" | "suffix" | "contains" | "regex" | "in" | "cidr" | "exists";
export type ActionType = "block" | "redirect" | "respond" | "rewrite" | "headers" | "cache" | "route" | "rate_limit" | "challenge";

/** One condition: a group (all / any) or a test. */
export interface Cond {
  all?: Cond[];
  any?: Cond[];
  field?: Field;
  key?: string;
  op?: Op;
  value?: string;
  values?: string[];
  not?: boolean;
}

export interface HeaderOp {
  where?: "request" | "response";
  op?: "set" | "add" | "remove";
  name: string;
  value?: string;
}

export interface Action {
  type: ActionType;
  status?: number;
  body?: string;
  location?: string;
  path?: string;
  pattern?: string;
  headers?: HeaderOp[];
  cache?: { mode: "set" | "cdn" | "bypass"; ttl?: number };
  service?: string;
  // rate_limit and challenge run in the router's edge gate (D197).
  /** rate_limit: ip, token or header:<Name>. */
  key?: string;
  rate?: number;
  per?: "second" | "minute" | "hour" | "day";
  burst?: number;
  over?: "reject" | "challenge" | "delay";
  /** challenge: auto starts by itself; checkbox shows a box to tick. */
  mode?: "auto" | "checkbox";
  /** challenge: seconds a pass lasts; 0: challenge.clearance. */
  clearance?: number;
  bindAddress?: boolean;
}

/** A router rule (core/router.Rule). */
export interface Rule {
  id: string;
  name?: string;
  disabled?: boolean;
  when?: Cond;
  then: Action;
}

export interface Pages {
  upstreamError?: string;
  deploying?: string;
  waking?: string;
  maintenance?: string;
  /** Nothing serves yet and a deployment is on its way; {{state}} is Waiting, Building or Deploying. */
  building?: string;
  /** Nothing serves, nothing is on its way and the newest deploy failed. */
  failed?: string;
  /** A sandbox's exposed port while the sandbox is paused (503); it answers again once resumed (D126). */
  offline?: string;
  /** Nothing serves, nothing is on its way and the newest deployment crashed (exited while starting, or its restarts gave up). */
  crashed?: string;
  /** The service's deployment is paused: stopped until someone resumes it. */
  paused?: string;
}

export interface RouterFormat {
  fields: Field[];
  ops: Op[];
  actions: ActionType[];
  terminal: ActionType[];
  supported: { fields: Field[] | null; actions: ActionType[] | null };
  placeholders: string[];
  pagePlaceholders: string[];
  limits: { maxRules: number; maxConditions: number; maxValues: number; maxBodyBytes: number; maxPattern: number; maxPageBytes: number; maxBypass: number };
  builtinPages: Pages;
  /** The project's building page settings (router.pages.building, deploying_retry, building_accent). */
  building: { enabled: boolean; enabledFrom: SettingFrom; retryAfter: number; accent: string };
  /** router.tracing.enabled: whether a service without its own choice is traced. */
  tracing: boolean;
}

export interface TryRequest {
  method?: string;
  url: string;
  headers?: Record<string, string>;
  ip?: string;
  country?: string;
}

export interface Step {
  ruleId: string;
  name?: string;
  matched: boolean;
  skipped?: boolean;
  why?: string[];
  effect?: string;
}

export interface TryResult {
  valid: boolean;
  errors?: { path: string; message: string }[];
  result?: {
    outcome: "service" | "block" | "redirect" | "respond" | "rate_limit" | "challenge";
    decidedBy?: string;
    status?: number;
    location?: string;
    body?: string;
    path: string;
    service?: string;
    requestHeaders?: Record<string, string>;
    responseHeaders?: Record<string, string>;
    steps: Step[];
  };
}

export interface Maintenance {
  enabled: boolean;
  startsAt?: string;
  endsAt?: string;
  bypass?: string[];
  retryAfter?: number;
  message?: string;
  /** Team members get through (D66). Absent: router.maintenance.allow_team (teamDefault). */
  allowTeam?: boolean;
}

/** Where an inherited setting is set (config Resolved.source, or the override's scope). */
export type SettingFrom = "default" | "file" | "env" | "instance" | "workspace" | "project" | "environment";

export interface MaintenanceView extends Maintenance {
  active: boolean;
  updatedAt?: string;
  /** Effective: allowTeam, else teamDefault. */
  teamBypass: boolean;
  teamDefault: boolean;
  teamDefaultFrom: SettingFrom;
}

/** A link past the maintenance page for a team member. */
export interface BypassLink {
  url: string;
  /** When the cookie the link sets runs out. */
  expiresAt: string;
}

/** Just the settable fields: the server refuses unknown ones (a view's active, teamBypass…). */
export const toMaintenance = (m: Maintenance): Maintenance => ({
  enabled: m.enabled,
  startsAt: m.startsAt,
  endsAt: m.endsAt,
  bypass: m.bypass,
  retryAfter: m.retryAfter,
  message: m.message,
  allowTeam: m.allowTeam,
});

export interface RuleHits {
  since: string;
  hits: Record<string, number>;
  note?: string;
}

export interface Certificate {
  id: string;
  projectId: string;
  name: string;
  hosts: string[] | null;
  subject: string;
  issuer: string;
  notBefore: string;
  notAfter: string;
  fingerprint: string;
  keyType: string;
  selfSigned: boolean;
  trusted: boolean;
  chainLength: number;
  pending?: boolean;
  csr?: string;
  warnings?: string[] | null;
  inUse?: string[] | null;
  createdAt: string;
  updatedAt: string;
}

export interface CertUpload {
  name?: string;
  certificate: string;
  privateKey?: string;
}

export interface RouterApi {
  format(projectId?: string): Promise<RouterFormat>;
  /** rules undefined: the applied ones. */
  tryRequest(resourceId: string, req: TryRequest, rules?: Rule[]): Promise<TryResult>;
  hits(resourceId: string, hours: number): Promise<RuleHits>;
  maintenance(resourceId: string): Promise<MaintenanceView>;
  setMaintenance(resourceId: string, m: Maintenance, confirm: boolean): Promise<MaintenanceView>;
  /** Mints a team link (audited). path: where to land, default "/". */
  bypassLink(resourceId: string, path?: string): Promise<BypassLink>;
  projectPages(projectId: string): Promise<Pages>;
  setProjectPages(projectId: string, p: Pages): Promise<Pages>;
  certificates(projectId: string): Promise<Certificate[]>;
  uploadCertificate(projectId: string, c: CertUpload): Promise<Certificate>;
  replaceCertificate(id: string, c: CertUpload): Promise<Certificate>;
  createCSR(projectId: string, hosts: string[], keyType: "ecdsa" | "rsa", name?: string): Promise<Certificate>;
  deleteCertificate(id: string): Promise<void>;
}

// ---- live ----

const unreachable = () =>
  new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");

export async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  let res: Response;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  try {
    res = await fetch(path, { method, credentials: "include", headers, body: body === undefined ? undefined : JSON.stringify(body) });
  } catch {
    throw unreachable();
  }
  if (res.ok) return (res.status === 204 ? undefined : await res.json()) as T;
  const text = await res.text();
  let problem: unknown = text;
  try {
    problem = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  throw toApiError(problem, res);
}

const enc = encodeURIComponent;

const live: RouterApi = {
  format: (pid) => call("GET", `/v1/router/format${pid ? `?project=${enc(pid)}` : ""}`),
  tryRequest: (rid, request, rules) => call("POST", `/v1/resources/${enc(rid)}/router/try`, rules ? { request, rules } : { request }),
  hits: (rid, hours) => call("GET", `/v1/resources/${enc(rid)}/router/hits?hours=${hours}`),
  maintenance: (rid) => call("GET", `/v1/resources/${enc(rid)}/maintenance`),
  setMaintenance: (rid, m, confirm) => call("PUT", `/v1/resources/${enc(rid)}/maintenance`, { ...toMaintenance(m), confirm }),
  bypassLink: (rid, path) => call("POST", `/v1/resources/${enc(rid)}/maintenance/bypass-link${path ? `?path=${enc(path)}` : ""}`),
  projectPages: (pid) => call("GET", `/v1/projects/${enc(pid)}/error-pages`),
  setProjectPages: (pid, p) => call("PUT", `/v1/projects/${enc(pid)}/error-pages`, p),
  certificates: async (pid) => (await call<Certificate[] | null>("GET", `/v1/projects/${enc(pid)}/certificates`)) ?? [],
  uploadCertificate: (pid, c) => call("POST", `/v1/projects/${enc(pid)}/certificates`, c),
  replaceCertificate: (id, c) => call("PUT", `/v1/certificates/${enc(id)}`, c),
  createCSR: (pid, hosts, keyType, name) => call("POST", `/v1/projects/${enc(pid)}/certificates/requests`, { hosts, keyType, name }),
  deleteCertificate: (id) => call("DELETE", `/v1/certificates/${enc(id)}?confirm=true`),
};

// ---- pick the backend ----

let override: RouterApi | null = null;
let mock: Promise<RouterApi> | null = null;
const backend = (): Promise<RouterApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/router").then((m) => m.mockRouter())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setRouterApi(a: RouterApi | null) {
  override = a;
}

export const routerApi = new Proxy({} as RouterApi, {
  get: (_, k: keyof RouterApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as RouterApi;
