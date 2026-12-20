import { afterAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { Queue, QueueError, envNames } from "./index";

type Rec = { method: string; path: string; headers: Headers; body: Uint8Array };

function fake(handler: (r: Rec) => Response | Promise<Response>) {
  const calls: Rec[] = [];
  const server = Bun.serve({
    port: 0,
    async fetch(req) {
      const rec = { method: req.method, path: new URL(req.url).pathname, headers: req.headers, body: new Uint8Array(await req.arrayBuffer()) };
      calls.push(rec);
      return handler(rec);
    },
  });
  servers.push(server);
  const q = new Queue(`http://localhost:${server.port}/v1/data/queues/q1/`, "kdt_test");
  const count = (suffix: string) => calls.filter((c) => c.path.endsWith(suffix)).length;
  return { q, calls, count };
}
const servers: { stop(close?: boolean): void }[] = [];
afterAll(() => servers.forEach((s) => s.stop(true)));

const json = (v: unknown, status = 200, headers: Record<string, string> = {}) =>
  new Response(JSON.stringify(v), { status, headers: { "content-type": "application/json", ...headers } });
const problem = (status: number, code: string, headers: Record<string, string> = {}) =>
  json({ status, code, title: "t " + code, detail: "d " + code }, status, { ...headers, "content-type": "application/problem+json" });
const waitFor = async (cond: () => boolean) => { for (let i = 0; i < 500 && !cond(); i++) await Bun.sleep(10); expect(cond()).toBe(true); };
const text = (b: Uint8Array) => new TextDecoder().decode(b);

describe("publish", () => {
  test("single message headers and binary body", async () => {
    const f = fake((r) => json({ id: "msg_1", duplicate: r.headers.get("kild-dedup-id") === "d" }, 201));
    const res = await f.q.publish(new Uint8Array([0, 1, 255]), { group: "g", dedupId: "d", delayMs: 1500, maxAttempts: 3 });
    expect(res).toEqual({ id: "msg_1", duplicate: true });
    const c = f.calls[0];
    expect(c.path).toBe("/v1/data/queues/q1/messages");
    expect(c.headers.get("authorization")).toBe("Bearer kdt_test");
    expect(c.headers.get("content-type")).toBe("application/octet-stream");
    expect(c.headers.get("kild-group")).toBe("g");
    expect(c.headers.get("kild-delay")).toBe("1500");
    expect(c.headers.get("kild-max-attempts")).toBe("3");
    expect(Array.from(c.body)).toEqual([0, 1, 255]);
    await f.q.publish({ a: 1 });
    expect(f.calls[1].headers.get("content-type")).toBe("application/json");
    expect(text(f.calls[1].body)).toBe('{"a":1}');
    expect(f.calls[1].headers.get("kild-group")).toBeNull();
    await f.q.publish("hi", { contentType: "text/csv" });
    expect(f.calls[2].headers.get("content-type")).toBe("text/csv");
  });

  test("batch", async () => {
    const f = fake(() => json({ ids: ["a", "b", "c"], duplicate: [false, true, false] }, 201));
    const res = await f.q.publishBatch([{ body: { n: 1 }, group: "g" }, { body: new Uint8Array([114, 97, 119]), delayMs: 1000 }, { body: "hi" }]);
    expect(res.map((r) => r.duplicate)).toEqual([false, true, false]);
    const req = JSON.parse(text(f.calls[0].body));
    expect(req.messages[0]).toEqual({ body: { n: 1 }, group: "g" });
    expect(req.messages[1]).toEqual({ data: btoa("raw"), contentType: "application/octet-stream", delayMs: 1000 });
    expect(req.messages[2].contentType).toBe("text/plain; charset=utf-8");
  });
});

test("pull decodes JSON body and base64 data", async () => {
  const f = fake(() => json({ messages: [
    { id: "m1", receipt: "r1", body: { x: 1 }, contentType: "application/json", attempts: 1, maxAttempts: 5, createdAt: 1000, visibleUntil: 31000 },
    { id: "m2", receipt: "r2", data: btoa("\xff\x00\x01"), contentType: "application/octet-stream", group: "g" },
  ] }));
  const [a, b] = await f.q.pull({ max: 2, visibilityMs: 30000, waitMs: 5000 });
  expect(a.json()).toEqual({ x: 1 });
  expect(a.receipt).toBe("r1");
  expect(a.visibleUntil).toBe(31000);
  expect(Array.from(b.data)).toEqual([255, 0, 1]);
  expect(b.group).toBe("g");
  expect(JSON.parse(text(f.calls[0].body))).toEqual({ max: 2, visibilityMs: 30000, waitMs: 5000 });
});

test("ack reports stale in results instead of throwing", async () => {
  const f = fake(() => json({ status: 409, code: "stale_receipt", results: ["acked", "gone", "stale"] }, 409));
  expect(await f.q.ack(["a", "b", "c"])).toEqual(["acked", "gone", "stale"]);
});

test("nack and extend throw the 409 with its code", async () => {
  const f = fake(() => problem(409, "stale_receipt", { "retry-after": "2" }));
  const e: QueueError = await f.q.nack("r", { error: "x" }).catch((x) => x);
  expect(e).toBeInstanceOf(QueueError);
  expect([e.status, e.code, e.title, e.detail, e.retryAfter, e.stale]).toEqual([409, "stale_receipt", "t stale_receipt", "d stale_receipt", 2000, true]);
  expect(await f.q.extend("r", 1000).catch((x) => x.code)).toBe("stale_receipt");
});

test("nack, extend, stats", async () => {
  const f = fake((r) => r.path.endsWith("/nack") ? json({ dead: true, gone: false }) : r.path.endsWith("/extend") ? json({ visibleUntil: 5000 })
    : json({ ready: 3, inflight: 2, dead: 1, delayed: 4, oldestReadyMs: 99 }));
  expect(await f.q.nack("r", { delayMs: 3000, error: "boom" })).toEqual({ dead: true, gone: false });
  expect(JSON.parse(text(f.calls[0].body))).toEqual({ receipt: "r", delayMs: 3000, error: "boom" });
  expect(await f.q.extend("r", 60000)).toBe(5000);
  expect((await f.q.stats()).oldestReadyMs).toBe(99);
  expect([f.calls[2].method, f.calls[2].path]).toEqual(["GET", "/v1/data/queues/q1"]);
});

describe("fromEnv", () => {
  test("names the missing variable and the fix", () => {
    expect(() => Queue.fromEnv("orders", {}, {})).toThrow(/ORDERS_QUEUE_URL.*canvas.*redeploy/);
    expect(() => Queue.fromEnv("orders", {}, { ORDERS_QUEUE_URL: "http://x" })).toThrow(/ORDERS_QUEUE_TOKEN/);
    expect(() => Queue.fromEnv(undefined, {}, {})).toThrow(/QUEUE_URL is not set/);
  });
  test("normalises the name", () => {
    const q = Queue.fromEnv("my-orders.v2", {}, { MY_ORDERS_V2_QUEUE_URL: "http://x/q/", MY_ORDERS_V2_QUEUE_TOKEN: "kdt_a" });
    expect(q.url).toBe("http://x/q");
    expect(Queue.fromEnv(undefined, {}, { QUEUE_URL: "http://y", QUEUE_TOKEN: "t" }).url).toBe("http://y");
  });
  test("follows the shared rule in sdk/envnames.json", () => {
    const v = JSON.parse(readFileSync(new URL("../../../envnames.json", import.meta.url), "utf8"));
    const cases = v.cases.filter((c: any) => c.kind === "queue");
    expect(cases.length).toBeGreaterThan(0);
    for (const c of cases) expect([c.name, envNames(c.name)]).toEqual([c.name, { url: c.url, token: c.token }]);
  });
});

function consumeFake(msgs: unknown[], first?: () => Response | undefined) {
  let given = false;
  return fake(async (r) => {
    if (r.path.endsWith("/pull")) {
      const early = first?.();
      if (early) return early;
      if (!given) { given = true; return json({ messages: msgs }); }
      await Bun.sleep(20);
      return json({ messages: [] });
    }
    if (r.path.endsWith("/ack")) return json({ results: ["acked"] });
    return json({ dead: false, gone: false });
  });
}

describe("consume", () => {
  test("acks on success and nacks with the error message", async () => {
    const f = consumeFake([
      { id: "m1", receipt: "r1", body: 1, contentType: "application/json" },
      { id: "m2", receipt: "r2", body: 2, contentType: "application/json" },
    ]);
    const ac = new AbortController();
    const done = f.q.consume((m) => { if (m.id === "m2") throw new Error("boom"); }, { concurrency: 2, waitMs: 50, signal: ac.signal });
    await waitFor(() => f.count("/ack") === 1 && f.count("/nack") === 1);
    ac.abort();
    await done;
    const ack = f.calls.find((c) => c.path.endsWith("/ack"))!;
    const nack = f.calls.find((c) => c.path.endsWith("/nack"))!;
    expect(JSON.parse(text(ack.body))).toEqual({ receipts: ["r1"] });
    expect(JSON.parse(text(nack.body))).toEqual({ receipt: "r2", error: "boom" });
    expect(JSON.parse(text(f.calls[0].body)).visibilityMs).toBe(30000);
  });

  test("honours Retry-After on 429", async () => {
    const times: number[] = [];
    const f = consumeFake([], () => {
      times.push(Date.now());
      return times.length === 1 ? problem(429, "rate_limited", { "retry-after": "1" }) : undefined;
    });
    const ac = new AbortController();
    const errs: unknown[] = [];
    const done = f.q.consume(() => {}, { waitMs: 10, signal: ac.signal, onError: (e) => errs.push(e) });
    await waitFor(() => times.length >= 2);
    ac.abort();
    await done;
    expect(times[1] - times[0]).toBeGreaterThanOrEqual(950);
    expect(errs.length).toBe(1);
  });

  test("a rejected token ends the loop with the error", async () => {
    const f = fake(() => problem(401, "token_invalid"));
    const e = await f.q.consume(() => {}).catch((x) => x);
    expect(e).toBeInstanceOf(QueueError);
    expect(e.code).toBe("token_invalid");
  });

  test("extends the lease while the handler runs", async () => {
    const f = consumeFake([{ id: "m1", receipt: "r1", body: 1, contentType: "application/json" }]);
    const ac = new AbortController();
    const done = f.q.consume(() => Bun.sleep(250), { waitMs: 20, visibilityMs: 100, extendIntervalMs: 50, signal: ac.signal });
    await waitFor(() => f.count("/ack") === 1);
    ac.abort();
    await done;
    expect(f.count("/extend")).toBeGreaterThanOrEqual(2);
  });
});
