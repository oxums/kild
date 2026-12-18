// Kild's isolate bootstrap (D13: f/workerd and f/deno share it). It is the
// entry of every isolate function's bundle: it imports the user's module
// (the "kild:user" import, resolved by the adapter's bundler) and serves one
// Workers-style handler, `export default { fetch }`, which both runtimes run
// as is: workerd as a module worker, Deno through `deno serve`.
//
// Every trigger arrives as HTTP (docs/10). A request carrying
// x-kild-trigger: schedule | queue and the deployment's trigger token calls
// the module's scheduled() or queue() handler; any other request goes to its
// fetch(). The token keeps a public HTTP route from faking a trigger.
//
// The telemetry prelude (telemetry.ts, D130) is imported first: it installs
// the global `kild` API and traces requests, triggers and console output.
import * as telemetry from "kild:telemetry";
import * as user from "kild:user";

type Env = Record<string, unknown>;
type Ctx = { waitUntil(p: Promise<unknown>): void; passThroughOnException(): void };
type Handlers = {
  fetch?: (req: Request, env: Env, ctx: Ctx) => Response | Promise<Response>;
  scheduled?: (event: ScheduledEvent, env: Env, ctx: Ctx) => unknown;
  queue?: (batch: MessageBatch, env: Env, ctx: Ctx) => unknown;
};
type ScheduledEvent = { type: "scheduled"; cron: string; scheduledTime: number; noRetry(): void };
type QueueMessage = { id: string; body: unknown; attempts: number; timestamp: Date; ack(): void; retry(): void };
type MessageBatch = { queue: string; messages: QueueMessage[]; ackAll(): void; retryAll(): void };

// Names of the environment variables the adapter passes (Deno reads them one
// by one, so --allow-env stays an allow-list). Replaced at bundle time.
declare const __KILD_ENV_KEYS__: string[];
declare const Deno: { env: { get(k: string): string | undefined } } | undefined;

const TOKEN = "KILD_TRIGGER_TOKEN";
const isDeno = typeof Deno !== "undefined";
const mod = user as unknown as { default?: Handlers } & Handlers;
const handlers: Handlers = mod.default && typeof mod.default === "object" ? mod.default : mod;

function denoEnv(): Env {
  const out: Env = {};
  for (const k of __KILD_ENV_KEYS__) {
    const v = Deno!.env.get(k);
    if (v !== undefined) out[k] = v;
  }
  return out;
}

// Kild's own variables never reach the handler's env: the trigger token, and
// the telemetry ones the prelude reads (the kild global is their API).
const OWN = (k: string) => k === TOKEN || k === "KILD_TELEMETRY" || k === "KILD_OTLP" || k.startsWith("OTEL_");

function split(raw: Env): { env: Env; token: string } {
  const env: Env = {};
  for (const [k, v] of Object.entries(raw)) if (!OWN(k)) env[k] = v;
  const token = typeof raw[TOKEN] === "string" ? (raw[TOKEN] as string) : "";
  return { env, token };
}

// Deno has no ctx: waitUntil work just keeps running after the response.
function context(): Ctx {
  return { waitUntil: (p) => void Promise.resolve(p).catch((e) => console.error("waitUntil:", e)), passThroughOnException() {} };
}

function problem(status: number, title: string, detail: string): Response {
  return new Response(JSON.stringify({ title, detail }), { status, headers: { "content-type": "application/problem+json" } });
}

async function trigger(kind: string, req: Request, env: Env, ctx: Ctx): Promise<Response> {
  const body = (await req.json().catch(() => ({}))) as Record<string, unknown>;
  if (kind === "schedule") {
    if (!handlers.scheduled) {
      return problem(501, "No scheduled handler", "This function has a schedule but exports no scheduled(event, env, ctx). Add one to the default export, or remove the schedule.");
    }
    let retry = true;
    const event: ScheduledEvent = {
      type: "scheduled",
      cron: String(body.cron ?? ""),
      scheduledTime: Number(body.scheduledTime ?? Date.now()),
      noRetry: () => void (retry = false),
    };
    await telemetry.api.trace("scheduled", { "faas.trigger": "timer", "faas.cron": event.cron }, () => handlers.scheduled!(event, env, ctx));
    return new Response(null, { status: 204, headers: { "x-kild-retry": String(retry) } });
  }
  if (kind === "queue") {
    if (!handlers.queue) {
      return problem(501, "No queue handler", "This function consumes a queue but exports no queue(batch, env, ctx). Add one to the default export, or remove the queue trigger.");
    }
    const raw = Array.isArray(body.messages) ? (body.messages as Record<string, unknown>[]) : [];
    const retry = new Set<string>();
    const messages: QueueMessage[] = raw.map((m) => {
      const id = String(m.id);
      return {
        id,
        body: m.body,
        attempts: Number(m.attempts ?? 1),
        timestamp: new Date(Number(m.timestamp ?? Date.now())),
        ack: () => void retry.delete(id),
        retry: () => void retry.add(id),
      };
    });
    const batch: MessageBatch = {
      queue: String(body.queue ?? ""),
      messages,
      ackAll: () => retry.clear(),
      retryAll: () => messages.forEach((m) => retry.add(m.id)),
    };
    await telemetry.api.trace(`queue ${batch.queue}`, { "faas.trigger": "pubsub", "messaging.destination.name": batch.queue, "messaging.batch.message_count": messages.length }, () =>
      handlers.queue!(batch, env, ctx),
    );
    return new Response(JSON.stringify({ retry: [...retry] }), { status: 200, headers: { "content-type": "application/json" } });
  }
  return problem(400, "Unknown trigger", `x-kild-trigger ${kind} is not one of schedule, queue.`);
}

export default {
  async fetch(req: Request, second: unknown, third?: Ctx): Promise<Response> {
    const raw = isDeno ? denoEnv() : ((second ?? {}) as Env);
    telemetry.configure(raw);
    const { env, token } = split(raw);
    const ctx = third ?? context();
    try {
      return await telemetry.serve(req, () => handle(req, env, ctx, token));
    } finally {
      ctx.waitUntil(telemetry.flush()); // workerd: send this invocation's spans after the response
    }
  },
};

async function handle(req: Request, env: Env, ctx: Ctx, token: string): Promise<Response> {
  try {
    const kind = req.headers.get("x-kild-trigger");
    if (kind && token !== "" && req.headers.get("x-kild-trigger-token") === token) {
      return await trigger(kind, req, env, ctx);
    }
    if (!handlers.fetch) {
      return problem(501, "No fetch handler", "This function exports no fetch(request, env, ctx), so it cannot answer HTTP. Export one from the default export: export default { fetch(req) { return new Response(\"hi\") } }.");
    }
    if (kind) {
      // A trigger header without the token is someone else's request: hide it from the handler.
      const headers = new Headers(req.headers);
      headers.delete("x-kild-trigger");
      headers.delete("x-kild-trigger-token");
      req = new Request(req, { headers });
    }
    return await handlers.fetch(req, env, ctx);
  } catch (e) {
    const err = e instanceof Error ? e : new Error(String(e));
    console.error(err.stack ?? err.message);
    return problem(500, "The function threw", `${err.name}: ${err.message}. The stack trace is in the function's logs.`);
  }
}
