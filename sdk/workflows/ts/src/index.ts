/**
 * Durable workflows for Kild. A workflow is a function of your app. The result of each step is stored by
 * Kild, so after a crash, a deploy or a week of waiting it goes on after the last finished step.
 *
 * ```ts
 * import { serve, workflow } from "@kild/workflows";
 *
 * export const signup = workflow("signup", { on: { event: "user.created" } }, async ({ event, step }) => {
 *   const user = await step.run("create-user", () => db.createUser(event.data));
 *   await step.sleep("wait-a-day", "1d");
 *   const reply = await step.waitForEvent("reply", { event: "mail.replied", match: user.id, timeout: "3d" });
 *   if (!reply) await step.run("remind", ({ key }) => mail.remind(user, { idempotencyKey: key }));
 * });
 *
 * const workflows = serve([signup]); // answers POST /.kild/workflows
 * ```
 *
 * The function runs from its start again after every step, and the steps that are done give their stored result at
 * once. So whatever is not the same every time (the clock, chance, a database, a request) belongs into a step, and
 * a step may run a second time if its answer gets lost: give its `key` to services that know idempotency keys.
 *
 * Zero dependencies. It runs on Node 20+, Bun, Deno and Workers. The protocol:
 * https://github.com/oxums/kild/blob/master/sdk/workflows/PROTOCOL.md
 */

export const VERSION = "0.1.0";
const PROTOCOL = 1;
/** Where Kild asks: mount the handler of `serve` here. */
export const PATH = "/.kild/workflows";
const MARK = "kild-workflows";

// ---- what a workflow gets ----

/** Milliseconds, or "500ms", "30s", "5m", "2h", "1d", "2w" and sums like "1h 30m". */
export type Duration = number | string;

/** Text, or a number that counts as its digits: ids often are numbers. */
export type Key = string | number | bigint;

/** What a value is after it was stored as JSON: a Date is a string, a function is gone. */
export type Stored<T> = T extends { toJSON(...args: any[]): infer J } ? J
  : T extends string | number | boolean | null ? T
  : T extends undefined | void ? undefined
  : T extends (...args: any[]) => unknown ? never
  : T extends readonly unknown[] ? { [K in keyof T]: Stored<T[K]> }
  : T extends object ? { [K in keyof T as T[K] extends (...args: any[]) => unknown ? never : K]: Stored<T[K]> }
  : T;

export interface WorkflowEvent<T = any> {
  id?: string;
  /** "start", "schedule", "queue", "webhook", or the name the event was sent with. */
  name: string;
  data: T;
  match?: string;
  /** Where a message came from. */
  queue?: string;
  /** Of a call of the webhook, with lower-case names and without those that hold a password or the signature. */
  headers?: Record<string, string>;
  at: Date;
}

export interface StepContext {
  /** The same on every try of this step, and no other step has it: an idempotency key for the services you call. */
  key: string;
  /** 1 is the first try. */
  attempt: number;
  /** No try comes after this one. */
  lastTry: boolean;
  /** Aborted when the step's time is over. */
  signal: AbortSignal;
}

export interface RunOptions {
  /** Tries after the first, at most 100. Default: the workflow's, else the setting workflows.step.retries. */
  retries?: number;
  /** How long one try may take. Default: the workflow's, else workflows.step.timeout. */
  timeout?: Duration;
}

/** What an undo function gets. */
export interface UndoContext<T = unknown> extends StepContext {
  /** What the step gave. undefined when `uncertain`. */
  result: T | undefined;
  /** The step failed, or its answer got lost: it may have done all, a part or nothing. Look before you take something back. */
  uncertain: boolean;
  /** Why the run failed. undefined: somebody cancelled it. */
  error?: { name?: string; message: string; code?: string };
}

export interface StepOptions<T = unknown> extends RunOptions {
  /** Takes back what the step did. Kild calls it when the run has failed for good, or was cancelled with undo: for the last step first. It is tried again like a step (workflows.undo.retries), so it has to cope with being called twice: its `key` stays the same. */
  undo?: (context: UndoContext<T>) => unknown;
}

export interface Step {
  /** Runs the function once and stores what it returns. A step that throws is tried again, then it throws a StepError here. */
  run<T>(name: string, fn: (context: StepContext) => T, options?: StepOptions<Stored<Awaited<T>>>): Promise<Stored<Awaited<T>>>;
  /** Waits without using anything: the service may sleep, restart or be deployed meanwhile. */
  sleep(name: string, time: Duration): Promise<void>;
  sleepUntil(name: string, time: Date | string | number): Promise<void>;
  /** Waits for an event sent after this run began. One that came before this step counts too, once. null: it did not come in time. */
  waitForEvent<T = any>(name: string, options: { event: string; match?: Key; timeout?: Duration }): Promise<WorkflowEvent<T> | null>;
  /** Starts another workflow and goes on. */
  start(name: string, workflow: string | Workflow, data?: unknown, options?: { service?: string; key?: Key }): Promise<{ id: string }>;
  /** Starts another workflow, waits for it and gives its result. Throws a StepError if it fails. */
  call<T = any>(name: string, workflow: string | Workflow, data?: unknown, options?: { service?: string }): Promise<T>;
  /** Sends an event, exactly once. */
  send(name: string, event: string, data?: unknown, options?: { match?: Key; id?: Key }): Promise<{ id: string }>;
}

export interface WorkflowContext<T = any> {
  event: WorkflowEvent<T>;
  step: Step;
  run: { id: string; startedAt: Date; parent?: string };
}

/** A message of the queue is `event.data`, and so is the body of a call of the webhook. */
export type Trigger = { event: string } | { cron: string; timezone?: string } | { queue: string } | { webhook: WebhookCheck };

/** How a call is checked. github, stripe, standard (Standard Webhooks, Svix): by its signature. secret: it has the secret in a header. open: not at all, so anyone with the address can start the workflow. */
export type WebhookCheck = "github" | "stripe" | "standard" | "secret" | "open";

export interface WorkflowOptions extends RunOptions {
  /** What starts it, besides `start` and the Run button. */
  on?: Trigger | Trigger[];
  /** How many of its runs are worked on at once. A run that sleeps or waits for something else does not count. */
  limit?: Limit;
  /** How many of its runs begin in a time. */
  rate?: Rate;
}

/** Counted for each value of something in the event, like "event.data.customer". Without it: all runs together. */
type Per = "event.name" | "event.match" | "event.data" | `event.data.${string}`;

export interface Limit {
  /** Runs at once, for each value of `per`. */
  atOnce?: number;
  /** Runs at once over all values of `per`, which take turns. */
  total?: number;
  per?: Per;
  /** wait: for its turn. replace: the oldest run is cancelled for the new one. drop: the new one is cancelled. The last two count a run until it is over. */
  whenFull?: "wait" | "replace" | "drop";
}

export interface Rate {
  starts: number;
  /** In this time: "1m", "1h". */
  every: Duration;
  per?: Per;
  whenFull?: "wait" | "drop";
}

export interface Workflow<T = any> {
  readonly name: string;
  readonly options: WorkflowOptions;
  readonly fn: (context: WorkflowContext<T>) => unknown;
}

export function workflow<T = any>(name: string, fn: (context: WorkflowContext<T>) => unknown): Workflow<T>;
export function workflow<T = any>(name: string, options: WorkflowOptions, fn: (context: WorkflowContext<T>) => unknown): Workflow<T>;
export function workflow<T>(name: string, a: WorkflowOptions | Workflow<T>["fn"], b?: Workflow<T>["fn"]): Workflow<T> {
  const [options, fn] = typeof a === "function" ? [{}, a] : [a, b];
  if (!/^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$/.test(name)) throw new TypeError(`"${name}" is no usable name for a workflow: letters, digits, dots, dashes and underscores, at most 100`);
  if (typeof fn !== "function") throw new TypeError(`The workflow "${name}" has no function: workflow("${name}", async ({ event, step }) => { … })`);
  const flow = { name, options, fn };
  for (const on of describe(flow).on ?? []) { // a mistake shows when the app starts
    const { event, cron, timezone = "", queue, webhook } = on as any;
    const kinds = [event, cron, queue, webhook].filter((v) => v !== undefined);
    if (typeof timezone !== "string" || kinds.length !== 1 || typeof kinds[0] !== "string") throw new TypeError(`The workflow "${name}" has a trigger that is neither { event: "…" }, { cron: "…", timezone: "…" }, { queue: "…" } nor { webhook: "…" }`);
    if (webhook !== undefined && !["github", "stripe", "standard", "secret", "open"].includes(webhook)) throw new TypeError(`The workflow "${name}" has a webhook that is checked as "${webhook}", and it can be "github", "stripe", "standard", "secret" or "open"`);
  }
  checkLimits(name, options);
  return flow;
}

/** Kild checks them too. Here a mistake shows when the app starts. */
function checkLimits(name: string, { limit: most, rate }: WorkflowOptions) {
  const no = (why: string) => { throw new TypeError(`The workflow "${name}" ${why}`); };
  const whole = (n: unknown) => Number.isInteger(n) && (n as number) > 0 && (n as number) <= 1e6;
  for (const per of [most?.per, rate?.per]) {
    if (per !== undefined && !/^event\.(name|match|data(\.[\p{L}\p{N}_$-]{1,100}){0,10})$/u.test(per)) no(`counts per ${show(per)}. Write where the value is in the event, like "event.data.customer"`);
  }
  if (most) {
    if ([most.atOnce, most.total].some((n) => n !== undefined && !whole(n)) || (most.atOnce === undefined && most.total === undefined)) no("has a limit without a number: { atOnce: 10 } or { total: 50 }, from 1 to 1000000");
    if (![undefined, "wait", "replace", "drop"].includes(most.whenFull)) no(`has a limit with whenFull: ${show(most.whenFull)}, and it can be "wait", "replace" or "drop"`);
    if (most.total !== undefined && most.whenFull !== undefined && most.whenFull !== "wait") no('has a limit with a total, which only goes with whenFull: "wait"');
  }
  if (rate) {
    if (!whole(rate.starts)) no('has a rate without a number: { starts: 100, every: "1h" }, from 1 to 1000000');
    if (ms(rate.every) < 1000 || ms(rate.every) > 30 * 864e5) no(`has a rate for ${show(rate.every)}, and it can be from "1s" to "30d"`);
    if (![undefined, "wait", "drop"].includes(rate.whenFull)) no(`has a rate with whenFull: ${show(rate.whenFull)}, and it can be "wait" or "drop"`);
  }
}

// ---- errors ----

/** Throw it in a step or a workflow when trying again does not help. */
export class NoRetryError extends Error {
  override name = "NoRetryError";
}

/** Throw it to say when to try again. */
export class RetryAfterError extends Error {
  override name = "RetryAfterError";
  readonly after: number;
  constructor(message: string, after: Duration, options?: ErrorOptions) {
    super(message, options);
    this.after = ms(after);
  }
}

/** What a step throws in the workflow after its last try. `cause` has the name, message, code and stack of the error. */
export class StepError extends Error {
  override name = "StepError";
  readonly step: string;
  readonly code?: string;
  constructor(step: string, error: WireError) {
    super(error.message, { cause: Object.assign(new Error(error.message), { name: error.name ?? "Error", code: error.code, stack: error.stack }) });
    this.step = step;
    this.code = error.code;
  }
}

/** `start` or `send` was refused by Kild. */
export class WorkflowError extends Error {
  override name = "WorkflowError";
  readonly status: number;
  readonly code: string;
  constructor(message: string, status: number, code = "") {
    super(message);
    this.status = status;
    this.code = code;
  }
}

interface WireError { name?: string; message: string; code?: string; stack?: string; step?: string }

/** Only these fields: others of an error may hold a request with its passwords. */
function wireError(e: any): WireError {
  const from = e instanceof StepError ? e.cause as any : e;
  const known = from !== null && typeof from === "object";
  const text = (v: unknown) => (typeof v === "string" || typeof v === "number" ? String(v).slice(0, 65536) : "");
  return {
    name: (known && text(from.name)) || undefined,
    message: (known ? text(from.message) || text(from.name) : typeof from === "symbol" || typeof from === "function" ? "" : text(`${from ?? ""}`)) || "The code threw something without a message",
    code: (known && text(from.code)) || undefined,
    stack: (known && text(from.stack)) || undefined,
    step: stepError(e)?.step,
  };
}

/** The step whose failure an error is about, also when the code wrapped it or Promise.any put several into one. */
function stepError(e: any): StepError | undefined {
  for (let i = 0; i < 10 && e; i++, e = e instanceof AggregateError ? e.errors[0] : e.cause) if (e instanceof StepError) return e;
}

const isFinal = (e: any) => e instanceof NoRetryError || e?.name === "NoRetryError";
const retryAfter = (e: any) => (e?.name === "RetryAfterError" && e.after >= 0 ? { retryAfterMs: Math.min(Math.round(e.after), Number.MAX_SAFE_INTEGER) } : {});

const UNITS: Record<string, number> = { ms: 1, s: 1e3, m: 6e4, h: 36e5, d: 864e5, w: 6048e5 };

function ms(time: Duration): number {
  let sum = typeof time === "number" ? time : NaN;
  if (typeof time === "string" && /^(\s*\d+(\.\d+)?\s*(ms|[smhdw]))+\s*$/.test(time)) {
    sum = 0;
    for (const [, n, unit] of time.matchAll(/(\d+(?:\.\d+)?)\s*(ms|[smhdw])/g)) sum += Number(n) * UNITS[unit!]!;
  }
  if (sum >= 0 && sum <= Number.MAX_SAFE_INTEGER) return Math.round(sum);
  throw new NoRetryError(`${show(time)} is no length of time. Write milliseconds, or "30s", "5m", "2h", "1d"`);
}

/** The time for a step or a wait. Kild takes 0 for "none was given". */
const limit = (time: Duration | undefined) => (time === undefined ? undefined : Math.max(1, ms(time)));

/** How often to try again. */
function tries(n: number | undefined): number | undefined {
  if (n === undefined || (Number.isInteger(n) && n >= 0) || n === Infinity) return n && Math.min(n, 100);
  throw new NoRetryError(`retries is ${show(n)}, and has to be a whole number from 0 to 100`);
}

const show = (v: unknown) => (typeof v === "string" ? JSON.stringify(v) : typeof v === "object" ? "an object" : typeof v === "function" ? "a function" : String(v));

/** What Kild compares as text. Empty would mean that there is none, and then a wait hears every event. */
function text(v: unknown, what: string): string | undefined {
  if (v === undefined) return undefined;
  if ((typeof v === "string" && v !== "") || typeof v === "bigint" || Number.isFinite(v)) return String(v);
  throw new NoRetryError(`${what} is ${v === null ? "null" : v === "" ? "empty" : show(v)}, and has to be text or a number`);
}

/** A name in the code. */
function word(v: unknown, what: string): string {
  if (typeof v === "string" && v !== "") return v;
  throw new NoRetryError(`${what} is ${v === "" ? "empty" : show(v)}, and has to be a text`);
}

// ---- where the code is, for start() and send() in a step ----

interface Scope { run: string; step?: string }
interface Storage { run<T>(scope: Scope, fn: () => T): T; getStore(): Scope | undefined }
let scopes: Storage | null | undefined;

/** AsyncLocalStorage where there is one. Asked for without an import, which would break bundles for the browser and for Workers. */
async function findScopes(): Promise<void> {
  if (scopes !== undefined) return;
  const g = globalThis as any, name = "node:async_hooks";
  try {
    const Als = g.AsyncLocalStorage ?? g.process?.getBuiltinModule?.(name)?.AsyncLocalStorage ?? (await import(/* @vite-ignore */ /* webpackIgnore: true */ name)).AsyncLocalStorage;
    scopes = new Als() as Storage;
  } catch {
    scopes = null; // Kild does not know then which run a start() or a send() comes from
  }
}
const within = <T>(scope: Scope, fn: () => T): T => (scopes ? scopes.run(scope, fn) : fn());

// ---- the protocol ----

interface StoredStep { position: number; id: string; kind: string; state: "open" | "done" | "failed"; seq?: number; result?: unknown; error?: WireError }

interface Ask {
  protocol: number;
  type: "describe" | "run" | "step" | "undo";
  validMs: number;
  workflow: string;
  run: { id: string; startedAt: string; parent?: string; retriedAt?: string };
  event: { id?: string; name: string; data: unknown; match?: string; at: string };
  step?: string;
  asked?: number;
  undo?: { result?: unknown; uncertain?: boolean; error?: WireError };
  steps?: StoredStep[];
  announce?: boolean;
  attempt: number;
  retries?: number;
  timeoutMs: number;
  patienceMs: number;
  beatMs: number;
  nameMs?: number;
  maxBytes: number;
}

/** A step of an answer. `json` is its result, written already. */
interface Named { id: string; kind: string; state: "new" | "done" | "failed"; json?: string; [more: string]: unknown }
interface Answer { status: number; steps?: Named[]; json?: string; [more: string]: unknown }

function encode({ steps, json, ...rest }: Answer): string {
  const put = (o: object, key: string, value?: string) => {
    const s = JSON.stringify(o);
    return value === undefined ? s : `${s.slice(0, -1)}${s.length > 2 ? "," : ""}"${key}":${value}}`;
  };
  const list = steps && `[${steps.map(({ json, ...step }) => put(step, "result", json)).join(",")}]`;
  const head = put(rest, "result", json);
  return list === undefined ? head : `${head.slice(0, -1)},"steps":${list}}`;
}

const bytes = (s: string) => new TextEncoder().encode(s);
const size = (n: number) => (n >= 1 << 20 ? `${+(n / (1 << 20)).toFixed(1)} MiB` : n >= 1024 ? `${+(n / 1024).toFixed(1)} KiB` : `${n} bytes`);

class NoJSON extends Error {}

/** JSON.stringify writes null for NaN, and bytes as an object with a number for each. Nobody wants to find that out a week later. */
function strict(this: any, key: string, v: unknown): unknown {
  if (typeof v === "number" && !Number.isFinite(v)) throw new NoJSON("a number that JSON does not know: NaN or Infinity. Give null or a text instead");
  // A smaller one is refused by JSON.stringify itself: it would come back as a number.
  if (typeof v === "bigint" && BigInt(Number(v)) !== v) throw new NoJSON(`the whole number ${String(v).slice(0, 40)}, which readers of JSON round, because it is beyond 2^53. Write it as text`);
  const raw = this[key]; // a Buffer has a toJSON, which ran already
  if (ArrayBuffer.isView(raw) || raw instanceof ArrayBuffer) throw new NoJSON("bytes, which JSON does not know. Write them as base64 text, or store them in a bucket and use the name");
  return v;
}

/** Writes a value for Kild. What cannot be written fails for good: the code ran, and would only run again. */
function json(value: unknown, what: string, max: number): string | undefined {
  let s: string | undefined;
  try {
    s = JSON.stringify(value, strict);
  } catch (e) {
    if (e instanceof NoJSON) throw new NoRetryError(`${what} has ${e.message}`);
    throw new NoRetryError(`${what} cannot be stored as JSON: ${(e as Error).message}`);
  }
  if (s && s.length * 3 > max) {
    const n = bytes(s).length;
    if (n > max) throw new NoRetryError(`${what} has ${size(n)}, and ${size(max)} is the most (workflows.step.max_result). Store the data in a bucket and use its name`);
  }
  return s;
}

/** After everything that can run now has run. */
const soon: (fn: () => void) => void = (globalThis as any).setImmediate ?? ((fn) => setTimeout(fn, 0)); // Workers and browsers have only the second
const rest = () => new Promise<void>((done) => soon(done));

/** A promise that knows whether anybody waits for it. */
class StepPromise<T> extends Promise<T> {
  wanted = false;
  static override get [Symbol.species]() { return Promise; }
  override then<A = T, B = never>(ok?: ((value: T) => A | PromiseLike<A>) | null, no?: ((reason: any) => B | PromiseLike<B>) | null): Promise<A | B> {
    this.wanted = true;
    return super.then(ok, no);
  }
}

interface Wanted { id: string; kind: string; wire: Record<string, unknown>; fn?: (c: StepContext) => unknown; undo?: (c: UndoContext<any>) => unknown; promise: StepPromise<any>; ok(value: unknown): void; no(error: unknown): void }

/** One pass through a workflow's function with the results there are. */
class Play {
  readonly asked = new Map<string, Wanted>();
  readonly fresh: Wanted[] = [];
  readonly stored: Map<string, StoredStep>;
  /** `seq` of the last result that was handed out, and of the last one there is. */
  seen = 0;
  private readonly last: number;
  private readonly flow: Workflow;
  private readonly req: Ask;
  private readonly counts = new Map<string, number>();
  private wake?: () => void;
  /** The step that is done right away, so that Kild can show it while it runs. */
  doing?: string;
  undoes?: true;
  moves = 0;
  over = false;

  constructor(flow: Workflow, req: Ask) {
    this.flow = flow;
    this.req = req;
    this.stored = new Map((req.steps ?? []).map((s) => [s.id, s]));
    this.last = (req.steps ?? []).reduce((n, s) => Math.max(n, s.seq ?? 0), 0);
  }

  moved = () => {
    this.moves++;
    this.wake?.();
  };

  /** Waits for the function to do something, at most this long. */
  async move(time: number): Promise<void> {
    if (time <= 0) return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    await new Promise<void>((done) => {
      this.wake = done;
      timer = setTimeout(done, Math.min(time, 2 ** 31 - 1));
    });
    clearTimeout(timer);
    this.wake = undefined;
  }

  private ask(kind: string, name: string, wire: Record<string, unknown>, fn?: Wanted["fn"], undo?: Wanted["undo"]): Promise<any> {
    const inside = scopes?.getStore()?.step;
    if (inside !== undefined) throw new NoRetryError(`step "${name}" was asked for inside of step "${inside}". Steps cannot be nested: call it in the workflow, before or after that step`);
    if (typeof name !== "string" || name === "" || [...name].length > 200) throw new NoRetryError("a step needs a name of 1 to 200 characters as its first argument");
    if (/\p{Surrogate}/u.test(name)) throw new NoRetryError(`the step name "${name}" was cut in the middle of a character`);
    if (name.includes("#")) throw new NoRetryError(`the step name "${name}" has a #, which Kild uses to count steps of the same name`);
    const n = (this.counts.get(name) ?? 0) + 1;
    this.counts.set(name, n);
    const id = n === 1 ? name : `${name}#${n}`;
    let ok!: Wanted["ok"], no!: Wanted["no"];
    const promise = new StepPromise<any>((a, b) => { ok = a; no = b; });
    const w: Wanted = { id, kind, wire: this.seen < this.last ? { ...wire, seen: this.seen } : wire, fn, undo, promise, ok, no };
    Promise.prototype.then.call(promise, undefined, () => {}); // an error nobody waits for does not end the process
    if (this.over) {
      if (!this.stored.has(id)) late(this.flow.name, id);
      return promise; // Kild has its answer, and asks again
    }
    this.asked.set(id, w);
    if (!this.stored.has(id)) this.fresh.push(w);
    this.moved();
    return promise;
  }

  /** Gives a step the result that is stored. */
  give(s: StoredStep, w: Wanted): void {
    if (s.state === "failed") return w.no(new StepError(s.id, s.error ?? { message: "The step failed" }));
    w.ok(s.kind === "wait" ? (s.result ? { ...(s.result as object), at: new Date((s.result as any).at) } : null) : s.kind === "sleep" ? undefined : s.result);
  }

  readonly step: Step = {
    run: (name, fn, options = {}) => {
      if (typeof fn !== "function") throw new NoRetryError(`step.run("${name}") needs a function: step.run("${name}", () => …)`);
      const { undo } = options;
      if (undo !== undefined && typeof undo !== "function") throw new NoRetryError(`the undo of step.run("${name}") is ${show(undo)}, and has to be a function: { undo: ({ result }) => … }`);
      return this.ask("run", name, { retries: tries(options.retries), timeoutMs: limit(options.timeout), undo: undo && true }, fn, undo);
    },
    sleep: (name, time) => this.ask("sleep", name, { ms: ms(time) }),
    sleepUntil: (name, time) => {
      const until = new Date(time);
      if (!(until.getUTCFullYear() >= 0 && until.getUTCFullYear() <= 9999)) throw new NoRetryError(`step.sleepUntil("${name}"): ${time instanceof Date ? "that" : show(time)} is no date before the year 10000`);
      return this.ask("sleep", name, { until: until.toISOString() });
    },
    waitForEvent: (name, { event, match, timeout }) => this.ask("wait", name, { event: word(event, "the event"), match: text(match, "match"), timeoutMs: limit(timeout) }),
    start: (name, to, data, { service, key } = {}) => this.ask("start", name, { ...whom(to, service), key: text(key, "key"), json: this.data(name, data) }),
    call: (name, to, data, { service } = {}) => this.ask("call", name, { ...whom(to, service), json: this.data(name, data) }),
    send: (name, event, data, { match, id } = {}) => this.ask("send", name, { event: word(event, "the event"), match: text(match, "match"), key: text(id, "id"), json: this.data(name, data) }),
  };

  private data(name: string, data: unknown): string | undefined {
    return json(data, `The data of step "${name}"`, this.req.maxBytes);
  }
}

const whom = (to: string | Workflow, service?: string) => ({ workflow: word((to as Workflow | undefined)?.name ?? to, "the workflow"), service: service === undefined ? undefined : word(service, "service") });

const warned = new Set<string>();
function late(flow: string, id: string): void {
  if (warned.has(flow) || warned.size > 1000) return;
  warned.add(flow);
  console.warn(`[kild] Step "${id}" of the workflow "${flow}" was asked for after the workflow had answered, so it only begins when something else of the run is done. Something between its steps takes time: put that into a step.`);
}

/** How long other branches get to name a step, when nothing would ask them again for long. */
const GRACE = 10;

/** Behind the id of a step: the step that takes it back. */
const UNDO = "#undo";

async function play(p: Play, flow: Workflow, req: Ask): Promise<Answer> {
  let end: { value: unknown } | { error: unknown } | undefined;
  const context: WorkflowContext = {
    event: { ...req.event, at: new Date(req.event.at) },
    run: { id: req.run.id, startedAt: new Date(req.run.startedAt), parent: req.run.parent }, // what stays the same on every pass
    step: p.step,
  };
  within({ run: req.run.id }, async () => flow.fn(context)).then(
    (value) => { end = { value }; p.moved(); },
    (error) => { end = { error }; p.moved(); },
  );
  const steps = [...p.stored.values()];
  const finished = steps.filter((s) => s.seq).sort((a, b) => a.seq! - b.seq!);
  const until = Date.now() + req.timeoutMs;
  // The step that this request is about: the function runs as far as there.
  const aim = req.type === "undo" ? req.step!.slice(0, -UNDO.length) : req.step;
  let given = 0, seen = -1, last = Date.now(), waited = false;
  try {
    for (;;) {
      if (p.moves !== seen) {
        seen = p.moves;
        last = Date.now();
        await rest();
        continue; // until it has come to rest
      }
      const target = aim === undefined ? undefined : p.asked.get(aim);
      if (target && target.kind !== "run") return mismatch(p, p.stored.get(target.id)!, target);
      if (target && req.type === "undo") return { status: 206, steps: [await takeBack(target, req, until - Date.now())] };
      if (target) return { status: 206, steps: [await work(target, req, until - Date.now())] };
      if (end) break;
      // The results in the order in which the steps finished, one after the other: so branches that run side by
      // side meet their results, and name new steps, in the same order every time.
      const next = finished[given];
      const w = next && p.asked.get(next.id);
      if (next && w) {
        if (next.kind !== w.kind) return mismatch(p, next, w);
        given++;
        p.seen = next.seq!;
        p.give(next, w);
        seen = -1;
        continue;
      }
      const missing = next ?? steps.find((s) => !p.asked.has(s.id) || p.asked.get(s.id)!.kind !== s.kind);
      const open = steps.filter((s) => s.state === "open" && p.asked.has(s.id));
      if (!missing && req.step === undefined && (p.fresh.length || open.length)) {
        if (!waited && ![...p.fresh, ...open].some((s) => s.kind === "run")) { // nothing that would soon bring the next request
          waited = true;
          await p.move(GRACE);
          continue;
        }
        return await name(p, req, open.length > 0, until);
      }
      // Something the function did before does not come. As long as it waits for nothing of Kild's, it is busy
      // with something else, and has the whole time for it.
      const stuck = p.fresh.length > 0 || open.length > 0;
      if (stuck && Date.now() - last >= req.patienceMs) return mismatch(p, missing ?? steps.find((s) => s.id === aim)!, missing && p.asked.get(missing.id));
      if (Date.now() >= until) {
        const e = new Error(`The code between the steps took longer than ${req.timeoutMs / 1000} s, or waits for something that never comes. Put what takes time into a step`);
        return { status: 500, error: { name: "TimeoutError", message: e.message } };
      }
      await p.move(Math.min(until - Date.now(), stuck ? req.patienceMs - (Date.now() - last) : Infinity));
    }
    if ("error" in end) return failure(end.error);
    const missing = steps.find((s) => !p.asked.has(s.id));
    if (missing) return mismatch(p, missing);
    if (req.step !== undefined) return mismatch(p, steps.find((s) => s.id === aim)!);
    // Steps nobody waits for: the code forgot an await. They are done all the same.
    const left = [...p.asked.values()].filter((w) => !w.promise.wanted);
    if (p.fresh.some((f) => left.includes(f))) return { status: 206, steps: p.fresh.filter((f) => left.includes(f)).map(named) };
    if (left.some((w) => w.kind === "run" && p.stored.get(w.id)?.state === "open")) return { status: 206 };
    return { status: 200, json: json(end.value, `The result of the workflow "${flow.name}"`, req.maxBytes) };
  } catch (e) {
    return failure(e);
  } finally {
    p.over = true;
  }
}

function failure(e: any): Answer {
  return { status: isFinal(e) || stepError(e) ? 422 : 500, error: wireError(e), ...retryAfter(e) };
}

function mismatch(p: Play, was: StoredStep, is?: Wanted): Answer {
  const other = is ?? p.fresh[0];
  const kinds = other?.id === was.id;
  const label = (id: string, kind: string) => (kinds ? `${id} (${kind})` : id);
  return { status: 409, mismatch: { position: was.position, was: label(was.id, was.kind), is: other && label(other.id, other.kind) } };
}

const named = (w: Wanted): Named => {
  const { json, ...wire } = w.wire;
  const step = { id: w.id, kind: w.kind, state: "new" as const, ...wire };
  return json === undefined ? step : { ...step, data: new Raw(json as string) };
};

/** JSON that is written already. */
class Raw {
  private readonly s: string;
  constructor(s: string) { this.s = s; }
  toJSON() { return JSON.parse(this.s); }
}

/** Names the new steps. A single one that nothing runs beside is done right away. */
async function name(p: Play, req: Ask, open: boolean, until: number): Promise<Answer> {
  const [one] = p.fresh;
  const time = one?.wire.timeoutMs as number | undefined;
  const now = one?.kind === "run" && p.fresh.length === 1 && !open && !req.announce && (time === undefined || time <= until - Date.now());
  if (now) [p.doing, p.undoes] = [one.id, one.wire.undo as true | undefined];
  const done = now ? await work(one, req, time ?? until - Date.now()) : undefined;
  // Kild reads a limited answer. What does not fit is named the next time.
  const steps: Named[] = [];
  let room = req.maxBytes * 2;
  for (const w of p.fresh) {
    if (steps.length && room <= 0) break;
    const s = w === one && done ? { ...named(w), ...done } : named(w);
    room -= (w.wire.json as string | undefined)?.length ?? 0;
    steps.push(s);
  }
  return { status: 206, steps };
}

// ---- doing a step ----

interface Memo { promise: Promise<Named>; done?: Named; size: number; at: number; asked?: number; retriedAt?: string }
/** Steps that run, and results Kild may not have yet. If Kild restarts or an answer gets lost, it asks again and the step does not run twice. */
const memory = new Map<string, Memo>();
const KEEP = { time: 10 * 60_000, bytes: 16 << 20, count: 1000 };

function forget(req: Ask): void {
  for (const s of req.steps ?? []) if (s.state !== "open") memory.delete(`${req.run.id}/${s.id}`);
  let count = 0, sum = 0;
  for (const m of memory.values()) if (m.done) { count++; sum += m.size; }
  for (const [key, m] of memory) { // the oldest first
    if (!m.done || (count <= KEEP.count && sum <= KEEP.bytes && Date.now() - m.at < KEEP.time)) continue;
    memory.delete(key);
    count--;
    sum -= m.size;
  }
}

async function work(w: Wanted, req: Ask, time: number): Promise<Named> {
  const key = `${req.run.id}/${w.id}`;
  const have = memory.get(key);
  // Retry takes steps back, and then what is known of one with this name is over. Kild says when it asked for the
  // step, unless that was done right away in a request of the function: then only the time of the last Retry tells.
  if (have && (have.asked === undefined ? have.retriedAt === req.run.retriedAt : have.asked === req.asked)) return have.promise;
  const m: Memo = { promise: run(w, req, key, Math.max(time, 1)), size: 0, at: Date.now(), asked: req.asked, retriedAt: req.run.retriedAt };
  memory.set(key, m);
  const done = await m.promise;
  if (done.state === "done") Object.assign(m, { done, size: done.json?.length ?? 0, at: Date.now() });
  else if (memory.get(key) === m) memory.delete(key); // the next try runs it again
  return done;
}

/** Undoes a step. If it still runs in this process, it gets to its end first, and then it is known what it did. */
async function takeBack(w: Wanted, req: Ask, time: number): Promise<Named> {
  const id = w.id + UNDO, { undo } = w;
  let { result, uncertain = false, error } = req.undo ?? {};
  if (!undo) return { id, kind: "undo", state: "failed", final: true, error: { message: `The code of this version has no undo for step "${w.id}"` } };
  const until = Date.now() + time;
  const first = uncertain ? await memory.get(`${req.run.id}/${w.id}`)?.promise : undefined; // it ends by itself, at the latest after its time
  if (first?.state === "done") [result, uncertain] = [first.json === undefined ? undefined : JSON.parse(first.json), false];
  const fn = async (c: StepContext) => void (await undo({ ...c, result, uncertain, error })); // what it returns may be anything
  return { ...(await work({ ...w, id, fn, wire: {} }, req, until - Date.now())), kind: "undo", json: undefined };
}

async function run(w: Wanted, req: Ask, key: string, time: number): Promise<Named> {
  const abort = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const attempt = req.step === undefined ? 1 : req.attempt;
  const retries = (w.wire.retries as number | undefined) ?? req.retries ?? 0;
  try {
    const job = within({ run: req.run.id, step: w.id }, async () => w.fn!({ key, attempt, lastTry: attempt > retries, signal: abort.signal }));
    job.catch(() => {}); // it may still fail after its time is over
    const value = await Promise.race([job, new Promise<never>((_, no) => {
      timer = setTimeout(() => {
        const e = Object.assign(new Error(`The step took longer than ${+(time / 1000).toFixed(1)} s (workflows.step.timeout, or timeout in the code)`), { name: "TimeoutError" });
        abort.abort(e);
        no(e);
      }, Math.min(time, 2 ** 31 - 1));
    })]);
    return { id: w.id, kind: "run", state: "done", json: json(value, `The result of step "${w.id}"`, req.maxBytes) };
  } catch (e) {
    return { id: w.id, kind: "run", state: "failed", error: wireError(e), final: isFinal(e) || undefined, ...retryAfter(e) };
  } finally {
    clearTimeout(timer);
  }
}

// ---- the handler ----

/** Enough of Node's request and response, so that this package needs no types of Node. */
export interface NodeRequest { method?: string; url?: string; originalUrl?: string; headers: Record<string, string | string[] | undefined>; body?: unknown; rawBody?: unknown; readableEnded?: boolean }
export interface NodeResponse { writeHead(status: number, headers: Record<string, string>): unknown; write(chunk: string): unknown; end(chunk?: string): unknown }

export interface Handler {
  /** Bun, Deno, Workers, Hono, Next.js route handlers, Kild functions. */
  (request: Request, env?: unknown): Promise<Response>;
  /** Node's http, Express, Connect. Requests for another path go to `next`. */
  (req: NodeRequest, res: NodeResponse, next?: (error?: unknown) => void): Promise<void>;
}

export interface ServeOptions {
  /** Default: the variable KILD_WORKFLOW_KEY, which Kild sets when Workflows is on for the service. */
  key?: string;
}

/** An answer on its way. `beat` 0: it is there at once. */
interface Pending { answer: Promise<Written>; beat: number; wait: number; play?: Play }
interface Written { status: number; body: string }

/** An answer as it is sent. One that cannot be written fails the run, and not the process. */
function written(a: Answer): Written {
  try {
    return { status: a.status, body: encode(a) };
  } catch (e) {
    return { status: 422, body: encode({ status: 422, error: { name: "NoRetryError", message: `The answer cannot be written as JSON: ${(e as Error).message}` } }) };
  }
}

/** Answers Kild's requests for these workflows. Mount it at POST /.kild/workflows, before anything that reads the body. */
export function serve(workflows: Workflow[], options: ServeOptions = {}): Handler {
  const flows = new Map<string, Workflow>();
  for (const w of workflows) {
    if (flows.has(w.name)) throw new TypeError(`Two workflows are named "${w.name}". Give one of them another name`);
    flows.set(w.name, w);
  }
  const say = (a: Answer): Pending => ({ answer: Promise.resolve(written(a)), beat: 0, wait: 0 });
  const answer = async (headers: (name: string) => string | undefined, body: () => Promise<Uint8Array>): Promise<Pending> => {
    const no = (status: number, code: string, message: string) => say({ status, error: { code, message } });
    const key = options.key ?? env("KILD_WORKFLOW_KEY");
    if (!key) return no(401, "no_key", "KILD_WORKFLOW_KEY is not set");
    const [id, time, signature] = [headers("webhook-id"), headers("webhook-timestamp"), headers("webhook-signature")];
    if (!id || !time || !signature) return no(401, "signature", "the request is not signed");
    let raw: Uint8Array;
    try {
      raw = await body();
    } catch (e) {
      return no(401, "body", (e as Error).message);
    }
    if (!(await verify(key, id, time, raw, signature))) return no(401, "signature", "the signature does not fit the request");
    const req = JSON.parse(new TextDecoder().decode(raw)) as Ask;
    const age = Date.now() - Number(time) * 1000;
    if (!(Math.abs(age) <= req.validMs)) return no(401, "too_old", `it was signed at ${new Date(Number(time) * 1000).toISOString()}, and here it is ${new Date().toISOString()}`);
    if (req.protocol !== PROTOCOL) return no(400, "protocol", `Kild asked in version ${req.protocol} of the protocol, and @kild/workflows ${VERSION} speaks version ${PROTOCOL}.`);
    if (req.type === "describe") return say({ status: 200, sdk: `ts/${VERSION}`, workflows: workflows.map(describe) });
    const flow = flows.get(req.workflow);
    if (!flow) return say({ status: 404, workflows: workflows.map(({ name }) => ({ name })) });
    await findScopes();
    forget(req);
    const p = new Play(flow, req);
    return { answer: play(p, flow, req).catch(failure).then(written), beat: req.beatMs, wait: Math.min(req.nameMs ?? req.beatMs, req.beatMs), play: p };
  };

  /** What is sent while the answer is not there: which step runs, once, and then a space now and then. */
  const signs = (p?: Play) => {
    let named = false;
    return () => {
      if (named || p?.doing === undefined) return " ";
      named = true;
      return `${JSON.stringify({ doing: p.doing, undo: p.undoes })}\n`;
    };
  };

  const web = async (request: Request, bindings?: unknown): Promise<Response> => {
    bind(bindings);
    if (request.method !== "POST" || (new URL(request.url).pathname !== PATH && !request.headers.get("webhook-signature"))) return new Response(`Kild asks for workflows with signed POST requests to ${PATH}.\n`, { status: request.method === "POST" ? 404 : 405 });
    const a = await answer((n) => request.headers.get(n) ?? undefined, async () => {
      if (request.bodyUsed) throw new Error("something in the app read the body before the workflow handler. Mount the handler before it");
      return new Uint8Array(await request.arrayBuffer());
    }).catch((e) => say(failure(e)));
    const quick = await first(a.answer, a.wait);
    if (quick) return new Response(quick.body, { status: quick.status, headers: HEADERS });
    // A space now and then keeps the connection: Bun closes a silent one after 10 seconds.
    const sign = signs(a.play);
    let timer: ReturnType<typeof setInterval>;
    return new Response(new ReadableStream({
      start(c) {
        const say = (s: string) => { try { c.enqueue(bytes(s)); } catch { clearInterval(timer); } }; // the connection is gone; the step goes on
        say(sign());
        timer = setInterval(() => say(sign()), a.beat);
        a.answer.then((x) => { clearInterval(timer); say(x.body); try { c.close(); } catch { /* gone */ } });
      },
      cancel() { clearInterval(timer); },
    }), { status: 202, headers: HEADERS });
  };

  const node = async (req: NodeRequest, res: NodeResponse, next?: (error?: unknown) => void): Promise<void> => {
    const head = (n: string) => { const v = req.headers[n]; return Array.isArray(v) ? v[0] : v; };
    const path = (req.originalUrl ?? req.url ?? "").split("?")[0];
    if (path !== PATH && (next || !head("webhook-signature"))) { // others sign their webhooks with the same header
      if (next) return next();
      res.writeHead(404, { "content-type": "text/plain" });
      return void res.end("Not found\n");
    }
    if (req.method !== "POST") {
      res.writeHead(405, { "content-type": "text/plain" });
      return void res.end(`Kild asks for workflows with signed POST requests to ${PATH}.\n`);
    }
    const a = await answer(head, () => nodeBody(req)).catch((e) => say(failure(e))); // Node ends with an error that nobody takes
    const quick = await first(a.answer, a.wait);
    if (quick) {
      res.writeHead(quick.status, HEADERS);
      return void res.end(quick.body);
    }
    const sign = signs(a.play);
    res.writeHead(202, HEADERS);
    res.write(sign());
    const timer = setInterval(() => res.write(sign()), a.beat);
    const x = await a.answer;
    clearInterval(timer);
    res.end(x.body);
  };

  const handler = ((a: any, b?: any, c?: any) => (typeof b?.writeHead === "function" ? node(a, b, c) : web(a, b))) as Handler;
  return handler;
}

const HEADERS = { [MARK]: String(PROTOCOL), "content-type": "application/json", "cache-control": "no-store" };

/** The answer, if it comes within this time. */
async function first(answer: Promise<Written>, time: number): Promise<Written | undefined> {
  if (time <= 0) return answer;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const quick = await Promise.race([answer, new Promise<undefined>((done) => { timer = setTimeout(done, time); })]);
  clearTimeout(timer);
  return quick;
}

function describe(w: Workflow) {
  const on = w.options.on === undefined ? [] : Array.isArray(w.options.on) ? w.options.on : [w.options.on];
  const { limit: most, rate } = w.options;
  return {
    name: w.name, on: on.length ? on : undefined, retries: tries(w.options.retries), timeoutMs: limit(w.options.timeout),
    limit: most && { atOnce: most.atOnce, total: most.total, per: most.per, whenFull: most.whenFull },
    rate: rate && { starts: rate.starts, everyMs: ms(rate.every), per: rate.per, whenFull: rate.whenFull },
  };
}

async function nodeBody(req: NodeRequest): Promise<Uint8Array> {
  const kept = req.rawBody ?? req.body;
  if (typeof kept === "string") return bytes(kept);
  if (kept instanceof Uint8Array) return kept;
  if (req.readableEnded || (req.body !== undefined && typeof (req as any)[Symbol.asyncIterator] !== "function")) throw new Error("something in the app read the body before the workflow handler (express.json, for example). Mount the handler before it");
  const parts: Uint8Array[] = [];
  let n = 0;
  for await (const part of req as unknown as AsyncIterable<Uint8Array>) { parts.push(part); n += part.length; }
  const all = new Uint8Array(n);
  let at = 0;
  for (const part of parts) { all.set(part, at); at += part.length; }
  return all;
}

const unbase64 = (s: string) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0));

/** Standard Webhooks: HMAC-SHA256 over id, time and body. */
async function verify(secret: string, id: string, time: string, body: Uint8Array, signatures: string): Promise<boolean> {
  const subtle = globalThis.crypto.subtle;
  let key: CryptoKey;
  try {
    key = await subtle.importKey("raw", unbase64(secret.replace(/^whsec_/, "")), { name: "HMAC", hash: "SHA-256" }, false, ["verify"]);
  } catch {
    return false;
  }
  const head = bytes(`${id}.${time}.`);
  const all = new Uint8Array(head.length + body.length);
  all.set(head);
  all.set(body, head.length);
  for (const s of signatures.split(" ")) {
    const [version, sig] = s.split(",");
    if (version !== "v1" || !sig) continue;
    try {
      if (await subtle.verify("HMAC", key, unbase64(sig), all)) return true;
    } catch { /* no base64 */ }
  }
  return false;
}

// ---- starting and sending from anywhere in the app ----

let bound: Record<string, unknown> = {};
/** Workers and Kild functions hand their variables to fetch instead of the process. */
function bind(env: unknown): void {
  if (env && typeof (env as any).KILD_WORKFLOW_KEY === "string") bound = env as Record<string, unknown>;
}

function env(name: string): string | undefined {
  const g = globalThis as any;
  let v = g.process?.env?.[name] ?? bound[name];
  if (v === undefined) try { v = g.Deno?.env.get(name); } catch { /* not allowed to look */ }
  return typeof v === "string" && v !== "" ? v : undefined;
}

export interface StartOptions {
  /** The service that has the workflow, by name. Default: this one, else the only one of the environment that has it. */
  service?: string;
  /** Starting twice with the same key is one run. */
  key?: Key;
}

/** Starts a workflow. `created` is false when the key was used before: then `id` is that run's. */
export async function start(to: string | Workflow, data?: unknown, options: StartOptions = {}): Promise<{ id: string; created: boolean }> {
  return post("runs", { ...whom(to, options.service), data, key: text(options.key, "key") ?? crypto.randomUUID() });
}

export interface SendOptions {
  /** Only workflows that wait for this event with the same match hear it, and those that name none. */
  match?: Key;
  /** The same event with the same id counts once (workflows.event.keep). */
  id?: Key;
}

/** Sends an event to all workflows of the environment. */
export async function send(event: string, data?: unknown, options: SendOptions = {}): Promise<{ id: string; started: string[]; woken: number }> {
  return post("events", { name: word(event, "the event"), data, match: text(options.match, "match"), id: text(options.id, "id") ?? crypto.randomUUID() });
}

async function post(what: string, body: Record<string, unknown>): Promise<any> {
  const url = env("KILD_WORKFLOW_URL"), token = env("KILD_WORKFLOW_TOKEN");
  if (!url || !token) throw new WorkflowError("KILD_WORKFLOW_URL and KILD_WORKFLOW_TOKEN are not set. Turn on Workflows for this service in Kild and deploy it", 0, "no_env");
  if (!/^https?:\/\/./.test(url)) throw new WorkflowError(`KILD_WORKFLOW_URL is "${url}" and names no server, because Kild does not know at which address its services reach it. Set dataapi.public_url in Kild's settings and deploy this service again`, 0, "no_address");
  const text = json({ ...body, from: scopes?.getStore()?.run }, "The data", Infinity)!;
  for (let attempt = 0; ; attempt++) { // it carries a key or an id, so repeating it does nothing twice
    let res: Response | undefined, reason: unknown;
    try {
      res = await fetch(`${url}/${what}`, { method: "POST", body: text, headers: { authorization: `Bearer ${token}`, "content-type": "application/json" }, redirect: "manual", signal: AbortSignal.timeout(30_000) }); // the data goes nowhere else
      if (res.ok) return await res.json();
    } catch (e) {
      reason = e;
    }
    if (attempt < 4 && (!res || res.status === 429 || res.status >= 500)) {
      const after = Number(res?.headers.get("retry-after")) * 1000;
      await new Promise((done) => setTimeout(done, after > 0 ? Math.min(after, 30_000) : 250 * 2 ** attempt * (0.75 + Math.random() / 4)));
      continue;
    }
    if (!res) throw new WorkflowError(`Kild could not be reached at ${url}: ${(reason as Error)?.message ?? reason}`, 0, "unreachable");
    const p = await res.json().catch(() => ({})) as any;
    const to = res.headers.get("location");
    throw new WorkflowError(p.detail ?? p.title ?? `Kild answered with status ${res.status}${to ? ` and points to ${to}. Set dataapi.public_url in Kild's settings to the address that answers by itself, and deploy this service again` : ""}`, res.status, p.code);
  }
}
