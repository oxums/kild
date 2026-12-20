// Key-value REST seam (core/api/ops_kv.go, D207). Same transport as the queue
// seam: session cookie, Idempotency-Key on POST, problems as ApiError carrying
// the server's what / why / fix. Live: kv.stats on env.<id> (queries.ts).
// Mock (?mock=1): src/mock/kv.ts, loaded on first use.
// shortcut: hand-written fetch calls until `just gen` has the kv operations; then call the generated sdk.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import { enc, get, send } from "@/envs/api";
import type { ImportResult, KVConnection, KVKeyPage, KVRotation, KVValue, KVView, PutInput, PutResult } from "./types";

export interface KeyQuery {
  ns: string;
  prefix?: string;
  cursor?: string;
  limit?: number;
}

export interface KVApi {
  view(id: string): Promise<KVView>;
  keys(id: string, q: KeyQuery): Promise<KVKeyPage>;
  value(id: string, ns: string, key: string): Promise<KVValue>;
  /** 412 (ApiError, problem.currentVersion) when ifVersion or ifAbsent fails. */
  put(id: string, input: PutInput): Promise<PutResult>;
  /** Resolves to how many keys went. `ifVersion` only with one key. */
  remove(id: string, ns: string, keys: string[], ifVersion?: number): Promise<number>;
  /** ttlMs 0: never expires. */
  expire(id: string, ns: string, key: string, ttlMs: number): Promise<PutResult>;
  /** `confirm` must be the store's name. Resolves to how many keys went. */
  clear(id: string, ns: string, confirm: string): Promise<number>;
  /** The export as a file (NDJSON); ns undefined: every namespace. */
  exportFile(id: string, ns?: string): Promise<Blob>;
  /** Streams an NDJSON file in; `progress` gets the share of it sent (0..1). */
  importFile(id: string, ns: string, file: Blob, progress?: (sent: number) => void): Promise<ImportResult>;
  connection(id: string): Promise<KVConnection>;
  rotate(id: string, confirm: string, redeploy: boolean): Promise<KVRotation>;
}

export const kvKey = {
  all: ["kv"] as const,
  view: (id: string) => ["kv", "view", id] as const,
  keysOf: (id: string) => ["kv", "keys", id] as const,
  keys: (id: string, ns: string, prefix: string) => ["kv", "keys", id, ns, prefix] as const,
  valueOf: (id: string) => ["kv", "value", id] as const,
  value: (id: string, ns: string, key: string) => ["kv", "value", id, ns, key] as const,
};

const base = (id: string) => `/v1/kv/${enc(id)}`;
const qs = (o: Record<string, string | number | undefined>) => {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(o)) if (v !== undefined && v !== "") p.set(k, String(v));
  const s = p.toString();
  return s ? `?${s}` : "";
};

/** The import goes through XMLHttpRequest: fetch has no upload progress. */
function upload(path: string, file: Blob, progress?: (sent: number) => void): Promise<ImportResult> {
  return new Promise((resolve, reject) => {
    const x = new XMLHttpRequest();
    x.open("POST", path);
    x.withCredentials = true;
    x.setRequestHeader("Content-Type", "application/x-ndjson");
    x.setRequestHeader("Accept", "application/json, application/problem+json");
    x.setRequestHeader("Idempotency-Key", crypto.randomUUID());
    x.upload.onprogress = (e) => e.lengthComputable && progress?.(e.loaded / e.total);
    x.onerror = () => reject(new ApiError(0, "Can't reach the Kild server", "The upload didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right, then import again: it is safe to run twice."));
    x.onload = () => {
      let body: unknown = x.responseText;
      try {
        body = JSON.parse(x.responseText);
      } catch {
        // not JSON: toApiError uses short text as the detail
      }
      if (x.status >= 200 && x.status < 300) {
        const r = body as Partial<ImportResult>;
        resolve({ count: r.count ?? 0, skipped: r.skipped ?? [] });
      } else reject(toApiError(body, new Response(null, { status: x.status, statusText: x.statusText, headers: { "Retry-After": x.getResponseHeader("Retry-After") ?? "" } })));
    };
    x.send(file);
  });
}

const live: KVApi = {
  view: async (id) => {
    const v = await get<KVView>(base(id));
    return { ...v, namespaces: v.namespaces ?? [] };
  },
  keys: async (id, q) => {
    const r = await get<{ items: KVKeyPage["items"] | null; next?: string }>(`${base(id)}/keys${qs({ ns: q.ns, prefix: q.prefix, cursor: q.cursor, limit: q.limit })}`);
    return { items: r.items ?? [], next: r.next || undefined };
  },
  value: (id, ns, key) => get<KVValue>(`${base(id)}/value${qs({ ns, key })}`),
  put: (id, input) => send<PutResult>("PUT", `${base(id)}/value`, input),
  remove: async (id, ns, keys, ifVersion) => (await send<{ count?: number }>("POST", `${base(id)}/delete`, { ns, keys, ...(ifVersion !== undefined ? { ifVersion } : {}) }))?.count ?? 0,
  expire: (id, ns, key, ttlMs) => send<PutResult>("POST", `${base(id)}/expire`, { ns, key, ttlMs }),
  clear: async (id, ns, confirm) => (await send<{ count?: number }>("POST", `${base(id)}/clear`, { ns, confirm }))?.count ?? 0,
  exportFile: async (id, ns) => {
    let res: Response;
    try {
      res = await fetch(`${base(id)}/export${ns === undefined ? "" : `?ns=${enc(ns)}`}`, { credentials: "include", headers: { Accept: "application/x-ndjson, application/problem+json" } });
    } catch {
      throw new ApiError(0, "Can't reach the Kild server", "The export didn't get an answer. Check that `kild server` is running and that this address is right, then export again.");
    }
    if (res.ok) return res.blob();
    const text = await res.text();
    let problem: unknown = text;
    try {
      problem = JSON.parse(text);
    } catch {
      // not JSON
    }
    throw toApiError(problem, res);
  },
  importFile: (id, ns, file, progress) => upload(`${base(id)}/import${qs({ ns })}`, file, progress),
  connection: (id) => get<KVConnection>(`${base(id)}/connection`),
  rotate: (id, confirm, redeploy) => send<KVRotation>("POST", `${base(id)}/rotate`, { confirm, redeploy }),
};

let override: KVApi | null = null;
let mock: Promise<KVApi> | null = null;
const backend = (): Promise<KVApi> => (override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/kv").then((m) => m.mockKV())) : Promise.resolve(live));

/** Tests: replace the backend. */
export function setKVApi(a: KVApi | null) {
  override = a;
}

export const kvApi = new Proxy({} as KVApi, {
  get: (_, k: keyof KVApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as KVApi;
