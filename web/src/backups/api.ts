// The backup REST seam (core/backup, core/dr). Live: plain fetch with the
// session cookie, an Idempotency-Key on every POST, problems mapped to the
// app's ApiError (http.ts's mapper) so screens show the server's what/why/fix.
// Mock (?mock=1): the in-browser backend in src/mock/backups.ts, loaded on
// first use so the live bundle never carries it.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import type {
  Backup,
  BackupDestination,
  BackupPage,
  BackupPolicy,
  BackupState,
  DestinationInput,
  DestinationTest,
  InstanceExport,
  PolicyInput,
  PolicyRow,
  Restore,
  RestoreInput,
  SystemStore,
} from "./types";

export interface BackupQuery {
  environmentId?: string;
  resourceId?: string;
  state?: BackupState;
  after?: string;
  limit?: number;
}

export interface BackupsApi {
  destinations(): Promise<BackupDestination[]>;
  createDestination(input: DestinationInput): Promise<BackupDestination>;
  updateDestination(id: string, patch: Partial<DestinationInput>): Promise<BackupDestination>;
  /** confirm: the destination's name. */
  deleteDestination(id: string, confirm: string): Promise<void>;
  testDestination(id: string): Promise<DestinationTest>;

  policy(envId: string, resourceId: string): Promise<BackupPolicy>;
  setPolicy(envId: string, resourceId: string, input: PolicyInput, confirmDelete?: boolean): Promise<BackupPolicy>;
  policies(envId: string): Promise<PolicyRow[]>;

  backups(q: BackupQuery): Promise<BackupPage>;
  backup(id: string): Promise<Backup>;
  createBackup(input: { environmentId: string; resourceId: string; note?: string }): Promise<Backup>;
  /** confirm: the backup id's last 6 characters (backup.ShortID); failed backups need none. */
  deleteBackup(id: string, confirm: string): Promise<void>;
  pinBackup(id: string, pinned: boolean): Promise<Backup>;
  verifyBackup(id: string): Promise<Backup>;
  download(id: string): Promise<void>;
  /** Streams the run's log lines ("2006-01-02 15:04:05  text", UTC) until the run ends or `signal` aborts. */
  logs(id: string, onText: (chunk: string) => void, signal: AbortSignal): Promise<void>;

  /** Staged restores into an environment (restore tests land on their backup's restoreTest instead). */
  restores(envId: string): Promise<Restore[]>;
  restore(id: string): Promise<Restore>;
  createRestore(input: RestoreInput): Promise<Restore>;
  swapRestore(id: string, confirm: string): Promise<{ restore: Restore; changesetId: string }>;
  resumeRestore(id: string): Promise<Restore>;
  abortRestore(id: string): Promise<Restore>;

  exports(): Promise<InstanceExport[]>;
  createExport(input: { includeVolumes: boolean; includeConfigSecrets: boolean }): Promise<InstanceExport>;
  deleteExport(id: string): Promise<void>;
  downloadExport(id: string): Promise<void>;
  store(): Promise<SystemStore>;
}

// ---- live ----

async function call(path: string, init: RequestInit & { json?: unknown } = {}): Promise<Response> {
  const { json, ...rest } = init;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json", ...(rest.headers as Record<string, string>) };
  if (json !== undefined) headers["Content-Type"] = "application/json";
  if (rest.method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", ...rest, headers, body: json !== undefined ? JSON.stringify(json) : rest.body });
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

const get = async <T>(path: string) => (await (await call(path)).json()) as T;
const send = async <T>(method: string, path: string, json?: unknown) => {
  const res = await call(path, { method, json: json ?? {} });
  return (res.status === 204 ? undefined : await res.json()) as T;
};
const qs = (o: Record<string, string | number | boolean | undefined>) => {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(o)) if (v !== undefined && v !== "") p.set(k, String(v));
  return p.size ? `?${p}` : "";
};
const enc = encodeURIComponent;

/** Starts a browser download of a same-origin URL (the cookie goes along). */
function saveUrl(url: string) {
  const a = document.createElement("a");
  a.href = url;
  a.download = "";
  document.body.append(a);
  a.click();
  a.remove();
}

const live: BackupsApi = {
  destinations: async () => list(await get("/v1/backup-destinations")) as BackupDestination[],
  createDestination: (input) => send("POST", "/v1/backup-destinations", input),
  updateDestination: (id, patch) => send("PATCH", `/v1/backup-destinations/${enc(id)}`, patch),
  deleteDestination: (id, confirm) => send("DELETE", `/v1/backup-destinations/${enc(id)}`, { confirm }),
  testDestination: (id) => send("POST", `/v1/backup-destinations/${enc(id)}/test`),

  policy: (envId, rid) => get(`/v1/environments/${enc(envId)}/resources/${enc(rid)}/backup-policy`),
  setPolicy: (envId, rid, input, confirmDelete) => send("PUT", `/v1/environments/${enc(envId)}/resources/${enc(rid)}/backup-policy`, { ...input, confirmDelete }),
  policies: async (envId) => list(await get(`/v1/environments/${enc(envId)}/backup-policies`)) as PolicyRow[],

  backups: async (q) => {
    const page = await get<BackupPage>(`/v1/backups${qs({ ...q })}`);
    return { items: page.items ?? [], next: page.next ?? null };
  },
  backup: (id) => get(`/v1/backups/${enc(id)}`),
  createBackup: (input) => send("POST", "/v1/backups", input),
  deleteBackup: (id, confirm) => send("DELETE", `/v1/backups/${enc(id)}`, { confirm }),
  pinBackup: (id, pinned) => send("POST", `/v1/backups/${enc(id)}/pin`, { pinned }),
  verifyBackup: (id) => send("POST", `/v1/backups/${enc(id)}/verify`),
  download: async (id) => saveUrl(`/v1/backups/${enc(id)}/download`),
  async logs(id, onText, signal) {
    const res = await call(`/v1/backups/${enc(id)}/logs?follow=true`, { signal, headers: { Accept: "text/plain, application/problem+json" } });
    if (!res.body) return onText(await res.text());
    const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
    for (;;) {
      const { value, done } = await reader.read();
      if (done) return;
      onText(value);
    }
  },

  restores: async (envId) => list(await get(`/v1/restores${qs({ environmentId: envId, purpose: "restore" })}`)) as Restore[],
  restore: (id) => get(`/v1/restores/${enc(id)}`),
  createRestore: (input) => send("POST", "/v1/restores", input),
  swapRestore: (id, confirm) => send("POST", `/v1/restores/${enc(id)}/swap`, { confirm }),
  resumeRestore: (id) => send("POST", `/v1/restores/${enc(id)}/resume`),
  abortRestore: (id) => send("POST", `/v1/restores/${enc(id)}/abort`),

  exports: async () => list(await get("/v1/instance/exports")) as InstanceExport[],
  createExport: (input) => send("POST", "/v1/instance/exports", input),
  deleteExport: (id) => send("DELETE", `/v1/instance/exports/${enc(id)}?confirm=true`),
  downloadExport: async (id) => saveUrl(`/v1/instance/exports/${enc(id)}/download`),
  store: () => get("/v1/instance/store"),
};

/** Lists come as `{items}` (Huma's usual shape) or a bare array; null means none. */
function list(v: unknown): unknown[] {
  if (Array.isArray(v)) return v;
  const items = (v as { items?: unknown[] } | null)?.items;
  return Array.isArray(items) ? items : [];
}

// ---- pick the backend ----

let mock: Promise<BackupsApi> | null = null;
const backend = (): Promise<BackupsApi> =>
  bootMode() === "mock" ? (mock ??= import("@/mock/backups").then((m) => m.mockBackups())) : Promise.resolve(override ?? live);

let override: BackupsApi | null = null;
/** Tests: replace the backend. */
export function setBackupsApi(a: BackupsApi | null) {
  override = a;
  mock = a ? Promise.resolve(a) : null;
}

/** The backup API: every method waits for the backend (live or mock) and calls it. */
export const backups = new Proxy({} as BackupsApi, {
  get: (_, k: keyof BackupsApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as BackupsApi;
