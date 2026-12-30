// The template REST seam (core/api/ops_templates.go). Live: plain fetch with
// the session cookie, an Idempotency-Key on every POST, problems mapped to the
// app's ApiError so the picker shows the server's what/why/fix. Mock
// (?mock=1): src/mock/templates.ts, loaded on first use so the live bundle
// never carries it.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import type { ID } from "@/api/types";
import { bootMode } from "@/app/boot";
import type {
  ConnectInput,
  ConnectResult,
  DeployTemplateInput,
  ImportEnvInput,
  ImportEnvResult,
  StagedTemplate,
  TemplateOptions,
  TemplateOptionsInput,
  TemplatePlan,
  TemplateQuery,
  TemplateView,
} from "./types";
import type { ExportInput, ExportResult, HubEntry, PrivateTemplate, SavePrivateInput, TemplateWorkspace } from "./hub/types";

export interface TemplatesApi {
  list(q?: TemplateQuery): Promise<TemplateView[]>;
  get(id: string): Promise<TemplateView>;
  render(envId: ID, input: DeployTemplateInput, signal?: AbortSignal): Promise<TemplatePlan>;
  deploy(envId: ID, input: DeployTemplateInput): Promise<StagedTemplate>;
  importEnv(envId: ID, input: ImportEnvInput): Promise<ImportEnvResult>;
  connect(envId: ID, input: ConnectInput): Promise<ConnectResult>;
  /** The options of an input that fetches them (x-kild.inputs[].source). */
  options(input: TemplateOptionsInput, signal?: AbortSignal): Promise<TemplateOptions>;
}

// ---- live ----

async function call<T>(path: string, init: { method?: string; json?: unknown; signal?: AbortSignal } = {}): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (init.json !== undefined) headers["Content-Type"] = "application/json";
  if (init.method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(path, { method: init.method ?? "GET", credentials: "include", headers, signal: init.signal, body: init.json !== undefined ? JSON.stringify(init.json) : undefined });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") throw err;
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  const text = await res.text();
  let body: unknown = text;
  try {
    body = text ? JSON.parse(text) : undefined;
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  if (!res.ok) throw toApiError(body, res);
  return body as T;
}

const enc = encodeURIComponent;
const qs = (q: TemplateQuery = {}) => {
  const p = new URLSearchParams();
  if (q.category) p.set("category", q.category);
  if (q.q) p.set("q", q.q);
  if (q.quickAdd) p.set("quickAdd", "true");
  return p.size ? `?${p}` : "";
};

const live: TemplatesApi = {
  list: async (q) => (await call<TemplateView[] | null>(`/v1/templates${qs(q)}`)) ?? [],
  get: (id) => call(`/v1/templates/${enc(id)}`),
  render: async (envId, input, signal) => {
    const p = await call<TemplatePlan>(`/v1/environments/${enc(envId)}/templates/render`, { method: "POST", json: input, signal });
    return { ...p, resources: p.resources ?? [], notes: p.notes ?? [] };
  },
  deploy: (envId, input) => call(`/v1/environments/${enc(envId)}/templates/deploy`, { method: "POST", json: input }),
  importEnv: (envId, input) => call(`/v1/environments/${enc(envId)}/variables/import`, { method: "POST", json: input }),
  connect: (envId, input) => call(`/v1/environments/${enc(envId)}/connect`, { method: "POST", json: input }),
  options: async (input, signal) => {
    const o = await call<TemplateOptions>("/v1/templates/options", { method: "POST", json: input, signal });
    return { ...o, options: o.options ?? [] };
  },
};

// ---- pick the backend ----

let override: TemplatesApi | null = null;
let mock: Promise<TemplatesApi> | null = null;
const backend = (): Promise<TemplatesApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/templates").then((m) => m.mockTemplates())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setTemplatesApi(a: TemplatesApi | null) {
  override = a;
}

/** The template API: every method waits for the backend (live or mock) and calls it. */
export const templatesApi = new Proxy({} as TemplatesApi, {
  get: (_, k: keyof TemplatesApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as TemplatesApi;

// ---- the hub and Save as template (ops_templates_hub.go, ops_templates_export.go) ----

export interface TemplateHubApi {
  /** Every card: bundled first, then the templates of the workspaces you belong to (only `workspace`'s when given). */
  hub(workspace?: ID): Promise<HubEntry[]>;
  /** The workspaces you belong to, and whether you may save there. 404 feature_off. */
  workspaces(): Promise<TemplateWorkspace[]>;
  privateList(workspace: ID): Promise<{ templates: PrivateTemplate[]; max: number }>;
  privateGet(workspace: ID, id: string): Promise<PrivateTemplate>;
  /** 422 template_too_big or template_invalid, 409 limit_reached or template_exists. */
  privateSave(workspace: ID, input: SavePrivateInput): Promise<PrivateTemplate>;
  privateDelete(workspace: ID, id: string): Promise<void>;
  /** Reads the environment's applied revision. 422 empty_selection or export_failed, 404 feature_off. */
  exportEnv(envId: ID, input: ExportInput, signal?: AbortSignal): Promise<ExportResult>;
}

const ws = (w: ID) => `/v1/workspaces/${enc(w)}/templates`;
const liveHub: TemplateHubApi = {
  hub: async (w) => (await call<HubEntry[] | null>(`/v1/templates/hub${w ? `?workspace=${enc(w)}` : ""}`)) ?? [],
  workspaces: async () => (await call<{ workspaces: TemplateWorkspace[] }>("/v1/templates/workspaces")).workspaces,
  privateList: async (w) => {
    const r = await call<{ templates: PrivateTemplate[] | null; max: number }>(ws(w));
    return { ...r, templates: r.templates ?? [] };
  },
  privateGet: (w, id) => call(`${ws(w)}/${enc(id)}`),
  privateSave: (w, input) => call(ws(w), { method: "POST", json: input }),
  privateDelete: async (w, id) => void (await call(`${ws(w)}/${enc(id)}`, { method: "DELETE" })),
  exportEnv: async (envId, input, signal) => {
    const r = await call<ExportResult>(`/v1/environments/${enc(envId)}/template/export`, { method: "POST", json: input, signal });
    return { ...r, keys: r.keys ?? {}, warnings: r.warnings ?? [], omitted: r.omitted ?? [], secrets: r.secrets ?? [] };
  },
};

let hubOverride: TemplateHubApi | null = null;
let hubMock: Promise<TemplateHubApi> | null = null;
const hubBackend = (): Promise<TemplateHubApi> =>
  hubOverride ? Promise.resolve(hubOverride) : bootMode() === "mock" ? (hubMock ??= import("@/mock/templates-hub").then((m) => m.mockTemplateHub())) : Promise.resolve(liveHub);

/** Tests: replace the hub backend. */
export function setTemplateHubApi(a: TemplateHubApi | null) {
  hubOverride = a;
}

/** The hub and export API, live or mock like templatesApi. */
export const templateHubApi = new Proxy({} as TemplateHubApi, {
  get: (_, k: keyof TemplateHubApi) =>
    (...args: unknown[]) =>
      hubBackend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as TemplateHubApi;
