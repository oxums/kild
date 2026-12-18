// Types of what Kild gives every f/deno and f/workerd function, for your
// editor: the global `kild` (no import needed) and the handler shapes.
// Kild writes this file; it is never bundled. Docs: https://github.com/lu2000luk/kild/blob/master/site/src/content/docs/guides/function-tracing.mdx

/** Attribute values: strings, numbers, booleans or lists of them (anything else is sent as JSON). */
type KildAttributes = Record<string, unknown>;

interface KildSpan {
  /** W3C trace id (32 hex), "" when tracing is off. */
  readonly traceId: string;
  /** This span's id (16 hex), "" when tracing is off. */
  readonly spanId: string;
  setAttribute(key: string, value: unknown): KildSpan;
  setAttributes(attributes: KildAttributes): KildSpan;
  /** A timestamped note on the span (shown on its row in Traces). */
  addEvent(name: string, attributes?: KildAttributes): KildSpan;
  /** Adds an "exception" event with the error's type, message and stack. */
  recordException(error: unknown): KildSpan;
  setStatus(status: "ok" | "error", message?: string): KildSpan;
  /** Ends the span; it is sent with the invocation. Calling it twice does nothing. */
  end(): void;
}

interface KildLogger {
  /** One log line with its level, the current trace and these attributes (searchable, shown beside the line). */
  (message: unknown, attributes?: KildAttributes): void;
}

interface Kild {
  /**
   * Runs fn inside a new span named `name`, a child of the span running now
   * (the request, a schedule or a queue batch). The span ends when fn returns
   * or its promise settles; a throw or rejection marks it failed and is
   * recorded. Returns what fn returns.
   *
   * @example
   * const user = await kild.trace("load user", { id }, () => db.get(id));
   */
  trace<T>(name: string, fn: (span: KildSpan) => T): T;
  trace<T>(name: string, attributes: KildAttributes, fn: (span: KildSpan) => T): T;
  /** Starts a span you end yourself (span.end()); it does not become the current span. */
  span(name: string, attributes?: KildAttributes): KildSpan;
  /** Structured logs: the line links to its trace in Logs and Traces. console.* is captured the same way. */
  log: { debug: KildLogger; info: KildLogger; warn: KildLogger; error: KildLogger };
  /** Records a value (a gauge) in the metrics store, e.g. kild.metric("queue.depth", 12). */
  metric(name: string, value: number, attributes?: KildAttributes): void;
  /** The current trace id, e.g. to return it in an error response. undefined outside a traced invocation. */
  readonly traceId: string | undefined;
  /** What is on for this function (functions.telemetry.*, or "telemetry" in .kild/function.json). */
  readonly enabled: { readonly traces: boolean; readonly logs: boolean; readonly metrics: boolean };
}

/** Kild's tracing, logging and metrics API: a global, no import needed. */
declare const kild: Kild;

/** The function's variables and secrets (Settings → Variables), by name. */
type KildEnv = Record<string, string>;

interface KildContext {
  /** Keeps work going after the response is sent. */
  waitUntil(promise: Promise<unknown>): void;
  passThroughOnException(): void;
}

interface KildScheduledEvent {
  type: "scheduled";
  /** The schedule's cron expression, e.g. "*\/5 * * * *". */
  cron: string;
  /** When the firing was due, in ms since the epoch. */
  scheduledTime: number;
  /** Do not retry this firing if the handler fails. */
  noRetry(): void;
}

interface KildMessage<Body = unknown> {
  id: string;
  body: Body;
  /** 1 on the first delivery. */
  attempts: number;
  timestamp: Date;
  /** Done with it (the default when the handler returns). */
  ack(): void;
  /** Deliver it again later. */
  retry(): void;
}

interface KildMessageBatch<Body = unknown> {
  queue: string;
  messages: KildMessage<Body>[];
  ackAll(): void;
  retryAll(): void;
}

/** The default export of a function: each handler is optional. */
interface KildHandlers<Env = KildEnv> {
  fetch?(request: Request, env: Env, ctx: KildContext): Response | Promise<Response>;
  scheduled?(event: KildScheduledEvent, env: Env, ctx: KildContext): unknown;
  queue?(batch: KildMessageBatch, env: Env, ctx: KildContext): unknown;
}
