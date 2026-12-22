// The database REST seam (core/api/ops_db.go). Live: plain fetch with the
// session cookie, an Idempotency-Key on every POST, problems mapped to the
// app's ApiError so screens show the server's title + detail (what, why, fix).
// Mock (?mock=1): the in-browser backend in src/mock/database.ts, loaded on
// first use so the live bundle never carries it.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import type {
  BrowseRequest,
  Classification,
  DatabaseImages,
  DatabaseView,
  DbObject,
  Extension,
  QueryInput,
  QueryOutput,
  ReplaceInput,
  ReplaceOutput,
  Result,
  SetExtensionInput,
  SetExtensionOutput,
  SetPoolingInput,
  SetPoolingOutput,
  SwitchImageInput,
  SwitchImageOutput,
} from "./types";

export interface DatabaseApi {
  database(id: string): Promise<DatabaseView>;
  objects(id: string): Promise<DbObject[]>;
  browse(id: string, req: BrowseRequest): Promise<Result>;
  classify(id: string, query: string, signal?: AbortSignal): Promise<Classification>;
  query(id: string, input: QueryInput): Promise<QueryOutput>;
  extensions(id: string): Promise<Extension[]>;
  setExtension(id: string, name: string, input: SetExtensionInput): Promise<SetExtensionOutput>;
  setPooling(id: string, input: SetPoolingInput): Promise<SetPoolingOutput>;
  images(id: string): Promise<DatabaseImages>;
  switchImage(id: string, input: SwitchImageInput): Promise<SwitchImageOutput>;
  replace(id: string, input: ReplaceInput): Promise<ReplaceOutput>;
}

// ---- live ----

async function call(path: string, init: RequestInit & { json?: unknown } = {}): Promise<Response> {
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

const get = async <T>(path: string, signal?: AbortSignal) => (await (await call(path, { signal })).json()) as T;
const send = async <T>(method: string, path: string, json: unknown, signal?: AbortSignal) => (await (await call(path, { method, json, signal })).json()) as T;
const enc = encodeURIComponent;
/** rst_…: the copy a restore to a moment made (objects and browse only; core/api/ops_pitr.go). */
const base = (id: string) => `/v1/${id.startsWith("rst_") ? "restores" : "resources"}/${enc(id)}/database`;

export function browseQuery(r: BrowseRequest): string {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(r)) if (v !== undefined && v !== "" && v !== 0) p.set(k, String(v));
  return p.size ? `?${p}` : "";
}

const live: DatabaseApi = {
  database: (id) => get(base(id)),
  objects: async (id) => (await get<DbObject[] | null>(`${base(id)}/objects`)) ?? [],
  browse: (id, req) => get(`${base(id)}/browse${browseQuery(req)}`),
  classify: (id, query, signal) => send("POST", `${base(id)}/classify`, { query }, signal),
  query: (id, input) => send("POST", `${base(id)}/query`, input),
  extensions: async (id) => (await get<Extension[] | null>(`${base(id)}/extensions`)) ?? [],
  setExtension: (id, name, input) => send("PUT", `${base(id)}/extensions/${enc(name)}`, input),
  setPooling: (id, input) => send("PUT", `${base(id)}/pooling`, input),
  images: (id) => get(`${base(id)}/images`),
  switchImage: (id, input) => send("POST", `${base(id)}/image`, input),
  replace: (id, input) => send("POST", `${base(id)}/replace`, input),
};

// ---- pick the backend ----

let mock: Promise<DatabaseApi> | null = null;
let override: DatabaseApi | null = null;
const backend = (): Promise<DatabaseApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/database").then((m) => m.mockDatabase())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setDatabaseApi(a: DatabaseApi | null) {
  override = a;
}

/** The database API: every method waits for the backend (live or mock) and calls it. */
export const db = new Proxy({} as DatabaseApi, {
  get: (_, k: keyof DatabaseApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as DatabaseApi;
