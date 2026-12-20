// Deploying a folder to a static site from the browser, as `kild up --static`
// does: fingerprint every file (SHA-256, a few at a time so the page never
// janks), offer the list, send only what the server lacks (bounded
// concurrency, retries with exponential backoff), then commit. The upload's
// id is kept in sessionStorage per site: a retry, or the same folder dropped
// again after a reload, asks the server what is still missing first.
//
// runUpload is pure apart from its dependencies (tested in upload.test.ts);
// deployToSite wires it to the API, the settings and the progress store.
import { ApiError } from "@/api/api";
import type { PackFile } from "@/lib/pack";
import type { CommitView, Entry, StaticApi, UploadView } from "./api";

export interface LocalFile {
  /** Slash-separated, relative to the site's root. */
  path: string;
  file: Blob;
}

export interface Hashed extends Entry {
  file: Blob;
}

export type Phase = "hashing" | "offering" | "sending" | "committing" | "done" | "failed";

export interface Progress {
  phase: Phase;
  /** Files hashed (hashing) or sent (sending). */
  done: number;
  total: number;
  /** Bytes sent so far, of bytesTotal (only what the server lacked). */
  bytesSent: number;
  bytesTotal: number;
  /** Files the server had already (not sent again). */
  reused: number;
}

export interface UploadOptions {
  concurrency: number;
  hashConcurrency: number;
  retries: number;
  /** First retry wait in ms; doubles each try, up to backoffMax. */
  backoff: number;
  backoffMax: number;
  message?: string;
  signal?: AbortSignal;
  onProgress?(p: Progress): void;
  /** Where the upload's id is kept between tries (sessionStorage in the app). */
  storage?: Pick<Storage, "getItem" | "setItem" | "removeItem">;
  digest?(b: Blob): Promise<string>;
  sleep?(ms: number): Promise<void>;
}

// ---- small pieces ----

const hex = (buf: ArrayBuffer) => Array.from(new Uint8Array(buf), (b) => b.toString(16).padStart(2, "0")).join("");

/** SHA-256 of a blob, lower-case hex (WebCrypto runs the hash off the main thread). */
export async function sha256(b: Blob): Promise<string> {
  return hex(await crypto.subtle.digest("SHA-256", await b.arrayBuffer()));
}

const abortError = () => new DOMException("Upload cancelled", "AbortError");

const wait = (ms: number, signal?: AbortSignal) =>
  new Promise<void>((ok, fail) => {
    if (signal?.aborted) return fail(abortError());
    const t = setTimeout(ok, ms);
    signal?.addEventListener(
      "abort",
      () => {
        clearTimeout(t);
        fail(abortError());
      },
      { once: true },
    );
  });

/** Runs fn over items, at most n at a time; results in the items' order. Stops at the first error. */
export async function pool<T, R>(items: readonly T[], n: number, fn: (item: T, i: number) => Promise<R>, signal?: AbortSignal): Promise<R[]> {
  const out = new Array<R>(items.length);
  let next = 0;
  let failed: unknown;
  const worker = async () => {
    while (failed === undefined && next < items.length) {
      if (signal?.aborted) throw abortError();
      const i = next++;
      try {
        out[i] = await fn(items[i]!, i);
      } catch (e) {
        failed ??= e;
        throw e;
      }
    }
  };
  const ws = Array.from({ length: Math.max(1, Math.min(n, items.length)) }, worker);
  const settled = await Promise.allSettled(ws);
  if (failed !== undefined) throw failed;
  const bad = settled.find((s) => s.status === "rejected");
  if (bad) throw (bad as PromiseRejectedResult).reason;
  return out;
}

/** Whether sending again can help: the network, a timeout, a busy or failing server. */
export function retryable(e: unknown): boolean {
  if (!(e instanceof ApiError)) return !(e instanceof DOMException && e.name === "AbortError");
  return e.status === 0 || e.status === 408 || e.status === 429 || e.status >= 500;
}

/** The wait before try number `attempt` (1 = the first retry): base·2^(attempt-1), at most max; Retry-After wins when longer. */
export function backoffMs(attempt: number, base: number, max: number, retryAfterSeconds?: number): number {
  const exp = Math.min(max, base * 2 ** Math.max(0, attempt - 1));
  return Math.max(exp, (retryAfterSeconds ?? 0) * 1000);
}

/** fn, tried again on retryable errors up to `retries` times with backoff. */
export async function withRetry<T>(fn: () => Promise<T>, o: Pick<UploadOptions, "retries" | "backoff" | "backoffMax" | "signal" | "sleep">): Promise<T> {
  const sleep = o.sleep ?? ((ms: number) => wait(ms, o.signal));
  for (let attempt = 0; ; attempt++) {
    try {
      return await fn();
    } catch (e) {
      if (attempt >= o.retries || !retryable(e) || o.signal?.aborted) throw e;
      await sleep(backoffMs(attempt + 1, o.backoff, o.backoffMax, e instanceof ApiError ? e.retryAfter : undefined));
    }
  }
}

/** Fingerprints every file, a few at a time; the result is sorted by path (the order the server keeps). */
export async function hashAll(files: readonly LocalFile[], o: Pick<UploadOptions, "hashConcurrency" | "signal" | "digest"> & { onHashed?(n: number): void }): Promise<Hashed[]> {
  const digest = o.digest ?? sha256;
  const sorted = [...files].sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
  let n = 0;
  return pool(
    sorted,
    o.hashConcurrency,
    async (f) => {
      const hash = await digest(f.file);
      o.onHashed?.(++n);
      return { path: f.path, hash, size: f.file.size, file: f.file };
    },
    o.signal,
  );
}

/** A stable fingerprint of the file list: the same folder resumes its upload, a changed one starts a new one. */
export function listKey(entries: readonly Entry[]): string {
  // FNV-1a over path, hash and size: short, and a collision only costs a 404 and a fresh start.
  let h = 0x811c9dc5;
  for (const e of entries) {
    const s = `${e.path}\u0000${e.hash}\u0000${e.size}\n`;
    for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 0x01000193) >>> 0;
  }
  return `${entries.length}:${h.toString(36)}`;
}

export const storageKey = (siteId: string) => `kild.static.upload.${siteId}`;

interface Saved {
  deploy: string;
  list: string;
  expiresAt: string;
}

function readSaved(s: UploadOptions["storage"], siteId: string): Saved | null {
  try {
    const v = JSON.parse(s?.getItem(storageKey(siteId)) ?? "null") as Saved | null;
    return v && typeof v.deploy === "string" && typeof v.list === "string" ? v : null;
  } catch {
    return null;
  }
}

/** Which upload to continue: the saved one when it is for this exact list and not expired. */
export function resumable(saved: Saved | null, list: string, now = Date.now()): string | null {
  if (!saved || saved.list !== list) return null;
  if (saved.expiresAt && Date.parse(saved.expiresAt) <= now) return null;
  return saved.deploy;
}

// ---- the upload ----

/**
 * Hashes, offers, sends what is missing and commits. Resumes a saved upload of
 * the same list. Throws ApiError (what / why / fix) or an AbortError.
 */
export async function runUpload(api: Pick<StaticApi, "start" | "upload" | "put" | "commit">, siteId: string, files: readonly LocalFile[], o: UploadOptions): Promise<CommitView> {
  const p: Progress = { phase: "hashing", done: 0, total: files.length, bytesSent: 0, bytesTotal: 0, reused: 0 };
  const emit = () => o.onProgress?.({ ...p });
  emit();
  const hashed = await hashAll(files, { ...o, onHashed: (n) => ((p.done = n), emit()) });
  const entries: Entry[] = hashed.map(({ path, hash, size }) => ({ path, hash, size }));
  const list = listKey(entries);
  const retry = <T>(fn: () => Promise<T>) => withRetry(fn, o);

  p.phase = "offering";
  emit();
  let view: UploadView | null = null;
  const saved = resumable(readSaved(o.storage, siteId), list);
  if (saved) {
    try {
      view = await retry(() => api.upload(siteId, saved));
    } catch (e) {
      // Expired or unknown: start again (the server keeps what it already has, so little is sent twice).
      if (!(e instanceof ApiError && e.status === 404)) throw e;
    }
  }
  view ??= await retry(() => api.start(siteId, entries, o.message));
  o.storage?.setItem(storageKey(siteId), JSON.stringify({ deploy: view.deploy, list, expiresAt: view.expiresAt } satisfies Saved));

  // One file per missing hash (several paths can share content).
  const byHash = new Map<string, Hashed>();
  for (const h of hashed) if (!byHash.has(h.hash)) byHash.set(h.hash, h);
  const send = async (missing: string[]) => {
    const todo = missing.map((h) => byHash.get(h)).filter((h): h is Hashed => !!h);
    const sent = new Map<string, number>();
    p.phase = "sending";
    p.done = 0;
    p.total = todo.length;
    p.bytesSent = 0;
    p.bytesTotal = todo.reduce((n, h) => n + h.size, 0);
    p.reused = new Set(hashed.map((h) => h.hash)).size - todo.length;
    emit();
    await pool(
      todo,
      o.concurrency,
      async (h) => {
        await retry(() =>
          api.put(h.hash, view!.deploy, h.file, {
            signal: o.signal,
            onProgress: (n) => {
              // A retry starts the file over: count its bytes once.
              p.bytesSent += n - (sent.get(h.hash) ?? 0);
              sent.set(h.hash, n);
              emit();
            },
          }),
        );
        p.bytesSent += h.size - (sent.get(h.hash) ?? 0);
        sent.set(h.hash, h.size);
        p.done++;
        emit();
      },
      o.signal,
    );
  };
  await send(view.missing);

  p.phase = "committing";
  emit();
  let out: CommitView;
  try {
    out = await retry(() => api.commit(siteId, view!.deploy));
  } catch (e) {
    // 409 missing_files: a file went missing on the server (a sweep, a lost write): send what it lacks, once more.
    if (!(e instanceof ApiError && e.code === "missing_files")) throw e;
    view = await retry(() => api.upload(siteId, view!.deploy));
    await send(view.missing);
    p.phase = "committing";
    emit();
    out = await retry(() => api.commit(siteId, view!.deploy));
  }
  o.storage?.removeItem(storageKey(siteId));
  p.phase = "done";
  emit();
  return out;
}

/** The files to send from a picked or dropped folder: always-ignored directories left out (node_modules, .git). */
export function siteFiles(files: readonly PackFile[], always: readonly string[]): LocalFile[] {
  const skip = new Set(always);
  return files.filter((f) => !f.path.split("/").slice(0, -1).some((seg) => skip.has(seg))).map((f) => ({ path: f.path, file: f.file }));
}

/** The same files with `dir/` taken off their paths (only those under it). */
export function reroot(files: readonly LocalFile[], dir: string): LocalFile[] {
  const pre = `${dir}/`;
  return files.filter((f) => f.path.startsWith(pre)).map((f) => ({ path: f.path.slice(pre.length), file: f.file }));
}
