/**
 * Client for a Kild key-value store (kv data API, D207). Zero dependencies: fetch only, so it runs on Node 18+,
 * Bun, Deno and Workers.
 *
 * ```ts
 * const kv = KV.fromEnv("sessions"); // SESSIONS_KV_URL + SESSIONS_KV_TOKEN
 * await kv.put("user/42", { name: "Ada" }, { ttl: 3600 });
 * const e = await kv.get("user/42"); // null when missing or expired
 * await kv.put("user/42", { name: "Ada L." }, { ifVersion: e!.version }); // compare-and-set
 * for await (const k of kv.keys({ prefix: "user/" })) console.log(k.key);
 * for await (const ev of kv.watch({ prefix: "config/" })) console.log(ev.type, ev.key);
 * ```
 *
 * TTLs are whole seconds (rounded up); every other duration is milliseconds, and times are unix ms (0: never).
 */

export type JsonValue = string | number | boolean | null | JsonValue[] | { [k: string]: JsonValue };
/** string is stored as text/plain, bytes as application/octet-stream, anything else as JSON. */
export type Value = string | Uint8Array | ArrayBuffer | JsonValue;

export interface KVOptions {
  /** Custom fetch (tests, proxies). Default: globalThis.fetch. */
  fetch?: typeof fetch;
  /** Timeout of each attempt of every request except watch. Default 30000. */
  requestTimeoutMs?: number;
  /** How many times a failed request is tried again after a 429, a 503 or a network error. Default 3. */
  retries?: number;
  /** First retry delay; doubles with jitter. Default 500. */
  backoffBaseMs?: number;
  /** Cap of the retry delay (a Retry-After from the server is honoured as sent). Default 30000. */
  backoffMaxMs?: number;
  /** How long a watch waits without a byte (the server pings every 15 s) before it reconnects. Default 45000. */
  watchIdleMs?: number;
}

export interface PutOptions {
  /** Expire after this many seconds (rounded up). Default: the store's default TTL, else never. */
  ttl?: number;
  /** Write only if the key is at this version (compare-and-set). */
  ifVersion?: number;
  /** Write only if the key does not exist. */
  ifAbsent?: boolean;
  /** Keep the key's current expiry. */
  keepTtl?: boolean;
  /** Default: application/json for JSON values, text/plain for strings, application/octet-stream for bytes. */
  contentType?: string;
}
export interface WriteResult { version: number; /** unix ms, 0: never */ expiresAt: number }
export interface ListOptions { prefix?: string; cursor?: string; /** 1..1000, default 100 */ limit?: number; values?: boolean }
export interface KeyInfo {
  key: string;
  version: number;
  /** unix ms, 0: never */
  expiresAt: number;
  size: number;
  contentType: string;
  /** Only with `values: true`. */
  value?: Uint8Array;
}
export interface ListPage { keys: KeyInfo[]; /** Absent on the last page. */ cursor?: string }
export type BulkOp =
  | ({ op: "put"; key: string; value: Value } & Omit<PutOptions, "keepTtl">)
  | { op: "delete"; key: string; ifVersion?: number };
export interface Stats { keys: number; sizeBytes: number; version: number }
export type WatchEventType = "put" | "delete" | "expire" | "clear" | "resync";
export interface WatchEvent { type: WatchEventType | string; key: string; ns: string; version: number; /** unix ms, 0: never */ expiresAt: number }
export interface WatchOptions {
  prefix?: string;
  /** Resume after this version. Default: from now (the store version is read first, so nothing is missed). */
  since?: number;
  /** Ends the watch. */
  signal?: AbortSignal;
  /** Every reconnect, with its reason. */
  onError?: (err: unknown) => void;
}

/** A non-2xx answer (application/problem+json). `retryAfter` is in milliseconds, 0 when absent. */
export class KVError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    public readonly title: string,
    public readonly detail: string,
    public readonly retryAfter: number,
    /** 412 version_mismatch: the key's version now, 0 when it is absent. */
    public readonly currentVersion: number = 0,
    /** 412 from bulk: the op that failed, -1 otherwise. */
    public readonly index: number = -1,
    public readonly body: unknown = undefined,
  ) {
    super(`kv: http ${status}${code ? " " + code : ""}${title ? ": " + title : ""}${detail ? ": " + detail : ""}`);
    this.name = "KVError";
  }
  /** 404 not_found: the key is missing or expired. */
  get notFound(): boolean { return this.status === 404 && this.code === "not_found"; }
  /** 412: ifVersion or ifAbsent did not hold; see currentVersion. */
  get versionMismatch(): boolean { return this.status === 412; }
  /** 410 too_old from watch: list again and watch from the version read before the list. */
  get tooOld(): boolean { return this.status === 410; }
}

/** The request never got an answer (DNS, refused, timeout, reset). `sent` is false when it never left. */
export class KVNetworkError extends Error {
  constructor(message: string, public readonly cause?: unknown, public readonly sent = true) {
    super(message);
    this.name = "KVNetworkError";
  }
}

export class Entry {
  constructor(
    public readonly key: string,
    public readonly value: Uint8Array,
    public readonly version: number,
    /** unix ms, 0: never */
    public readonly expiresAt: number,
    public readonly contentType: string,
  ) {}
  text(): string { return new TextDecoder().decode(this.value); }
  json<T = unknown>(): T {
    try { return JSON.parse(this.text()) as T; } catch (e) {
      throw new Error(`kv: the value of "${this.key}" is not valid JSON (content type "${this.contentType}"): ${e}`);
    }
  }
}

/**
 * The variable names fromEnv reads, the rule Connect uses (D272, pinned by sdk/envnames.json): every run of
 * characters other than ASCII letters and digits becomes one "_", the rest is upper-cased, a trailing "_KV" is
 * dropped, and a prefix that starts with a digit or with KILD gets "KV_" in front. "sessions" gives
 * SESSIONS_KV_URL and SESSIONS_KV_TOKEN; no name gives KV_URL and KV_TOKEN.
 */
export function envNames(name?: string): { url: string; token: string } {
  let p = (name ?? "").replace(/[^A-Za-z0-9]+/g, "_").replace(/^_+|_+$/g, "").toUpperCase();
  if (p === "KV") p = "";
  else if (p.endsWith("_KV")) p = p.slice(0, -3);
  if (/^\d/.test(p) || p === "KILD" || p.startsWith("KILD_")) p = `KV_${p}`;
  const n = (k: string) => (p ? `${p}_KV_${k}` : `KV_${k}`);
  return { url: n("URL"), token: n("TOKEN") };
}

function defaultEnv(): Record<string, string | undefined> {
  const g = globalThis as any;
  if (g.process?.env) return g.process.env;
  try { return g.Deno?.env?.toObject() ?? {}; } catch { return {}; }
}

const enc = new TextEncoder();

function b64encode(b: Uint8Array): string {
  let s = "";
  for (let i = 0; i < b.length; i += 0x8000) s += String.fromCharCode(...b.subarray(i, i + 0x8000));
  return btoa(s);
}
function b64decode(s: string): Uint8Array {
  const bin = atob(s);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function encodeValue(v: Value): { bytes: Uint8Array; contentType: string } {
  if (typeof v === "string") return { bytes: enc.encode(v), contentType: "text/plain; charset=utf-8" };
  if (v instanceof Uint8Array) return { bytes: v, contentType: "application/octet-stream" };
  if (v instanceof ArrayBuffer) return { bytes: new Uint8Array(v), contentType: "application/octet-stream" };
  const json = JSON.stringify(v);
  if (json === undefined) throw new Error("kv: the value cannot be encoded as JSON (undefined or a function); pass a string or bytes to store it as is");
  return { bytes: enc.encode(json), contentType: "application/json" };
}

/** A JSON answer carries a value as "value" (JSON content), "text" (text/*) or "data" (base64). */
function wireBytes(w: any): Uint8Array | undefined {
  if (typeof w.text === "string") return enc.encode(w.text);
  if (typeof w.data === "string") return b64decode(w.data);
  if ("value" in w) return enc.encode(JSON.stringify(w.value));
  return undefined;
}

function ttlSeconds(ttl: number | undefined): number {
  if (ttl === undefined || ttl === 0) return 0;
  if (!(ttl > 0)) throw new Error(`kv: the ttl ${ttl} is not a positive number of seconds; pass a positive number, or leave it out for the store's default`);
  return Math.ceil(ttl);
}

/** Percent-encode each segment of a key and keep "/" literal. */
const keyPath = (key: string) => key.split("/").map(encodeURIComponent).join("/");

/** Connection errors that prove the request never left (Node, Bun, Deno codes). */
const UNSENT = new Set(["ECONNREFUSED", "ENOTFOUND", "EAI_AGAIN", "ENETUNREACH", "EHOSTUNREACH", "ConnectionRefused", "FailedToOpenSocket"]);
function unsent(e: unknown): boolean {
  for (let x: any = e, i = 0; x && i < 4; x = x.cause, i++) if (UNSENT.has(x.code)) return true;
  return false;
}

/** "always": reads and writes that give the same result twice. "unsent": incr, bulk and conditional writes. */
type Retry = "always" | "unsent";
interface Req {
  method: string;
  path: string;
  query?: Record<string, string>;
  body?: Uint8Array;
  headers?: Record<string, string>;
  retry: Retry;
  /** The answer is the raw value, not JSON. */
  raw?: boolean;
}

class Fatal { constructor(readonly error: unknown) {} }

export class KV {
  readonly url: string;
  readonly ns: string;
  readonly #token: string;
  readonly #fetch: typeof fetch;
  readonly #o: Required<Omit<KVOptions, "fetch">>;

  constructor(url: string, token: string, opts: KVOptions = {}, ns = "") {
    url = (url ?? "").trim().replace(/\/+$/, "");
    if (!url) throw new Error("kv: the store url is empty; pass the value of KV_URL (or <NAME>_KV_URL)");
    if (!(token ?? "").trim()) throw new Error("kv: the store token is empty; pass the value of KV_TOKEN (or <NAME>_KV_TOKEN)");
    this.url = url;
    this.ns = ns;
    this.#token = token.trim();
    this.#fetch = opts.fetch ?? ((...a) => globalThis.fetch(...a));
    this.#o = {
      requestTimeoutMs: opts.requestTimeoutMs ?? 30_000,
      retries: Math.max(0, opts.retries ?? 3),
      backoffBaseMs: opts.backoffBaseMs ?? 500,
      backoffMaxMs: opts.backoffMaxMs ?? 30_000,
      watchIdleMs: opts.watchIdleMs ?? 45_000,
    };
  }

  /**
   * Build from the variables Kild sets when the canvas connects a service to a store. `env` defaults to
   * process.env or Deno.env; on Workers pass your bindings.
   */
  static fromEnv(name?: string, opts: KVOptions = {}, env: Record<string, string | undefined> = defaultEnv()): KV {
    const n = envNames(name);
    for (const v of [n.url, n.token]) {
      if (!env[v]?.trim()) {
        throw new Error(`kv: the environment variable ${v} is not set; connect this service to the key-value store on the Kild canvas, then redeploy it so the variable is injected`);
      }
    }
    return new KV(env[n.url]!, env[n.token]!, opts);
  }

  /** A client for another namespace of the same store ("" is the default namespace). */
  namespace(ns: string): KV {
    return new KV(this.url, this.#token, { ...this.#o, fetch: this.#fetch }, ns);
  }

  /** The value, or null when the key is missing or expired. */
  async get(key: string): Promise<Entry | null> {
    try {
      const r = await this.#req({ method: "GET", path: "/keys/" + keyPath(key), retry: "always", raw: true });
      const h = r.headers;
      const version = Number(h.get("kild-version") ?? (h.get("etag") ?? "").replace(/^W\//, "").replace(/"/g, "")) || 0;
      return new Entry(key, r.bytes, version, Number(h.get("kild-expires-at")) || 0, h.get("content-type") ?? "");
    } catch (e) {
      if (e instanceof KVError && e.notFound) return null;
      throw e;
    }
  }

  /** Throws KVError with versionMismatch and currentVersion when ifVersion or ifAbsent does not hold. */
  async put(key: string, value: Value, o: PutOptions = {}): Promise<WriteResult> {
    const e = encodeValue(value);
    if (o.ifAbsent && o.ifVersion) throw new Error("kv: ifVersion and ifAbsent cannot be combined; ifAbsent means the key must not exist");
    const ttl = ttlSeconds(o.ttl);
    const headers: Record<string, string> = { "content-type": o.contentType ?? e.contentType };
    if (o.ifVersion) headers["if-match"] = `"${o.ifVersion}"`;
    if (o.ifAbsent) headers["if-none-match"] = "*";
    if (o.keepTtl) headers["kild-keep-ttl"] = "1";
    const r = await this.#req({
      method: "PUT", path: "/keys/" + keyPath(key), body: e.bytes, headers,
      query: ttl ? { ttl: String(ttl) } : undefined, retry: o.ifVersion || o.ifAbsent ? "unsent" : "always",
    });
    return { version: r.json.version, expiresAt: r.json.expiresAt || 0 };
  }

  /** Whether the key was there. */
  async delete(key: string, o: { ifVersion?: number } = {}): Promise<boolean> {
    const r = await this.#req({
      method: "DELETE", path: "/keys/" + keyPath(key), retry: o.ifVersion ? "unsent" : "always",
      headers: o.ifVersion ? { "if-match": `"${o.ifVersion}"` } : {},
    });
    return !!r.json.deleted;
  }

  /** One page of keys, ordered by key bytes on stores with ordered lists. */
  async list(o: ListOptions = {}): Promise<ListPage> {
    const query: Record<string, string> = {};
    if (o.prefix) query.prefix = o.prefix;
    if (o.cursor) query.cursor = o.cursor;
    if (o.limit) query.limit = String(o.limit);
    if (o.values) query.values = "1";
    const r = await this.#req({ method: "GET", path: "/keys", query, retry: "always" });
    const keys = (r.json.keys as any[]).map((w): KeyInfo => {
      const k: KeyInfo = { key: w.key, version: w.version ?? 0, expiresAt: w.expiresAt || 0, size: w.size ?? 0, contentType: w.contentType ?? "" };
      const v = wireBytes(w);
      if (v) k.value = v;
      return k;
    });
    return r.json.cursor ? { keys, cursor: r.json.cursor } : { keys };
  }

  /** Every matching key, page after page. */
  async *keys(o: Omit<ListOptions, "cursor"> & { cursor?: string } = {}): AsyncGenerator<KeyInfo> {
    let cursor = o.cursor;
    for (;;) {
      const p = await this.list({ ...o, cursor });
      yield* p.keys;
      if (!p.cursor) return;
      if (p.cursor === cursor) {
        throw new Error(`kv: the server returned the same cursor "${cursor}" twice; stopping so the listing does not loop forever, this is a server bug, report it`);
      }
      cursor = p.cursor;
    }
  }

  /** Up to 100 keys in request order, null for a missing key. */
  async bulkGet(keys: string[]): Promise<(Entry | null)[]> {
    if (!keys.length) return [];
    const r = await this.#json("/bulk/get", { keys }, "always");
    return (r.entries as any[]).map((w) => (w.found ? new Entry(w.key, wireBytes(w) ?? new Uint8Array(), w.version ?? 0, w.expiresAt || 0, w.contentType ?? "") : null));
  }

  /**
   * Up to 100 puts and deletes, all or none. One version per op (a delete gives the store version). A failed
   * condition throws KVError with versionMismatch and `index`. Retried only after a 429 or when never sent.
   */
  async bulk(ops: BulkOp[]): Promise<number[]> {
    if (!ops.length) return [];
    const wire = ops.map((op, i) => {
      const m: Record<string, unknown> = { op: op.op, key: op.key };
      if (op.ifVersion) m.ifVersion = op.ifVersion;
      if (op.op === "delete") return m;
      if ((op as any).keepTtl) throw new Error(`kv: bulk op ${i} ("${op.key}"): keepTtl is not available in a bulk; use put for that key`);
      if (op.ifAbsent && op.ifVersion) throw new Error(`kv: bulk op ${i} ("${op.key}"): ifVersion and ifAbsent cannot be combined`);
      const v = op.value;
      if (typeof v === "string") { m.text = v; m.contentType = "text/plain; charset=utf-8"; }
      else if (v instanceof Uint8Array || v instanceof ArrayBuffer) {
        m.data = b64encode(v instanceof Uint8Array ? v : new Uint8Array(v));
        m.contentType = "application/octet-stream";
      } else {
        if (JSON.stringify(v) === undefined) throw new Error(`kv: bulk op ${i} ("${op.key}"): the value cannot be encoded as JSON`);
        m.value = v;
        m.contentType = "application/json";
      }
      if (op.contentType) m.contentType = op.contentType;
      const ttl = ttlSeconds(op.ttl);
      if (ttl) m.ttl = ttl;
      if (op.ifAbsent) m.ifAbsent = true;
      return m;
    });
    return (await this.#json("/bulk", { ops: wire }, "unsent")).versions;
  }

  /**
   * Add delta (default 1, may be negative) to a decimal integer value; a missing key starts at 0. 409
   * not_a_number or overflow otherwise. Retried only after a 429 or when never sent, so it never counts twice.
   */
  async incr(key: string, delta = 1, o: { ttl?: number } = {}): Promise<{ value: number; version: number }> {
    const req: Record<string, number> = { delta };
    const ttl = ttlSeconds(o.ttl);
    if (ttl) req.ttl = ttl;
    const r = await this.#json("/incr/" + keyPath(key), req, "unsent");
    return { value: r.value, version: r.version };
  }

  /** Set the expiry to `ttl` seconds from now (rounded up); 0 removes it. Throws KVError (notFound) when missing. */
  async expire(key: string, ttl: number): Promise<WriteResult> {
    const r = await this.#json("/expire/" + keyPath(key), { ttl: ttl === 0 ? 0 : ttlSeconds(ttl) }, "always");
    return { version: r.version, expiresAt: r.expiresAt || 0 };
  }

  /** The store's counters. `version` is the write counter: read it before a full listing and watch from it. */
  async stats(): Promise<Stats> {
    return (await this.#req({ method: "GET", path: "", retry: "always" })).json;
  }

  /**
   * The changes of keys under `prefix`. Reconnects by itself after a dropped or silent connection, a 429 or a
   * 5xx, with backoff, resuming after the last delivered event (Last-Event-ID). Ends when `signal` aborts or
   * the loop breaks, after a "resync" event (list again, then watch from the version read before the list),
   * or by throwing KVError: tooOld (410) or another 4xx such as 501 no_watch.
   */
  async *watch(o: WatchOptions = {}): AsyncGenerator<WatchEvent> {
    const signal = o.signal;
    const onError = o.onError ?? (() => {});
    let last = o.since ?? 0;
    if (!last) last = (await this.stats()).version;
    let resume = false;
    let failures = 0;
    let retryHint = 0;
    while (!signal?.aborted) {
      const ac = new AbortController();
      const onAbort = () => ac.abort(signal!.reason);
      signal?.addEventListener("abort", onAbort, { once: true });
      let idle = false;
      let timer: ReturnType<typeof setTimeout> | undefined;
      const touch = () => { clearTimeout(timer); timer = setTimeout(() => { idle = true; ac.abort(); }, this.#o.watchIdleMs); };
      let reason: unknown;
      touch();
      try {
        const query = new URLSearchParams();
        if (o.prefix) query.set("prefix", o.prefix);
        if (this.ns) query.set("ns", this.ns);
        if (!resume) query.set("since", String(last));
        const headers: Record<string, string> = { authorization: `Bearer ${this.#token}`, accept: "text/event-stream", "cache-control": "no-cache" };
        if (resume) headers["last-event-id"] = String(last);
        const res = await this.#fetch(`${this.url}/watch?${query}`, { headers, signal: ac.signal });
        if (!res.ok) {
          const e = await toError(res);
          if (e.status !== 429 && (e.status < 500 || e.status === 501)) throw new Fatal(e);
          reason = e;
        } else if ((res.headers.get("content-type") ?? "").split(";")[0].trim() !== "text/event-stream") {
          throw new Fatal(new Error(`kv: the watch answer is "${res.headers.get("content-type")}", not text/event-stream; check that the url points at a Kild key-value store and that no proxy rewrites it`));
        } else {
          const reader = res.body!.getReader();
          const dec = new TextDecoder();
          let buf = "";
          let type = "";
          let id = "";
          let data: string[] = [];
          for (let ended = false; !ended;) {
            const chunk = await reader.read();
            ended = chunk.done;
            buf += ended ? dec.decode() : dec.decode(chunk.value, { stream: true });
            touch();
            failures = 0;
            const lines: string[] = [];
            for (let i: number; (i = buf.search(/[\r\n]/)) >= 0;) {
              if (buf[i] === "\r" && i === buf.length - 1 && !ended) break; // wait: an LF may follow
              lines.push(buf.slice(0, i));
              buf = buf.slice(i + (buf[i] === "\r" && buf[i + 1] === "\n" ? 2 : 1));
            }
            for (const line of lines) {
              if (line === "") {
                if (!data.length && !type) continue;
                const ev = parseEvent(type, id, data.join("\n"));
                type = "";
                data = [];
                if (ev.version > 0) last = ev.version;
                clearTimeout(timer); // a slow consumer is not a silent server
                yield ev;
                if (ev.type === "resync") return;
                touch();
                continue;
              }
              if (line[0] === ":") continue; // heartbeat
              const c = line.indexOf(":");
              const field = c < 0 ? line : line.slice(0, c);
              let value = c < 0 ? "" : line.slice(c + 1);
              if (value[0] === " ") value = value.slice(1);
              if (field === "event") type = value;
              else if (field === "data") data.push(value);
              else if (field === "id" && !value.includes("\0")) id = value;
              else if (field === "retry" && /^\d+$/.test(value)) retryHint = Number(value);
            }
          }
          reason = new Error("the server ended the stream");
        }
      } catch (e) {
        if (e instanceof Fatal) throw e.error;
        if (signal?.aborted) return;
        reason = idle ? new Error(`no data for ${this.#o.watchIdleMs} ms (the server pings every 15 s), so the connection is presumed dead`) : e;
      } finally {
        clearTimeout(timer);
        signal?.removeEventListener("abort", onAbort);
        ac.abort();
      }
      let d = Math.max(backoff(this.#o.backoffBaseMs, this.#o.backoffMaxMs, failures++), retryHint);
      if (reason instanceof KVError && reason.retryAfter > 0) d = reason.retryAfter;
      onError(new Error(`kv: watch reconnecting in ${Math.round(d)} ms after version ${last}: ${reason instanceof Error ? reason.message : reason}`, { cause: reason }));
      await sleep(d, signal);
      resume = true;
    }
  }

  async #json(path: string, body: unknown, retry: Retry): Promise<any> {
    return (await this.#req({ method: "POST", path, body: enc.encode(JSON.stringify(body)), headers: { "content-type": "application/json" }, retry })).json;
  }

  async #req(r: Req): Promise<{ headers: Headers; bytes: Uint8Array; json: any }> {
    const query = new URLSearchParams(r.query);
    if (this.ns) query.set("ns", this.ns);
    const qs = query.toString();
    const url = this.url + r.path + (qs ? "?" + qs : "");
    for (let attempt = 0; ; attempt++) {
      let err: unknown;
      try {
        return await this.#once(url, r);
      } catch (e) {
        err = e;
      }
      const retryable = attempt < this.#o.retries && (
        (err instanceof KVError && err.status === 429) ||
        (err instanceof KVNetworkError && !err.sent) ||
        (r.retry === "always" && (err instanceof KVNetworkError || (err instanceof KVError && err.status === 503))));
      if (!retryable) throw err;
      let d = backoff(this.#o.backoffBaseMs, this.#o.backoffMaxMs, attempt);
      if (err instanceof KVError && err.retryAfter > 0) d = err.retryAfter;
      await sleep(d);
    }
  }

  async #once(url: string, r: Req): Promise<{ headers: Headers; bytes: Uint8Array; json: any }> {
    const ac = new AbortController();
    const timer = setTimeout(() => ac.abort(new Error(`no answer within ${this.#o.requestTimeoutMs} ms`)), this.#o.requestTimeoutMs);
    let res: Response;
    let bytes: Uint8Array;
    try {
      res = await this.#fetch(url, {
        method: r.method, body: r.body as BodyInit | undefined, signal: ac.signal,
        headers: { ...r.headers, authorization: `Bearer ${this.#token}` },
      });
      bytes = new Uint8Array(await res.arrayBuffer());
    } catch (e) {
      const never = unsent(e);
      throw new KVNetworkError(`kv: request to ${url} failed${never ? " before it was sent" : ""}: ${e instanceof Error ? e.message : e}; check that the store url is reachable from here`, e, !never);
    } finally {
      clearTimeout(timer);
    }
    if (!res.ok) throw errorFrom(res, new TextDecoder().decode(bytes));
    let json: any;
    if (!r.raw) {
      const text = new TextDecoder().decode(bytes);
      try { json = text ? JSON.parse(text) : {}; } catch {
        throw new Error(`kv: the answer from ${url} is not JSON; check that the url points at a Kild key-value store`);
      }
    }
    return { headers: res.headers, bytes, json };
  }
}

function errorFrom(res: Response, text: string): KVError {
  let parsed: any;
  try { parsed = text ? JSON.parse(text) : undefined; } catch { parsed = undefined; }
  if (parsed !== undefined && (typeof parsed !== "object" || parsed === null)) parsed = undefined;
  const ra = res.headers.get("retry-after");
  let retryAfter = 0;
  if (ra) {
    const n = Number(ra);
    retryAfter = Number.isFinite(n) ? n * 1000 : Math.max(0, Date.parse(ra) - Date.now()) || 0;
  }
  return new KVError(
    res.status,
    parsed?.code ?? "",
    parsed?.title ?? (parsed ? "" : res.statusText),
    parsed?.detail ?? (parsed || !text || text.length > 300 ? "" : text.trim()),
    retryAfter,
    parsed?.currentVersion ?? 0,
    typeof parsed?.index === "number" ? parsed.index : -1,
    parsed,
  );
}

async function toError(res: Response): Promise<KVError> {
  let text = "";
  try { text = await res.text(); } catch { /* the problem body is optional */ }
  return errorFrom(res, text);
}

function parseEvent(type: string, id: string, data: string): WatchEvent {
  const ev: WatchEvent = { type: type || "message", key: "", ns: "", version: 0, expiresAt: 0 };
  if (data) {
    let d: any;
    try { d = JSON.parse(data); } catch (e) {
      throw new Fatal(new Error(`kv: a watch event (${ev.type}, id "${id}") is not valid JSON: ${e}; this is a server bug, report it`));
    }
    ev.key = d.key ?? "";
    ev.ns = d.ns ?? "";
    ev.version = d.version ?? 0;
    ev.expiresAt = d.expiresAt || 0;
  }
  if (!ev.version) ev.version = Number(id) || 0;
  return ev;
}

/** Exponential with jitter: half to full of min(max, base * 2^failures). */
function backoff(base: number, max: number, failures: number): number {
  const d = Math.min(max, base * 2 ** failures);
  return d / 2 + Math.random() * (d / 2);
}
function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((res) => {
    if (signal?.aborted) return res();
    const done = () => { clearTimeout(t); signal?.removeEventListener("abort", done); res(); };
    const t = setTimeout(done, ms);
    signal?.addEventListener("abort", done, { once: true });
  });
}
