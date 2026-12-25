// The egress REST seam (core/api/ops_egress.go, D89): a project's outbound
// policy (open or allow-list), the egress path it leaves through, the "which
// address do we leave from" check and bytes out per service. Exposures
// (n/cf, n/ts) are listed here too (core/api/ops_ingress.go, D88).
// Mock (?mock=1): src/mock/egress.ts, loaded on first use.
// shortcut: hand-written while gen/openapi lags the server; swap for sdk.gen calls after `bun run gen:api`.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";

export type EgressMode = "open" | "allowlist";
export type UsageWindow = "1h" | "24h" | "7d" | "30d" | "90d";

export interface EgressInstance {
  id: string;
  name: string;
  component: string;
  enabled: boolean;
  kinds?: string[];
  stableIp: boolean;
  exitNode: boolean;
  privateDest: boolean;
  /** This project's path is up; absent when the project doesn't use it. */
  ready?: boolean;
  publicAddress?: string;
  message?: string;
  unreachable?: string;
}

export interface EgressView {
  projectId: string;
  mode: EgressMode;
  allow: string[] | null;
  instance: string;
  /** Per key (mode, allow, instance): default, file, env or override. */
  sources: Record<string, string>;
  instances: EgressInstance[] | null;
  checkUrl: string;
  /** A change is on its way to the running services. Absent: an older server, where they get it with their next restart. */
  applying?: boolean;
  pending?: EgressPending[];
}

/** A node whose services of this project still run under an older policy. */
export interface EgressPending {
  node: string;
  name: string;
  services: string[];
  why: string;
}

export interface EgressUpdate {
  mode?: EgressMode;
  allow?: string[];
  instance?: string;
  reset?: ("mode" | "allow" | "instance")[];
}

export interface CheckResult {
  network: string;
  observed?: string;
  expected?: string;
  match: boolean;
  status: number;
  error?: string;
  url: string;
  tookMs: number;
}

export interface Usage {
  since: string;
  txBytes: number;
  rxBytes: number;
  services: { environmentId: string; resourceId: string; txBytes: number; rxBytes: number }[] | null;
  hours: { hour: string; txBytes: number; rxBytes: number }[] | null;
}

export interface SetupView {
  script: string;
  help: string;
  paths: { projectId: string; pathId: string; ready: boolean; publicAddress?: string; message?: string }[] | null;
}

export interface ExposureRoute {
  routeId: string;
  resourceId?: string;
  state: "pending" | "ready" | "error" | "unknown";
  publicUrls: string[] | null;
  message?: string;
  /** Kild's own dashboard served through this exposure (D138). */
  kild?: boolean;
}

export interface Exposure {
  id: string;
  name: string;
  component: string;
  enabled: boolean;
  isDefault: boolean;
  hostSuffixes: string[] | null;
  routes: ExposureRoute[] | null;
  unreachable?: string;
  /** n/cf: the wildcard generated names go under (*.apps.example.com). */
  wildcard?: string;
  /** n/cf in DNS-free mode (D137): it publishes only names one label under its wildcard. */
  dnsFree?: boolean;
}

export interface EgressApi {
  get(projectId: string): Promise<EgressView>;
  update(projectId: string, u: EgressUpdate): Promise<EgressView>;
  check(projectId: string, environmentId: string): Promise<CheckResult>;
  usage(projectId: string, window: UsageWindow, environmentId?: string): Promise<Usage>;
  setup(instanceId: string): Promise<SetupView>;
  exposures(): Promise<Exposure[]>;
}

// ---- live ----

const unreachable = () =>
  new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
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

const live: EgressApi = {
  get: (pid) => call("GET", `/v1/projects/${enc(pid)}/egress`),
  update: (pid, u) => call("PUT", `/v1/projects/${enc(pid)}/egress`, u),
  check: (pid, environmentId) => call("POST", `/v1/projects/${enc(pid)}/egress/check`, { environmentId }),
  usage: (pid, w, env) => call("GET", `/v1/projects/${enc(pid)}/egress/usage?window=${w}${env ? `&environmentId=${enc(env)}` : ""}`),
  setup: (id) => call("GET", `/v1/egress/instances/${enc(id)}/setup`),
  exposures: async () => (await call<{ items: Exposure[] | null }>("GET", "/v1/ingress/exposures")).items ?? [],
};

// ---- pick the backend ----

let override: EgressApi | null = null;
let mock: Promise<EgressApi> | null = null;
const backend = (): Promise<EgressApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/egress").then((m) => m.mockEgress())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setEgressApi(a: EgressApi | null) {
  override = a;
}

export const egressApi = new Proxy({} as EgressApi, {
  get: (_, k: keyof EgressApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as EgressApi;
