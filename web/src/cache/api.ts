// The build cache REST seam (core/api/ops_cache.go): build cache usage and
// pruning, tool caches (ops_toolcache.go), the registry's pull-through
// cache, and image auto-updates.
// Live: fetch with the session cookie, an Idempotency-Key on every POST,
// problems mapped to ApiError so screens show the server's what/why/fix.
// Mock (?mock=1): src/mock/cache.ts, loaded on first use.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import type { CacheFreed, CacheUsage, ImagesPruned, MirrorCheck, MirrorFreed, MirrorHost, MirrorsView, NodeImages, ToolCachesView, ToolCacheToken, ToolId, UpdateState } from "./types";

export interface PruneInput {
  projectId: string;
  serviceId?: string;
  instanceId?: string;
  maxBytes?: number;
  maxAgeMs?: number;
}

export interface ToolTokenInput {
  projectId: string;
  /** Empty: every tool. */
  tools?: ToolId[];
  ttlMs?: number;
  /** Write the shared scope builds read (needs deploy rights). */
  writeShared?: boolean;
  readOnly?: boolean;
}

export interface CacheApi {
  usage(projectId?: string): Promise<CacheUsage>;
  prune(input: PruneInput): Promise<CacheFreed>;
  /** Removes everything; `confirm` is the service's (or project's) name, typed by the user. */
  purge(input: { projectId: string; serviceId?: string; confirm: string }): Promise<CacheFreed>;

  mirrors(items?: boolean): Promise<MirrorsView>;
  pruneMirrors(): Promise<MirrorFreed>;
  purgeMirror(upstream: string, confirm: string): Promise<MirrorFreed>;
  checkMirror(upstream: string): Promise<MirrorCheck>;
  mirrorHosts(): Promise<MirrorHost[]>;

  /** `node`: a node's id (D350); empty: the server's own machine. */
  images(node?: string): Promise<NodeImages>;
  pruneImages(node?: string): Promise<ImagesPruned>;
  /** `namespace`: as listed (a sandbox image's); omitted for the agent's own. */
  removeImage(ref: string, namespace?: string, node?: string): Promise<void>;

  /** Tool caches (Turborepo, Nx, Bazel…) of a project. */
  toolCaches(projectId: string): Promise<ToolCachesView>;
  setToolCache(projectId: string, tool: ToolId, enabled: boolean): Promise<ToolCachesView>;
  /** Removes every entry of the tool; `confirm` is the tool's id, typed by the user. */
  clearToolCache(projectId: string, tool: ToolId, confirm: string, shared?: boolean): Promise<CacheFreed>;
  /** A token with each tool's settings, for use outside Kild (what `kild cache env` prints). */
  toolToken(input: ToolTokenInput): Promise<ToolCacheToken>;

  updates(projectId: string): Promise<UpdateState[]>;
  update(resourceId: string): Promise<UpdateState | null>;
  checkUpdate(resourceId: string): Promise<UpdateState>;
  applyUpdate(resourceId: string): Promise<UpdateState>;
  skipUpdate(resourceId: string, digest?: string): Promise<UpdateState>;
}

// ---- live ----

export async function call(path: string, init: RequestInit & { json?: unknown } = {}): Promise<Response> {
  const { json, ...rest } = init;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (json !== undefined) headers["Content-Type"] = "application/json";
  if (rest.method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", ...rest, headers, body: json !== undefined ? JSON.stringify(json) : undefined });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") throw err;
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  if (res.ok) return res;
  const text = await res.text();
  let problem: unknown = text;
  try {
    problem = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  throw toApiError(problem, res);
}

export const get = async <T>(path: string) => (await (await call(path)).json()) as T;
export const post = async <T>(path: string, json: unknown = {}) => (await (await call(path, { method: "POST", json })).json()) as T;
const enc = encodeURIComponent;

const live: CacheApi = {
  usage: (projectId) => get(`/v1/cache/usage${projectId ? `?projectId=${enc(projectId)}` : ""}`),
  prune: (input) => post("/v1/cache/prune", input),
  purge: (input) => post("/v1/cache/purge", input),

  mirrors: (items) => get(`/v1/cache/mirrors${items ? "?items=true" : ""}`),
  pruneMirrors: () => post("/v1/cache/mirrors/prune"),
  purgeMirror: (upstream, confirm) => post(`/v1/cache/mirrors/${enc(upstream)}/purge`, { confirm }),
  checkMirror: (upstream) => post(`/v1/cache/mirrors/${enc(upstream)}/check`),
  mirrorHosts: async () => (await get<MirrorHost[] | null>("/v1/cache/mirrors/hosts")) ?? [],

  images: (node) => get(`/v1/cache/images${node ? `?node=${enc(node)}` : ""}`),
  pruneImages: (node) => post(`/v1/cache/images/prune${node ? `?node=${enc(node)}` : ""}`),
  removeImage: async (ref, namespace, node) => void (await call(`/v1/cache/images?ref=${enc(ref)}${namespace ? `&namespace=${enc(namespace)}` : ""}${node ? `&node=${enc(node)}` : ""}`, { method: "DELETE" })),

  toolCaches: (projectId) => get(`/v1/projects/${enc(projectId)}/tool-caches`),
  setToolCache: async (projectId, tool, enabled) => (await (await call(`/v1/projects/${enc(projectId)}/tool-caches/${enc(tool)}`, { method: "PUT", json: { enabled } })).json()) as ToolCachesView,
  clearToolCache: async (projectId, tool, confirm, shared) => (await (await call(`/v1/projects/${enc(projectId)}/tool-caches/${enc(tool)}?confirm=${enc(confirm)}${shared ? "&shared=true" : ""}`, { method: "DELETE" })).json()) as CacheFreed,
  toolToken: (input) => post("/v1/cache/token", input),

  updates: async (projectId) => (await get<UpdateState[] | null>(`/v1/image-updates?projectId=${enc(projectId)}`)) ?? [],
  update: (id) => get(`/v1/resources/${enc(id)}/image-update`),
  checkUpdate: (id) => post(`/v1/resources/${enc(id)}/image-update/check`),
  applyUpdate: (id) => post(`/v1/resources/${enc(id)}/image-update/apply`),
  skipUpdate: (id, digest) => post(`/v1/resources/${enc(id)}/image-update/skip`, digest ? { digest } : {}),
};

// ---- pick the backend ----

let mock: Promise<CacheApi> | null = null;
let override: CacheApi | null = null;
const backend = (): Promise<CacheApi> => (override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/cache").then((m) => m.mockCache())) : Promise.resolve(live));

/** Tests: replace the backend. */
export function setCacheApi(a: CacheApi | null) {
  override = a;
}

/** The cache API: every method waits for the backend (live or mock) and calls it. */
export const cache = new Proxy({} as CacheApi, {
  get: (_, k: keyof CacheApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as CacheApi;
