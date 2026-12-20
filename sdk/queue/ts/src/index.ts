/**
 * Client for a Kild queue (queue data API, D207). Zero dependencies: fetch only, so it runs on Node 18+,
 * Bun, Deno and Workers.
 *
 * ```ts
 * const q = Queue.fromEnv("orders"); // ORDERS_QUEUE_URL + ORDERS_QUEUE_TOKEN
 * await q.publish({ order: 42 }, { group: "customer-7" });
 * const ac = new AbortController();
 * await q.consume(async (m) => { await handle(m.json()); }, { concurrency: 4, signal: ac.signal });
 * ```
 *
 * Delivery is at least once: handlers must be idempotent. All durations are milliseconds.
 */

export type JsonValue = string | number | boolean | null | JsonValue[] | { [k: string]: JsonValue };
/** string is sent as text/plain, bytes as application/octet-stream, anything else as JSON. */
export type Body = string | Uint8Array | ArrayBuffer | JsonValue;

export interface PublishOptions {
  /** Default: application/json for JSON values, text/plain for strings, application/octet-stream for bytes. */
  contentType?: string;
  /** Ordering key: messages of one group are delivered one at a time, in order. */
  group?: string;
  dedupId?: string;
  delayMs?: number;
  maxAttempts?: number;
}
export interface PublishResult { id: string; duplicate: boolean }
export interface OutgoingMessage extends PublishOptions { body: Body }

export interface PullOptions {
  /** 1..100, default 1. */
  max?: number;
  /** Lease length; default: the queue's. */
  visibilityMs?: number;
  /** Long poll, 0..20000, default 0. */
  waitMs?: number;
  signal?: AbortSignal;
}

export type AckResult = "acked" | "gone" | "stale";
export interface NackOptions { delayMs?: number; error?: string }
export interface NackResult { dead: boolean; gone: boolean }
export interface Stats { ready: number; inflight: number; dead: number; delayed: number; oldestReadyMs: number }

export interface QueueOptions {
  /** Custom fetch (tests, proxies). Default: globalThis.fetch. */
  fetch?: typeof fetch;
  /** Timeout of every request except pull. Default 30000. */
  requestTimeoutMs?: number;
  /** Added to waitMs for the HTTP timeout of a pull. Default 10000. */
  pullGraceMs?: number;
}

export interface ConsumeOptions {
  /** Handlers running at once. Default 1. */
  concurrency?: number;
  /** Messages per pull, capped by free slots and 100. Default 10. */
  max?: number;
  /** Long-poll wait per pull. Default 20000; 0 disables long polling. */
  waitMs?: number;
  /** Lease per message, always sent explicitly. Default 30000. */
  visibilityMs?: number;
  /** How often a running handler's lease is extended. Default visibilityMs / 2. */
  extendIntervalMs?: number;
  /** First retry delay after a 5xx or network error; doubles with jitter. Default 500. */
  backoffBaseMs?: number;
  /** Cap of the retry delay. Default 30000. */
  backoffMaxMs?: number;
  /** Pause after an empty pull when waitMs is 0. Default 1000. */
  pollIntervalMs?: number;
  /** The nack error text is cut to this many characters. Default 1000. */
  maxErrorLength?: number;
  /** Stops the loop; running handlers finish and are acked or nacked first. */
  signal?: AbortSignal;
  /** Every non-fatal problem (failed ack, lost lease, retried pull). */
  onError?: (err: unknown) => void;
}

/** A non-2xx answer (application/problem+json). `retryAfter` is in milliseconds, 0 when absent. */
export class QueueError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    public readonly title: string,
    public readonly detail: string,
    public readonly retryAfter: number,
    public readonly body: unknown = undefined,
  ) {
    super(`queue: http ${status}${code ? " " + code : ""}${title ? ": " + title : ""}${detail ? ": " + detail : ""}`);
    this.name = "QueueError";
  }
  /** 409: stale receipt or lapsed lease, the message went to someone else. */
  get stale(): boolean { return this.status === 409; }
}

/** The request never got an answer (DNS, refused, timeout, reset). Retryable. */
export class QueueNetworkError extends Error {
  constructor(message: string, public readonly cause?: unknown) {
    super(message);
    this.name = "QueueNetworkError";
  }
}

export class Message {
  constructor(
    public readonly id: string,
    public readonly receipt: string,
    /** The body bytes: the JSON text for application/json messages, the decoded payload otherwise. */
    public readonly data: Uint8Array,
    public readonly contentType: string,
    public readonly group: string,
    public readonly attempts: number,
    public readonly maxAttempts: number,
    public readonly createdAt: number,
    public readonly visibleUntil: number,
  ) {}
  text(): string { return new TextDecoder().decode(this.data); }
  json<T = unknown>(): T {
    try { return JSON.parse(this.text()) as T; } catch (e) {
      throw new Error(`queue: message ${this.id} is not valid JSON (content type "${this.contentType}"): ${e}`);
    }
  }
}

export type Handler = (message: Message, ctx: { signal: AbortSignal }) => unknown | Promise<unknown>;

/**
 * The variable names fromEnv reads, the rule Connect uses (D272, pinned by sdk/envnames.json): every run of
 * characters other than ASCII letters and digits becomes one "_", the rest is upper-cased, a trailing "_QUEUE"
 * is dropped, and a prefix that starts with a digit or with KILD gets "Q_" in front. "orders" and
 * "orders_queue" give ORDERS_QUEUE_URL and ORDERS_QUEUE_TOKEN; no name gives QUEUE_URL and QUEUE_TOKEN.
 */
export function envNames(name?: string): { url: string; token: string } {
  let p = (name ?? "").replace(/[^A-Za-z0-9]+/g, "_").replace(/^_+|_+$/g, "").toUpperCase();
  if (p === "QUEUE") p = "";
  else if (p.endsWith("_QUEUE")) p = p.slice(0, -6);
  if (/^\d/.test(p) || p === "KILD" || p.startsWith("KILD_")) p = `Q_${p}`;
  const n = (k: string) => (p ? `${p}_QUEUE_${k}` : `QUEUE_${k}`);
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

function encodeBody(body: Body): { bytes: Uint8Array; contentType: string } {
  if (typeof body === "string") return { bytes: enc.encode(body), contentType: "text/plain; charset=utf-8" };
  if (body instanceof Uint8Array) return { bytes: body, contentType: "application/octet-stream" };
  if (body instanceof ArrayBuffer) return { bytes: new Uint8Array(body), contentType: "application/octet-stream" };
  const json = JSON.stringify(body);
  if (json === undefined) throw new Error("queue: the message body cannot be encoded as JSON (undefined or a function); pass a string or bytes to send it as is");
  return { bytes: enc.encode(json), contentType: "application/json" };
}

export class Queue {
  readonly url: string;
  readonly #token: string;
  readonly #fetch: typeof fetch;
  readonly #requestTimeoutMs: number;
  readonly #pullGraceMs: number;

  constructor(url: string, token: string, opts: QueueOptions = {}) {
    url = (url ?? "").trim().replace(/\/+$/, "");
    if (!url) throw new Error("queue: the queue url is empty; pass the value of QUEUE_URL (or <NAME>_QUEUE_URL)");
    if (!(token ?? "").trim()) throw new Error("queue: the queue token is empty; pass the value of QUEUE_TOKEN (or <NAME>_QUEUE_TOKEN)");
    this.url = url;
    this.#token = token.trim();
    this.#fetch = opts.fetch ?? ((...a) => globalThis.fetch(...a));
    this.#requestTimeoutMs = opts.requestTimeoutMs ?? 30_000;
    this.#pullGraceMs = opts.pullGraceMs ?? 10_000;
  }

  /**
   * Build from the variables Kild sets when the canvas connects a service to a queue. `env` defaults to
   * process.env or Deno.env; on Workers pass your bindings.
   */
  static fromEnv(name?: string, opts: QueueOptions = {}, env: Record<string, string | undefined> = defaultEnv()): Queue {
    const n = envNames(name);
    for (const v of [n.url, n.token]) {
      if (!env[v]?.trim()) {
        throw new Error(`queue: the environment variable ${v} is not set; connect this service to the queue on the Kild canvas, then redeploy it so the variable is injected`);
      }
    }
    return new Queue(env[n.url]!, env[n.token]!, opts);
  }

  async publish(body: Body, o: PublishOptions = {}): Promise<PublishResult> {
    const e = encodeBody(body);
    const headers: Record<string, string> = { "content-type": o.contentType ?? e.contentType };
    if (o.group) headers["kild-group"] = o.group;
    if (o.dedupId) headers["kild-dedup-id"] = o.dedupId;
    if (o.delayMs) headers["kild-delay"] = String(Math.round(o.delayMs));
    if (o.maxAttempts) headers["kild-max-attempts"] = String(o.maxAttempts);
    const r = await this.#req("POST", "/messages", e.bytes, headers, this.#requestTimeoutMs);
    return { id: r.id, duplicate: !!r.duplicate };
  }

  /** All or nothing. Results are in input order. */
  async publishBatch(messages: OutgoingMessage[]): Promise<PublishResult[]> {
    if (!messages.length) return [];
    const items = messages.map((m) => {
      const it: Record<string, unknown> = {};
      if (typeof m.body === "string") { it.data = b64encode(enc.encode(m.body)); it.contentType = "text/plain; charset=utf-8"; }
      else if (m.body instanceof Uint8Array || m.body instanceof ArrayBuffer) {
        it.data = b64encode(m.body instanceof Uint8Array ? m.body : new Uint8Array(m.body));
        it.contentType = "application/octet-stream";
      } else it.body = m.body;
      if (m.contentType) it.contentType = m.contentType;
      if (m.group) it.group = m.group;
      if (m.dedupId) it.dedupId = m.dedupId;
      if (m.delayMs) it.delayMs = Math.round(m.delayMs);
      if (m.maxAttempts) it.maxAttempts = m.maxAttempts;
      return it;
    });
    const r = await this.#json("POST", "/batch", { messages: items });
    return (r.ids as string[]).map((id, i) => ({ id, duplicate: !!r.duplicate?.[i] }));
  }

  async pull(o: PullOptions = {}): Promise<Message[]> {
    const req: Record<string, number> = {};
    if (o.max) req.max = o.max;
    if (o.visibilityMs) req.visibilityMs = o.visibilityMs;
    if (o.waitMs) req.waitMs = o.waitMs;
    const r = await this.#json("POST", "/pull", req, (o.waitMs ?? 0) + this.#pullGraceMs, o.signal);
    return (r.messages as any[]).map((w) => {
      const data = "body" in w && w.body !== undefined ? enc.encode(JSON.stringify(w.body)) : w.data ? b64decode(w.data) : new Uint8Array();
      return new Message(w.id, w.receipt, data, w.contentType ?? "", w.group ?? "", w.attempts ?? 0, w.maxAttempts ?? 0, w.createdAt ?? 0, w.visibleUntil ?? 0);
    });
  }

  /** Stale receipts are reported in the results, not thrown. Accepts one receipt or a list. */
  async ack(receipts: string | string[]): Promise<AckResult[]> {
    const list = Array.isArray(receipts) ? receipts : [receipts];
    if (!list.length) return [];
    try {
      return (await this.#json("POST", "/ack", { receipts: list })).results;
    } catch (e) {
      if (e instanceof QueueError && e.status === 409 && Array.isArray((e.body as any)?.results)) return (e.body as any).results;
      throw e;
    }
  }

  /** Throws QueueError (status 409) on a stale receipt. */
  async nack(receipt: string, o: NackOptions = {}): Promise<NackResult> {
    const req: Record<string, unknown> = { receipt };
    if (o.delayMs !== undefined) req.delayMs = Math.round(o.delayMs);
    if (o.error) req.error = o.error;
    const r = await this.#json("POST", "/nack", req);
    return { dead: !!r.dead, gone: !!r.gone };
  }

  /** Returns the new deadline (unix ms). Throws QueueError (status 409) when the lease ran out or is stale. */
  async extend(receipt: string, visibilityMs: number): Promise<number> {
    return (await this.#json("POST", "/extend", { receipt, visibilityMs })).visibleUntil;
  }

  async stats(): Promise<Stats> {
    return this.#req("GET", "", undefined, {}, this.#requestTimeoutMs);
  }

  /**
   * Long-poll and run `handler` for every message with bounded concurrency. Resolves when `signal` aborts
   * (after in-flight handlers are acked or nacked). Rejects only when retrying cannot help: 401/403/404 or
   * another 4xx other than 429.
   */
  async consume(handler: Handler, o: ConsumeOptions = {}): Promise<void> {
    const c = {
      concurrency: Math.max(1, o.concurrency ?? 1),
      max: Math.min(100, o.max ?? 10),
      waitMs: o.waitMs ?? 20_000,
      visibilityMs: o.visibilityMs ?? 30_000,
      backoffBaseMs: o.backoffBaseMs ?? 500,
      backoffMaxMs: o.backoffMaxMs ?? 30_000,
      pollIntervalMs: o.pollIntervalMs ?? 1000,
      maxErrorLength: o.maxErrorLength ?? 1000,
      onError: o.onError ?? (() => {}),
      extendIntervalMs: 0,
    };
    c.extendIntervalMs = o.extendIntervalMs ?? c.visibilityMs / 2;
    const signal = o.signal;
    const aborted = new Promise<void>((res) => {
      if (signal?.aborted) res();
      else signal?.addEventListener("abort", () => res(), { once: true });
    });
    const inflight = new Set<Promise<void>>();
    let failures = 0;
    try {
      while (!signal?.aborted) {
        const free = c.concurrency - inflight.size;
        if (free <= 0) { await Promise.race([...inflight, aborted]); continue; }
        let msgs: Message[];
        try {
          msgs = await this.pull({ max: Math.min(free, c.max), visibilityMs: c.visibilityMs, waitMs: c.waitMs, signal });
        } catch (e) {
          if (signal?.aborted) break;
          if (e instanceof QueueError && e.status !== 429 && e.status < 500) {
            e.message += "; the queue refused the consumer, so retrying will not help: check QUEUE_URL and QUEUE_TOKEN";
            throw e;
          }
          let d = backoff(c.backoffBaseMs, c.backoffMaxMs, failures++);
          if (e instanceof QueueError && e.retryAfter > 0) d = e.retryAfter;
          c.onError(new Error(`queue: pull failed, retrying in ${Math.round(d)} ms: ${e}`, { cause: e }));
          await Promise.race([sleep(d), aborted]);
          continue;
        }
        failures = 0;
        for (const m of msgs) {
          const p: Promise<void> = this.#runOne(handler, m, c).finally(() => inflight.delete(p));
          inflight.add(p);
        }
        if (!msgs.length && c.waitMs <= 0) await Promise.race([sleep(c.pollIntervalMs), aborted]);
      }
    } finally {
      await Promise.allSettled([...inflight]);
    }
  }

  async #runOne(
    handler: Handler,
    m: Message,
    c: { visibilityMs: number; extendIntervalMs: number; maxErrorLength: number; onError: (e: unknown) => void },
  ): Promise<void> {
    const ac = new AbortController();
    let lost = false;
    let extending = false;
    const timer = setInterval(async () => {
      if (extending) return;
      extending = true;
      try { await this.extend(m.receipt, c.visibilityMs); } catch (e) {
        if (e instanceof QueueError && e.stale) { lost = true; clearInterval(timer); ac.abort(); }
        else c.onError(new Error(`queue: extending message ${m.id} failed: ${e}`, { cause: e }));
      } finally { extending = false; }
    }, c.extendIntervalMs);
    let failure: unknown;
    let failed = false;
    try { await handler(m, { signal: ac.signal }); } catch (e) { failed = true; failure = e; } finally { clearInterval(timer); }
    if (lost) {
      c.onError(new Error(`queue: message ${m.id}: the lease ran out while the handler was running, so it was redelivered; not acking`));
      return;
    }
    try {
      if (!failed) {
        const [r] = await this.ack(m.receipt);
        if (r === "stale") c.onError(new Error(`queue: message ${m.id}: the lease ran out before the ack, so it was redelivered`));
      } else {
        const text = (failure instanceof Error ? failure.message : String(failure)).slice(0, c.maxErrorLength);
        await this.nack(m.receipt, { error: text });
      }
    } catch (e) {
      c.onError(new Error(`queue: ${failed ? "nacking" : "acking"} message ${m.id} failed (it will be redelivered when its lease ends): ${e}`, { cause: e }));
    }
  }

  async #json(method: string, path: string, body: unknown, timeoutMs = this.#requestTimeoutMs, signal?: AbortSignal): Promise<any> {
    return this.#req(method, path, enc.encode(JSON.stringify(body)), { "content-type": "application/json" }, timeoutMs, signal);
  }

  async #req(method: string, path: string, body: Uint8Array | undefined, headers: Record<string, string>, timeoutMs: number, signal?: AbortSignal): Promise<any> {
    const ac = new AbortController();
    const timer = setTimeout(() => ac.abort(new Error(`no answer within ${timeoutMs} ms`)), timeoutMs);
    const onAbort = () => ac.abort(signal!.reason);
    if (signal?.aborted) onAbort(); else signal?.addEventListener("abort", onAbort, { once: true });
    let res: Response;
    let text: string;
    try {
      res = await this.#fetch(this.url + path, {
        method, body: body as BodyInit | undefined, signal: ac.signal,
        headers: { ...headers, authorization: `Bearer ${this.#token}`, accept: "application/json" },
      });
      text = await res.text();
    } catch (e) {
      if (signal?.aborted) throw e;
      throw new QueueNetworkError(`queue: request to ${this.url + path} failed: ${e instanceof Error ? e.message : e}; check that the queue url is reachable from here`, e);
    } finally {
      clearTimeout(timer);
      signal?.removeEventListener("abort", onAbort);
    }
    let parsed: any;
    try { parsed = text ? JSON.parse(text) : undefined; } catch { parsed = undefined; }
    if (!res.ok) {
      const ra = res.headers.get("retry-after");
      let retryAfter = 0;
      if (ra) {
        const n = Number(ra);
        retryAfter = Number.isFinite(n) ? n * 1000 : Math.max(0, Date.parse(ra) - Date.now()) || 0;
      }
      throw new QueueError(
        res.status,
        parsed?.code ?? "",
        parsed?.title ?? (parsed ? "" : res.statusText),
        parsed?.detail ?? (parsed || !text || text.length > 300 ? "" : text.trim()),
        retryAfter,
        parsed,
      );
    }
    if (text && parsed === undefined) throw new Error(`queue: the answer from ${this.url + path} is not JSON; check that the url points at a Kild queue`);
    return parsed;
  }
}

/** Exponential with jitter: half to full of min(max, base * 2^failures). */
function backoff(base: number, max: number, failures: number): number {
  const d = Math.min(max, base * 2 ** failures);
  return d / 2 + Math.random() * (d / 2);
}
const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));
