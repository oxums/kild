// The file browser's REST seam (core/api/ops_fs.go, D26). Live: plain fetch
// with the session cookie, problems mapped to ApiError (http.ts's mapper) so
// screens show the server's what/why/fix, plus the Upload-Offset and
// X-File-Modified-Ms headers that resumable uploads and the editor's conflict
// check need. Mock (?mock=1): the in-memory tree in ./mock.ts, loaded on first
// use so the live bundle never carries it.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import type { FsError } from "./logic";
import type { FileEntry, Listing, ReplicasInfo, TextFile } from "./types";

export interface PutOptions {
  offset?: number;
  overwrite?: boolean;
  expectModifiedMs?: number;
  signal?: AbortSignal;
}

/** `replica`: a service replica index; undefined means the first running one. */
export interface FilesApi {
  list(id: string, path: string, replica?: number): Promise<Listing>;
  stat(id: string, path: string, replica?: number): Promise<FileEntry>;
  mkdir(id: string, path: string, parents?: boolean, replica?: number): Promise<FileEntry>;
  rename(id: string, from: string, to: string, overwrite?: boolean, replica?: number): Promise<FileEntry>;
  chmod(id: string, path: string, mode: number, replica?: number): Promise<FileEntry>;
  remove(id: string, path: string, recursive: boolean, replica?: number): Promise<void>;
  replicas(id: string): Promise<ReplicasInfo>;
  /** The file as text (inline download), with its modified time for a later save. */
  readText(id: string, path: string, replica?: number): Promise<TextFile>;
  /** A URL an <img>, <video> or <iframe> can load the file from (inline). */
  inlineUrl(id: string, path: string, replica?: number): Promise<string>;
  /** Starts a browser download: a file, or a folder as .tar.gz. */
  download(id: string, path: string, replica?: number): Promise<void>;
  put(id: string, path: string, body: Blob, o?: PutOptions, replica?: number): Promise<FileEntry>;
}

// ---- live ----

const enc = encodeURIComponent;
const base = (id: string) => `/v1/resources/${enc(id)}`;
function qs(o: Record<string, string | number | boolean | undefined>) {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(o)) if (v !== undefined && v !== "" && v !== false) p.set(k, String(v));
  return p.size ? `?${p}` : "";
}

async function call(url: string, init: RequestInit & { json?: unknown } = {}): Promise<Response> {
  const { json, ...rest } = init;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json", ...(rest.headers as Record<string, string>) };
  if (json !== undefined) headers["Content-Type"] = "application/json";
  if (rest.method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(url, { credentials: "include", ...rest, headers, body: json !== undefined ? JSON.stringify(json) : rest.body });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") throw err;
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check your connection, and that `kild server` is running (sudo systemctl status kild).");
  }
  if (res.ok) return res;
  const text = await res.text();
  let problem: unknown = text;
  try {
    problem = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  const e = toApiError(problem, res) as FsError;
  const off = res.headers.get("Upload-Offset");
  const mod = res.headers.get("X-File-Modified-Ms");
  if (off !== null && e instanceof ApiError) e.uploadOffset = Number(off);
  if (mod !== null && e instanceof ApiError) e.modifiedMs = Number(mod);
  throw e;
}

const json = async <T>(r: Promise<Response>) => (await (await r).json()) as T;

function saveUrl(url: string) {
  const a = document.createElement("a");
  a.href = url;
  a.download = "";
  document.body.append(a);
  a.click();
  a.remove();
}

const live: FilesApi = {
  list: (id, path, replica) => json(call(`${base(id)}/fs${qs({ path, replica })}`)),
  stat: (id, path, replica) => json(call(`${base(id)}/fs/stat${qs({ path, replica })}`)),
  mkdir: (id, path, parents, replica) => json(call(`${base(id)}/fs/mkdir${qs({ replica })}`, { method: "POST", json: { path, parents } })),
  rename: (id, from, to, overwrite, replica) => json(call(`${base(id)}/fs/rename${qs({ replica })}`, { method: "POST", json: { from, to, overwrite } })),
  chmod: (id, path, mode, replica) => json(call(`${base(id)}/fs/chmod${qs({ replica })}`, { method: "POST", json: { path, mode } })),
  remove: async (id, path, recursive, replica) => void (await call(`${base(id)}/fs${qs({ path, recursive, confirm: true, replica })}`, { method: "DELETE" })),
  replicas: (id) => json(call(`${base(id)}/replicas`)),
  async readText(id, path, replica) {
    const res = await call(`${base(id)}/fs/download${qs({ path, inline: true, replica })}`, { headers: { Accept: "*/*" } });
    return { text: await res.text(), modifiedMs: Number(res.headers.get("X-File-Modified-Ms")) || 0 };
  },
  inlineUrl: async (id, path, replica) => `${base(id)}/fs/download${qs({ path, inline: true, replica })}`,
  download: async (id, path, replica) => saveUrl(`${base(id)}/fs/download${qs({ path, replica })}`),
  put: (id, path, body, o = {}, replica) =>
    json(
      call(`${base(id)}/fs/upload${qs({ path, overwrite: o.overwrite, offset: o.offset || undefined, expectModifiedMs: o.expectModifiedMs, replica })}`, {
        method: "PUT",
        body,
        signal: o.signal,
        headers: { "Content-Type": "application/octet-stream" },
      }),
    ),
};

// ---- pick the backend ----

let override: FilesApi | null = null;
let mock: Promise<FilesApi> | null = null;
const backend = (): Promise<FilesApi> => (override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("./mock").then((m) => m.mockFiles())) : Promise.resolve(live));

/** Tests: replace the backend. */
export function setFilesApi(a: FilesApi | null) {
  override = a;
}

/** The file API: every method waits for the backend (live or mock) and calls it. */
export const files = new Proxy({} as FilesApi, {
  get: (_, k: keyof FilesApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as FilesApi;
