// The automatic updates REST seam (core/api/ops_updates.go). Live: fetch with
// the session cookie and an Idempotency-Key on every POST; problems map to
// ApiError so screens show the server's what / why / fix. Mock (?mock=1): the
// P2 image-update mock in @/mock/cache, plus unskip and restore.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import type { UpdateState } from "./types";

export interface UpdatesApi {
  list(projectId: string): Promise<UpdateState[]>;
  get(resourceId: string): Promise<UpdateState | null>;
  check(resourceId: string): Promise<UpdateState>;
  /** `confirm` is required for databases. */
  apply(resourceId: string, confirm?: boolean): Promise<UpdateState>;
  skip(resourceId: string, version?: string): Promise<UpdateState>;
  unskip(resourceId: string, version: string): Promise<UpdateState>;
  /** Dangerous: restores what was saved before the last update. */
  restore(resourceId: string): Promise<UpdateState>;
}

async function call<T>(path: string, json?: unknown): Promise<T> {
  const post = json !== undefined;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (post) {
    headers["Content-Type"] = "application/json";
    headers["Idempotency-Key"] = crypto.randomUUID();
  }
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", method: post ? "POST" : "GET", headers, body: post ? JSON.stringify(json) : undefined });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") throw err;
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  const text = await res.text();
  if (res.ok) return (text ? JSON.parse(text) : null) as T;
  let problem: unknown = text;
  try {
    problem = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  throw toApiError(problem, res);
}

const enc = encodeURIComponent;
const at = (id: string, action = "") => `/v1/resources/${enc(id)}/image-update${action && `/${action}`}`;

const live: UpdatesApi = {
  list: async (projectId) => (await call<UpdateState[] | null>(`/v1/image-updates?projectId=${enc(projectId)}`)) ?? [],
  get: (id) => call(at(id)),
  check: (id) => call(at(id, "check"), {}),
  apply: (id, confirm) => call(at(id, "apply"), confirm ? { confirm } : {}),
  skip: (id, version) => call(at(id, "skip"), version ? { version } : {}),
  unskip: (id, version) => call(at(id, "unskip"), { version }),
  restore: (id) => call(at(id, "restore"), { confirm: true }),
};

async function mockApi(): Promise<UpdatesApi> {
  const m = (await import("@/mock/cache")).mockCache();
  const one = async (id: string) => (await m.update(id)) as UpdateState;
  return {
    list: async (p) => (await m.updates(p)) as UpdateState[],
    get: async (id) => (await m.update(id)) as UpdateState | null,
    check: async (id) => (await m.checkUpdate(id)) as UpdateState,
    apply: async (id) => (await m.applyUpdate(id)) as UpdateState,
    skip: async (id, v) => (await m.skipUpdate(id, v)) as UpdateState,
    unskip: async (id, v) => {
      const u = await one(id);
      return { ...u, skipped: (u.skipped ?? []).filter((s) => s !== v) };
    },
    restore: one,
  };
}

let mock: Promise<UpdatesApi> | null = null;
let override: UpdatesApi | null = null;
const backend = (): Promise<UpdatesApi> => (override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= mockApi()) : Promise.resolve(live));

/** Tests: replace the backend. */
export function setUpdatesApi(a: UpdatesApi | null) {
  override = a;
}

/** The updates API: every method waits for the backend (live or mock) and calls it. */
export const updates = new Proxy({} as UpdatesApi, {
  get: (_, k: keyof UpdatesApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as UpdatesApi;
