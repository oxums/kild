// Kild's Node and Bun function shim (f/source). It serves the user's module
// over HTTP on $PORT with the same contract as the isolate bootstrap
// (plugins/function/internal/isolate/bootstrap.ts): `export default { fetch,
// scheduled, queue }`, Workers-style. A request carrying x-kild-trigger and
// the deployment's trigger token calls scheduled() or queue(); any other
// request goes to fetch(). Node 24 runs .ts entries by stripping types.
import { createHash, timingSafeEqual } from "node:crypto";
import http from "node:http";
import { pathToFileURL } from "node:url";

const TOKEN = process.env.KILD_TRIGGER_TOKEN ?? "";
delete process.env.KILD_TRIGGER_TOKEN; // the handlers never see it
const hash = (s) => createHash("sha256").update(s).digest(); // of one length, as timingSafeEqual wants it
const trusted = (key) => TOKEN !== "" && timingSafeEqual(hash(key ?? ""), hash(TOKEN));
const entry = process.env.KILD_ENTRY ?? "/app/index.js";
const mod = await import(pathToFileURL(entry).href);
const handlers = mod.default && typeof mod.default === "object" ? mod.default : mod;
const env = { ...process.env };
const ctx = {
  waitUntil: (p) => void Promise.resolve(p).catch((e) => console.error("waitUntil:", e)),
  passThroughOnException() {},
};

function problem(status, title, detail) {
  return new Response(JSON.stringify({ title, detail }), { status, headers: { "content-type": "application/problem+json" } });
}

async function trigger(kind, req) {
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

async function handle(req) {
  try {
    const kind = req.headers.get("x-kild-trigger");
    if (kind && trusted(req.headers.get("x-kild-trigger-token"))) return await trigger(kind, req);
    if (!handlers.fetch) {
      return problem(501, "No fetch handler", 'This function exports no fetch(request, env, ctx), so it cannot answer HTTP. Export one: export default { fetch(req) { return new Response("hi") } }.');
    }
    // A trigger header without the token is someone else's request: hide it from the handler.
    req.headers.delete("x-kild-trigger");
    req.headers.delete("x-kild-trigger-token");
    const res = await handlers.fetch(req, env, ctx);
    if (!res?.headers?.forEach || !(res.status >= 200)) {
      throw new TypeError(`fetch() returned ${res?.type === "error" ? "Response.error()" : res === null ? "null" : typeof res}, not a Response to send. Return one: return new Response("hi")`);
    }
    return res;
  } catch (e) {
    const err = e instanceof Error ? e : new Error(String(e));
    console.error(err.stack ?? err.message);
    return problem(500, "The function threw", `${err.name}: ${err.message}. The stack trace is in the function's logs.`);
  }
}

/** Sends body as it comes; one that fails half way cuts the connection, so the client sees that the answer is not whole. */
async function send(body, out) {
  if (out.destroyed) return void body.cancel().catch(() => {}); // the client left before the answer
  const reader = body.getReader();
  let left = Number(out.getHeader("content-length") ?? NaN); // NaN: none was announced, and it is never less or more than 0
  let wake = () => {};
  out.on("drain", () => wake());
  out.on("close", () => {
    reader.cancel().catch(() => {}); // the client left: the function's stream learns it
    wake();
  });
  for (;;) {
    const { done, value } = await reader.read();
    if (out.destroyed) break;
    left -= done ? 0 : Buffer.byteLength(value);
    // The next answer on this connection would begin in the wrong place.
    if (left < 0 || (done && left > 0)) {
      throw new Error(`the answer was cut: its body is ${left < 0 ? "longer" : "shorter"} than its content-length. Leave that header out, or correct it (fetch() has already decompressed what it fetched)`);
    }
    if (done) break;
    if (!out.write(value) && !out.destroyed) await new Promise((resolve) => (wake = resolve));
  }
  out.end();
}

const server = http.createServer(async (inc, out) => {
  const gone = new AbortController();
  out.on("close", () => !out.writableFinished && gone.abort());
  try {
    const chunks = [];
    for await (const c of inc) chunks.push(c);
    const headers = new Headers();
    for (let i = 0; i < inc.rawHeaders.length; i += 2) headers.append(inc.rawHeaders[i], inc.rawHeaders[i + 1]);
    const method = inc.method ?? "GET";
    const req = new Request(`http://${inc.headers.host ?? "localhost"}${inc.url ?? "/"}`, {
      method,
      headers,
      body: method === "GET" || method === "HEAD" ? undefined : Buffer.concat(chunks),
      signal: gone.signal,
    });
    const res = await handle(req);
    // fetch() has undone the encoding of an answer that is passed on, but the headers still tell of it.
    const undone = res.url && /^(x-)?(gzip|deflate|br|zstd)\b/i.test(res.headers.get("content-encoding") ?? "") ? ["content-encoding", "content-length"] : [];
    res.headers.forEach((v, k) => k !== "set-cookie" && !undone.includes(k) && out.setHeader(k, v));
    if (!res.body && method !== "HEAD" && res.status !== 304) out.removeHeader("content-length"); // the client would wait for a body
    const cookies = res.headers.getSetCookie?.() ?? [];
    if (cookies.length) out.setHeader("set-cookie", cookies);
    out.writeHead(res.status);
    if (method !== "HEAD" && res.body) {
      out.flushHeaders();
      return await send(res.body, out);
    }
    res.body?.cancel().catch(() => {});
    out.end();
  } catch (e) {
    if (gone.signal.aborted) return; // nobody waits for the answer
    console.error(e);
    if (out.headersSent) return out.destroy();
    out.writeHead(500, { "content-type": "application/problem+json" });
    out.end(JSON.stringify({ title: "The shim failed", detail: String(e) }));
  }
});

server.keepAliveTimeout = 0; // the router closes idle connections: closed here, one could just be taking the next call
// Node calls a connection that never sent anything busy. Bun does not, and its bytesRead is not to be trusted.
const sockets = new Set();
if (!process.versions.bun) server.on("connection", (s) => {
  sockets.add(s);
  s.once("close", () => sockets.delete(s));
});

const port = Number(process.env.PORT ?? 8080);
server.listen(port, "0.0.0.0", () => console.log(`kild: ${entry} listening on :${port}`));
for (const sig of ["SIGTERM", "SIGINT"]) {
  process.on(sig, () => {
    server.close(() => process.exit(0));
    setInterval(() => {
      server.closeIdleConnections?.(); // connections whose last call just ended
      for (const s of sockets) if (!s.bytesRead) s.destroy();
    }, 100).unref();
    setTimeout(() => process.exit(0), 10_000).unref();
  });
}
