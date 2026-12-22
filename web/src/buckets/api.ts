// The buckets and snapshots REST seam (docs/24-p2-storage.md "HTTP API").
// Same conventions as api/http.ts: cookie session, an Idempotency-Key on
// every POST, RFC 9457 problems → ApiError. The in-browser mock
// (src/mock/buckets.ts) implements the same interface and is picked when the app booted in mock
// mode; it is loaded lazily so it never ships in the live bundle.
// shortcut: hand-written fetch calls until `bun run gen:api` has the bucket operations; then swap `http` for sdk calls.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import type { ID } from "@/api/types";
import { bootMode } from "@/app/boot";
import type { Bucket, BucketKey, BucketObject, KeyPermission, NewBucketKey, ObjectPage, Presigned, Snapshot, SnapshotCapability, SnapshotReason, StagedResult, VolumeOwner, FixPermissionsResult } from "./types";

export interface UploadOptions {
  method?: "PUT" | "POST";
  contentType?: string;
  /** Bytes sent so far and the total. */
  onProgress?(sent: number, total: number): void;
  signal?: AbortSignal;
}

export interface BucketsApi {
  list(envId: ID): Promise<Bucket[]>;
  get(envId: ID, id: ID): Promise<Bucket>;
  objects(envId: ID, id: ID, q: { prefix: string; after?: string; limit?: number; delimiter?: string }): Promise<ObjectPage>;
  /** A URL the browser can GET for the object (download, <img>, fetch for previews); `download` makes the browser save it. */
  objectUrl(envId: ID, id: ID, key: string, o?: { download?: boolean }): Promise<string>;
  put(envId: ID, id: ID, key: string, body: Blob, o?: UploadOptions): Promise<BucketObject>;
  /** Deletes the keys, or everything under a prefix; `truncated`: more remain past s3.api.bulk_max, send it again. */
  remove(envId: ID, id: ID, sel: { keys: string[] } | { prefix: string }): Promise<{ deleted: number; truncated?: boolean }>;
  /** Copy (or move, with `move`) one object; a key ending in "/" copies a whole folder. */
  copy(envId: ID, id: ID, input: { from: string; to: string; move?: boolean }): Promise<{ copied: number }>;
  /** `download`: a GET link that makes browsers save the file instead of showing it. */
  presign(envId: ID, id: ID, input: { key: string; method: "GET" | "PUT"; expiresSeconds: number; download?: boolean }): Promise<Presigned>;
  keys(envId: ID, id: ID): Promise<BucketKey[]>;
  createKey(envId: ID, id: ID, input: { name: string; permission: KeyPermission; expiresAt?: string }): Promise<NewBucketKey>;
  /** `confirm` is needed to revoke the bucket's current key (services using ACCESS_KEY_ID lose access). */
  revokeKey(envId: ID, id: ID, keyId: ID, confirm?: boolean): Promise<void>;
  /** A new key, staged into the bucket's variables; the old one keeps working until revoked. */
  rotateKeys(envId: ID, id: ID): Promise<NewBucketKey>;
  restore(envId: ID, id: ID): Promise<void>;
  /** Deletes every object; `confirm` must be the bucket's name. `truncated`: more remain past s3.api.bulk_max, send it again. */
  empty(envId: ID, id: ID, confirm: string): Promise<{ deleted: number; truncated?: boolean }>;
  /** Erases a deleted bucket's data now, without waiting for the grace period; `confirm` must be its S3 name. */
  erase(envId: ID, id: ID, confirm: string): Promise<void>;

  snapshots(envId: ID, volumeId: ID): Promise<Snapshot[]>;
  snapshotCapability(envId: ID, volumeId: ID): Promise<SnapshotCapability>;
  takeSnapshot(envId: ID, volumeId: ID, input: { name?: string; reason?: SnapshotReason }): Promise<Snapshot>;
  deleteSnapshot(envId: ID, volumeId: ID, snapId: ID): Promise<void>;
  /** Staged into the draft: a new volume, and with `replace` the attachment moves to it. */
  restoreSnapshot(envId: ID, volumeId: ID, snapId: ID, input: { mode: "new" | "replace"; name?: string }): Promise<StagedResult>;
  cloneSnapshot(envId: ID, volumeId: ID, snapId: ID, input: { name?: string }): Promise<StagedResult>;

  /** Who "Fix volume permissions" would give the files to, and whether the driver can (D71). */
  volumeOwner(envId: ID, volumeId: ID): Promise<VolumeOwner>;
  /** Gives every file of the volume to `owner` (default: the suggestion), recursively. Confirmed by the caller. */
  fixVolumePermissions(envId: ID, volumeId: ID, input: { owner?: string }): Promise<FixPermissionsResult>;
}

// ---- http ----

type Query = Record<string, string | number | boolean | undefined>;

const enc = encodeURIComponent;
const base = (envId: ID, id: ID) => `/v1/environments/${enc(envId)}/buckets/${enc(id)}`;
const vbase = (envId: ID, id: ID) => `/v1/environments/${enc(envId)}/volumes/${enc(id)}/snapshots`;

function url(path: string, q?: Query) {
  const qs = Object.entries(q ?? {})
    .filter(([, v]) => v !== undefined && v !== "")
    .map(([k, v]) => `${enc(k)}=${enc(String(v))}`)
    .join("&");
  return qs ? `${path}?${qs}` : path;
}

async function req<T>(method: string, path: string, o: { query?: Query; body?: unknown } = {}): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (o.body !== undefined) headers["Content-Type"] = "application/json";
  if (method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(url(path, o.query), { method, headers, credentials: "include", body: o.body === undefined ? undefined : JSON.stringify(o.body) });
  } catch (e) {
    throw toApiError(e, undefined);
  }
  const text = await res.text();
  let data: unknown = text;
  try {
    data = text ? JSON.parse(text) : undefined;
  } catch {
    // not JSON: the problem text is the body itself
  }
  if (!res.ok) throw toApiError(data, res);
  return data as T;
}

const list = <T>(v: T[] | null | undefined) => v ?? [];

/** PUT (or POST) with upload progress: fetch has none, XMLHttpRequest does. Also a function's component (functions/api.ts). */
export function putWithProgress<T = BucketObject>(path: string, body: Blob, o: UploadOptions = {}): Promise<T> {
  return new Promise((resolve, reject) => {
    const x = new XMLHttpRequest();
    x.open(o.method ?? "PUT", path);
    x.withCredentials = true;
    x.setRequestHeader("Accept", "application/json, application/problem+json");
    x.setRequestHeader("Content-Type", o.contentType || body.type || "application/octet-stream");
    x.upload.onprogress = (e) => o.onProgress?.(e.loaded, e.lengthComputable ? e.total : body.size);
    x.onerror = () => reject(new ApiError(0, "Can't reach the server", "The upload was cut off. Check your connection, then retry."));
    x.onabort = () => reject(new DOMException("Upload cancelled", "AbortError"));
    x.onload = () => {
      let data: unknown = x.responseText;
      try {
        data = x.responseText ? JSON.parse(x.responseText) : {};
      } catch {
        // keep the text
      }
      if (x.status >= 200 && x.status < 300) return resolve(data as T);
      reject(toApiError(data, new Response(null, { status: x.status, statusText: x.statusText })));
    };
    o.signal?.addEventListener("abort", () => x.abort(), { once: true });
    if (o.signal?.aborted) return reject(new DOMException("Upload cancelled", "AbortError")); // abort() before send() fires no event
    x.send(body);
  });
}

export const httpBuckets: BucketsApi = {
  list: async (envId) => list((await req<{ items?: Bucket[] }>("GET", `/v1/environments/${enc(envId)}/buckets`)).items),
  get: (envId, id) => req<Bucket>("GET", base(envId, id)),
  async objects(envId, id, q) {
    const p = await req<Partial<ObjectPage>>("GET", `${base(envId, id)}/objects`, { query: { prefix: q.prefix, delimiter: q.delimiter ?? "/", after: q.after, limit: q.limit } });
    return { prefix: p.prefix ?? q.prefix, objects: list(p.objects), folders: list(p.folders), next: p.next || undefined };
  },
  objectUrl: async (envId, id, key, o) => url(`${base(envId, id)}/objects/content`, { key, download: o?.download ? 1 : undefined }),
  put: (envId, id, key, body, o) => putWithProgress(url(`${base(envId, id)}/objects/content`, { key }), body, o),
  remove: (envId, id, sel) => req("POST", `${base(envId, id)}/objects/delete`, { body: "prefix" in sel ? { prefix: sel.prefix, confirm: true } : sel }),
  copy: (envId, id, input) => req("POST", `${base(envId, id)}/objects/copy`, { body: input }),
  presign: (envId, id, input) => req("POST", `${base(envId, id)}/presign`, { body: input }),
  keys: async (envId, id) => list((await req<{ items?: BucketKey[] }>("GET", `${base(envId, id)}/keys`)).items),
  createKey: (envId, id, input) => req("POST", `${base(envId, id)}/keys`, { body: input }),
  revokeKey: async (envId, id, keyId, confirm) => void (await req("DELETE", `${base(envId, id)}/keys/${enc(keyId)}`, { query: { confirm: confirm || undefined } })),
  rotateKeys: (envId, id) => req("POST", `${base(envId, id)}/keys/rotate`, { body: {} }),
  restore: async (envId, id) => void (await req("POST", `${base(envId, id)}/restore`, { body: {} })),
  empty: (envId, id, confirm) => req("POST", `${base(envId, id)}/empty`, { body: { confirm } }),
  erase: async (envId, id, confirm) => void (await req("DELETE", `${base(envId, id)}/data`, { query: { confirm } })),

  snapshots: async (envId, volumeId) => list((await req<{ items?: Snapshot[] }>("GET", vbase(envId, volumeId))).items),
  snapshotCapability: (envId, volumeId) => req("GET", `${vbase(envId, volumeId)}/capability`),
  takeSnapshot: (envId, volumeId, input) => req("POST", vbase(envId, volumeId), { body: input }),
  deleteSnapshot: async (envId, volumeId, snapId) => void (await req("DELETE", `${vbase(envId, volumeId)}/${enc(snapId)}`, { query: { confirm: true } })),
  restoreSnapshot: (envId, volumeId, snapId, input) => req("POST", `${vbase(envId, volumeId)}/${enc(snapId)}/restore`, { body: input }),
  cloneSnapshot: (envId, volumeId, snapId, input) => req("POST", `${vbase(envId, volumeId)}/${enc(snapId)}/clone`, { body: input }),

  volumeOwner: (envId, volumeId) => req("GET", `/v1/environments/${enc(envId)}/volumes/${enc(volumeId)}/permissions`),
  fixVolumePermissions: (envId, volumeId, input) => req("POST", `/v1/environments/${enc(envId)}/volumes/${enc(volumeId)}/fix-permissions`, { body: { ...input, confirm: true } }),
};

// ---- the active implementation ----

let mock: Promise<BucketsApi> | null = null;
const impl = (): Promise<BucketsApi> => (bootMode() === "mock" ? (mock ??= import("@/mock/buckets").then((m) => m.mockBuckets())) : Promise.resolve(httpBuckets));

/** Use this, never httpBuckets or the mock directly. */
export const buckets: BucketsApi = new Proxy({} as BucketsApi, {
  get:
    (_t, prop: keyof BucketsApi) =>
    async (...args: unknown[]) =>
      ((await impl())[prop] as (...a: unknown[]) => unknown)(...args),
});
