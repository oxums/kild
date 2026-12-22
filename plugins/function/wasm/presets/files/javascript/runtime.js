// Kild's part of a JavaScript component: the handlers of f/source's shim.mjs
// (`export default { fetch, scheduled, queue }`, Workers-style) on the fetch
// event of componentize-js. javascript.mjs bundles it in front of the function.
import { getEnvironment } from "wasi:cli/environment@0.2.10";

const environment = () => Object.fromEntries(getEnvironment());
// There are no variables yet while the function is compiled, and asking for them would end it. What
// asked then hears at the first request that it got nothing. KILD_HANDLERS: serve answers.
let ready = !KILD_HANDLERS;
const early = new Set();
const unset = new Proxy({}, { get: (_, name) => void early.add(name) });
// What much code for Node reads.
globalThis.process ??= { get env() { return ready ? environment() : unset; }, argv: [], platform: "wasi", cwd: () => "/", nextTick: (f, ...a) => queueMicrotask(() => f(...a)) };

function problem(status, title, detail) {
  return new Response(JSON.stringify({ title, detail }), { status, headers: { "content-type": "application/problem+json" } });
}

async function trigger(handlers, kind, req, env, ctx) {
  const body = (await req.json().catch(() => null)) ?? {};
  if (kind === "schedule") {
    if (!handlers.scheduled) {
      return problem(501, "No scheduled handler", "This function has a schedule but exports no scheduled(event, env, ctx). Add one to the default export, or remove the schedule.");
    }
    let retry = true;
    const event = { type: "scheduled", cron: String(body.cron ?? ""), scheduledTime: Number(body.scheduledTime ?? Date.now()), noRetry: () => void (retry = false) };
    await handlers.scheduled(event, env, ctx);
    return new Response(null, { status: 204, headers: { "x-kild-retry": String(retry) } });
  }
  if (kind === "queue") {
    if (!handlers.queue) {
      return problem(501, "No queue handler", "This function consumes a queue but exports no queue(batch, env, ctx). Add one to the default export, or remove the queue trigger.");
    }
    const raw = Array.isArray(body.messages) ? body.messages : [];
    const retry = new Set();
    const messages = raw.map((m) => {
      const id = String(m.id);
      return { id, body: m.body, attempts: Number(m.attempts ?? 1), timestamp: new Date(Number(m.timestamp ?? Date.now())), ack: () => void retry.delete(id), retry: () => void retry.add(id) };
    });
    const batch = { queue: String(body.queue ?? ""), messages, ackAll: () => retry.clear(), retryAll: () => messages.forEach((m) => retry.add(m.id)) };
    await handlers.queue(batch, env, ctx);
    return new Response(JSON.stringify({ retry: [...retry] }), { status: 200, headers: { "content-type": "application/json" } });
  }
  return problem(400, "Unknown trigger", `x-kild-trigger ${kind} is not one of schedule, queue.`);
}

function start() {
  ready = true;
  const env = early.size ? environment() : {};
  for (const name of early) {
    if (name in env) console.warn(`process.env.${name} was read outside of the handlers. That code ran while the function was compiled, when no variables are set: it got undefined. Read it inside a handler.`);
  }
}

async function answer(handlers, event) {
  if (!ready) start();
  const ctx = {
    waitUntil: (p) => event.waitUntil(Promise.resolve(p).catch((e) => console.error("waitUntil:", e))),
    passThroughOnException() {},
  };
  try {
    // The runner takes this header off every request that is not Kild's own.
    const kind = event.request.headers.get("x-kild-trigger");
    if (kind) return await trigger(handlers, kind, event.request, environment(), ctx);
    if (!handlers.fetch) {
      return problem(501, "No fetch handler", 'This function exports no fetch(request, env, ctx), so it cannot answer HTTP. Export one: export default { fetch(req) { return new Response("hi") } }.');
    }
    return await handlers.fetch(event.request, environment(), ctx);
  } catch (e) {
    const err = e instanceof Error ? e : new Error(String(e));
    console.error(`${err.name}: ${err.message}\n${err.stack ?? ""}`);
    return problem(500, "The function threw", `${err.name}: ${err.message}. The stack trace is in the function's logs.`);
  }
}

export function serve(module) {
  const handlers = module.default && typeof module.default === "object" ? module.default : module;
  addEventListener("fetch", (event) => event.respondWith(answer(handlers, event)));
}
