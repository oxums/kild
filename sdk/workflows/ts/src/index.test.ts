import { afterEach, describe, expect, spyOn, test } from "bun:test";
import { createHmac, randomBytes } from "node:crypto";
import { readdirSync, readFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import { NoRetryError, PATH, RetryAfterError, StepError, WorkflowError, send, serve, start, workflow, type Handler, type Workflow } from "./index";

const KEY = "whsec_" + randomBytes(32).toString("base64");

function sign(body: string, at = Date.now(), key = KEY): Record<string, string> {
  const id = "msg_" + crypto.randomUUID(), time = String(Math.floor(at / 1000));
  const signature = createHmac("sha256", Buffer.from(key.slice(6), "base64")).update(`${id}.${time}.${body}`).digest("base64");
  return { "webhook-id": id, "webhook-timestamp": time, "webhook-signature": `v1,AAAA v1,${signature}`, "content-type": "application/json" };
}

let runs = 0;
const ask = (over: any = {}) => ({
  protocol: 1, type: "run", validMs: 300_000, workflow: "w", run: { id: `run_${++runs}`, startedAt: "2026-12-28T10:00:00Z" },
  event: { name: "start", data: null, at: "2026-12-28T10:00:00Z" }, attempt: 1, retries: 5, timeoutMs: 5000, patienceMs: 100, beatMs: 5000, maxBytes: 1 << 20,
  ...over, steps: (over.steps ?? []).map((s: any, i: number) => ({ position: i + 1, ...s })),
});

const post = (body: string, headers: Record<string, string>) => new Request("http://app.internal" + PATH, { method: "POST", body, headers });

async function talk(handler: Handler, over: any = {}, headers?: (body: string) => Record<string, string>) {
  const body = JSON.stringify(ask(over));
  const res = await handler(post(body, (headers ?? sign)(body)));
  expect(res.headers.get("kild-workflows")).toBe("1");
  const text = await res.text();
  return { http: res.status, text, ...JSON.parse(text) };
}

const app = (fn: Workflow["fn"], options = {}) => serve([workflow("w", options, fn)], { key: KEY });
const done = (id: string, seq: number, result?: unknown, kind = "run") => ({ id, kind, state: "done", seq, result });
const open = (id: string, kind = "run") => ({ id, kind, state: "open" });
const nap = (time: number) => new Promise((ok) => setTimeout(ok, time));

// ---- the contract with Kild ----

describe("conversations", () => {
  const folder = new URL("../../conversations/", import.meta.url);
  const read = (file: string) => JSON.parse(readFileSync(new URL(file, folder), "utf8"));
  const files = readdirSync(folder).filter((f) => f.endsWith(".json"));

  /** What of an answer is compared: no stacks, no SDK version, and of an error only what the file has. */
  const only = (got: any, want: any): any => {
    if (Array.isArray(got)) return got.map((x, i) => only(x, want?.[i]));
    if (got === null || typeof got !== "object") return got;
    return Object.fromEntries(Object.entries(got).filter(([k]) => k !== "stack" && k !== "sdk")
      .map(([k, v]) => [k, k === "error" && want?.error ? Object.fromEntries(Object.keys(want.error).map((f) => [f, (v as any)?.[f]])) : only(v, want?.[k])]));
  };

  for (const file of files) {
    test(file, async () => {
      const c = read(file);
      const flow = new Function("workflow", "NoRetryError", "RetryAfterError", `return ${c.code.join("\n").replace(/;$/, "")}`)(workflow, NoRetryError, RetryAfterError);
      const handler = serve([flow], { key: KEY });
      const run = { id: `run_${file}`, startedAt: "2026-12-28T10:00:00Z" };
      let turns = 0;
      for (const { ask, answer } of c.turns) {
        if (!ask || !answer) continue;
        const { http, text, ...got } = await talk(handler, { workflow: c.definition.name, event: { ...c.event, at: "2026-12-28T10:00:00Z" }, retries: c.definition.retries ?? 5, run: c.kild === false ? { ...run, id: `${run.id}/${turns}` } : run, ...ask });
        expect({ turn: turns++, ...only(got, answer) }).toEqual({ turn: turns - 1, ...answer });
        expect(http).toBe(answer.status);
      }
      expect(turns).toBeGreaterThan(0);
      const { workflows } = await talk(handler, { type: "describe" });
      expect(workflows).toEqual([c.definition]);
    });
  }
  test("are all there", () => expect(files.length).toBeGreaterThanOrEqual(10));
});

// ---- who may ask ----

describe("signature", () => {
  let ran = 0;
  const handler = app(() => { ran++; });

  test("TestUnsignedRefused", async () => {
    for (const [what, headers, code] of [
      ["nothing", () => ({}), "signature"],
      ["another key", (b: string) => sign(b, Date.now(), "whsec_" + randomBytes(32).toString("base64")), "signature"],
      ["another body", () => sign("{}"), "signature"],
      ["no base64", (b: string) => ({ ...sign(b), "webhook-signature": "v1,%%% v2,abc nonsense" }), "signature"],
      ["another time", (b: string) => ({ ...sign(b), "webhook-timestamp": "1" }), "signature"],
    ] as [string, (b: string) => Record<string, string>, string][]) {
      const a = await talk(handler, {}, headers);
      expect([what, a.status, a.http, a.error.code]).toEqual([what, 401, 401, code]);
    }
    expect(ran).toBe(0);
  });

  test("TestOldSignatureRefused", async () => {
    for (const minutes of [-6, 6]) {
      const a = await talk(handler, {}, (b) => sign(b, Date.now() + minutes * 60_000));
      expect([a.status, a.error.code]).toEqual([401, "too_old"]);
    }
    expect(ran).toBe(0);
    expect((await talk(handler, {}, (b) => sign(b, Date.now() - 4 * 60_000))).status).toBe(200);
  });

  test("no key", async () => {
    const a = await talk(serve([workflow("w", () => 1)]));
    expect([a.status, a.error.code]).toEqual([401, "no_key"]);
  });

  test("the key comes with the request, as in Workers and Kild functions", async () => {
    const body = JSON.stringify(ask()), handler = serve([workflow("w", () => 1)]);
    const res = await handler(post(body, sign(body)), { KILD_WORKFLOW_KEY: KEY });
    expect(await res.json()).toMatchObject({ status: 200, result: 1 });
  });

  test("somebody read the body before", async () => {
    const body = JSON.stringify(ask()), req = post(body, sign(body));
    await req.text();
    expect(await (await handler(req)).json()).toMatchObject({ status: 401, error: { code: "body" } });
  });

  test("other requests", async () => {
    expect((await handler(new Request("http://app" + PATH))).status).toBe(405);
    const other = await handler(new Request("http://app/shop", { method: "POST" }));
    expect([other.status, other.headers.get("kild-workflows")]).toEqual([404, null]);
  });
});

// ---- running ----

describe("replay", () => {
  test("TestRunningStepNotStartedTwice", async () => {
    let began = 0;
    const handler = app(({ step }) => step.run("slow", async () => { began++; await nap(50); return began; }));
    const run = { id: "run_twice", startedAt: "2026-12-28T10:00:00Z" };
    const [a, b] = await Promise.all([talk(handler, { run }), talk(handler, { run, type: "step", step: "slow", attempt: 2, steps: [open("slow")] })]);
    const c = await talk(handler, { run }); // Kild lost both answers
    for (const x of [a, b, c]) expect(x.steps).toEqual([{ id: "slow", kind: "run", state: "done", result: 1 }]);
    expect(began).toBe(1);
    await talk(handler, { run, steps: [done("slow", 1, 1)] }); // now it has the result
    await talk(handler, { run });
    expect(began).toBe(2);
  });

  test("TestTakenBackStepRunsAgain", async () => {
    let began = 0;
    const handler = app(({ step }) => step.run("x", () => ++began));
    const run = { id: "run_back", startedAt: "2026-12-28T10:00:00Z" }, retried = { ...run, retriedAt: "2026-12-28T11:00:00Z" };
    const x = (over: any) => talk(handler, { type: "step", step: "x", steps: [open("x")], ...over }).then((a) => a.steps[0].result);
    // Done right away. The answer got lost, so Kild asks for the step by itself: that is still the same one.
    expect((await talk(handler, { run })).steps[0].result).toBe(1);
    expect(await x({ run, asked: 1000 })).toBe(1);
    // Retry took it back, and Kild asks the same process. It has not seen that the first result was stored.
    expect(await x({ run: retried, asked: 2000 })).toBe(2);
    expect(await x({ run: retried, asked: 2000, attempt: 2 })).toBe(2); // again, because the answer got lost
    expect(await x({ run: retried, asked: 3000 })).toBe(3); // taken back once more
    expect((await talk(handler, { run: { ...run, retriedAt: "2026-12-28T12:00:00Z" } })).steps[0].result).toBe(4); // and now done right away
    expect(began).toBe(4);
  });

  test("a step that is something else now", async () => {
    let ran = 0;
    const handler = app(async ({ step }) => { await step.sleep("x", "1h"); await step.run("y", () => { ran++; }); });
    expect(await talk(handler, { type: "step", step: "x", steps: [open("x")] })).toMatchObject({ status: 409, mismatch: { position: 1, was: "x (run)", is: "x (sleep)" } });
    expect(ran).toBe(0);
  });

  test("a failed step runs again", async () => {
    let began = 0;
    const handler = app(({ step }) => step.run("x", ({ attempt, lastTry, key }) => { began++; if (!lastTry) throw new Error(`${attempt} ${key}`); return attempt; }, { retries: 1 }));
    const run = { id: "run_again", startedAt: "2026-12-28T10:00:00Z" };
    expect((await talk(handler, { run })).steps[0].error.message).toBe("1 run_again/x");
    expect((await talk(handler, { run, type: "step", step: "x", attempt: 2, steps: [open("x")] })).steps[0].result).toBe(2);
    expect(began).toBe(2);
  });

  test("code between the steps may take its time", async () => {
    const handler = app(async ({ step }) => { await nap(250); await step.run("a", () => 1); await nap(250); return step.run("b", () => 2); }); // each longer than patienceMs
    expect((await talk(handler, { steps: [done("a", 1, 1)] })).steps).toEqual([{ id: "b", kind: "run", state: "done", result: 2 }]);
  });

  test("code that never comes to an end", async () => {
    const handler = app(() => new Promise(() => {}));
    expect(await talk(handler, { timeoutMs: 100 })).toMatchObject({ status: 500, error: { name: "TimeoutError" } });
  });

  test("a step nobody waits for is done all the same", async () => {
    let ran = 0;
    const handler = app(({ step }) => { void step.run("forgotten", () => { ran++; }); return "end"; });
    expect((await talk(handler)).steps).toEqual([{ id: "forgotten", kind: "run", state: "new" }]);
    expect(await talk(handler, { steps: [open("forgotten")] })).toMatchObject({ status: 206 });
    expect((await talk(handler, { type: "step", step: "forgotten", steps: [open("forgotten")] })).steps[0].state).toBe("done");
    expect(await talk(handler, { steps: [done("forgotten", 1)] })).toMatchObject({ status: 200, result: "end" });
    expect(ran).toBe(1);
  });

  test("the slower one of a race does not hold up the end", async () => {
    const handler = app(({ step }) => Promise.race([step.run("quick", () => 1), step.sleep("limit", "1h")]));
    expect((await talk(handler)).steps.map((s: any) => s.id)).toEqual(["quick", "limit"]);
    expect(await talk(handler, { steps: [done("quick", 1, "won"), open("limit", "sleep")] })).toMatchObject({ status: 200, result: "won" });
  });

  test("a step that comes too late says so, once", async () => {
    const warn = spyOn(console, "warn").mockImplementation(() => {});
    try {
      const handler = serve([workflow("tardy", async ({ step }) => { await Promise.all([step.sleep("long", "30d"), nap(60).then(() => step.run("late", () => 1))]); })], { key: KEY });
      for (let i = 0; i < 2; i++) expect((await talk(handler, { workflow: "tardy", steps: [open("long", "sleep")] })).steps).toEqual([]);
      await nap(100);
      expect(warn.mock.calls.length).toBe(1);
      expect(warn.mock.calls[0]![0]).toContain('Step "late" of the workflow "tardy"');
    } finally {
      warn.mockRestore();
    }
  });

  test("a Date of a wait and of the event", async () => {
    const handler = app(async ({ event, step }) => { const e = await step.waitForEvent("x", { event: "go" }); return [event.at.getTime(), e!.at.getTime(), e!.data]; });
    const a = await talk(handler, { steps: [done("x", 1, { name: "go", data: 5, at: "2026-12-29T00:00:00Z" }, "wait")] });
    expect(a.result).toEqual([Date.UTC(2026, 11, 28, 10), Date.UTC(2026, 11, 29), 5]);
  });
});

describe("mistakes", () => {
  const fails = async (fn: Workflow["fn"], over = {}) => { const a = await talk(app(fn), over); return a.steps ? { status: a.status, ...a.steps[0] } : a; };

  test("a step in a step", async () => {
    const a = await fails(({ step }) => step.run("outer", () => step.run("inner", () => 1)));
    expect(a).toMatchObject({ state: "failed", final: true });
    expect(a.error.message).toContain('step "inner" was asked for inside of step "outer"');
  });

  test("results that cannot be stored are not tried again", async () => {
    const round: any = {};
    round.self = round;
    for (const [value, says] of [["x".repeat(2000), "1000 bytes is the most (workflows.step.max_result)"], [round, "cannot be stored as JSON"], [1n, "cannot be stored as JSON"]] as const) {
      const a = await fails(({ step }) => step.run("x", () => value as any), { maxBytes: 1000 });
      expect(a).toMatchObject({ state: "failed", final: true });
      expect(a.error.message).toContain(says);
    }
    expect(await fails(() => "x".repeat(2000), { maxBytes: 1000 })).toMatchObject({ status: 422 });
    expect(await fails(({ step }) => step.send("x", "e", "x".repeat(2000)), { maxBytes: 1000 })).toMatchObject({ status: 422 });
  });

  test("a step that takes too long", async () => {
    let reason: any;
    const a = await fails(({ step }) => step.run("x", ({ signal }) => new Promise(() => signal.addEventListener("abort", () => { reason = signal.reason; })), { timeout: 50 }));
    expect(a).toMatchObject({ state: "failed", error: { name: "TimeoutError" } });
    expect(a.final).toBeUndefined();
    expect(reason.message).toContain("workflows.step.timeout");
  });

  test("names, times and functions", async () => {
    for (const [fn, says] of [
      [({ step }) => step.run("a#2", () => 1), "has a #"],
      [({ step }) => step.run("", () => 1), "1 to 200 characters"],
      [({ step }) => step.run("a", undefined as any), "needs a function"],
      [({ step }) => step.sleep("a", "soon"), '"soon" is no length of time'],
      [({ step }) => step.sleepUntil("a", "soon"), "is no date"],
    ] as [Workflow["fn"], string][]) {
      const a = await fails(fn);
      expect(a.status).toBe(422);
      expect(a.error.message).toContain(says);
    }
    expect(() => workflow("no good", () => 1)).toThrow("no usable name");
    expect(() => workflow("w", { timeout: "soon" }, () => 1)).toThrow("no length of time");
    expect(() => workflow("w", {} as any)).toThrow("has no function");
    expect(() => serve([workflow("w", () => 1), workflow("w", () => 2)])).toThrow('Two workflows are named "w"');
  });

  test("lengths of time", async () => {
    for (const [time, want] of [[1500, 1500], ["1h 30m", 5400e3], ["1.5h", 5400e3], ["2w", 1209600e3], ["250ms", 250], [0, 0]] as const)
      expect((await fails(({ step }) => step.sleep("x", time))).ms).toBe(want);
    expect((await fails(({ step }) => step.sleepUntil("x", "2027-01-01"))).until).toBe("2027-01-01T00:00:00.000Z");
    expect((await fails(({ step }) => step.waitForEvent("x", { event: "e", timeout: 0 }))).timeoutMs).toBe(1); // 0 would be "as long as possible"
  });

  test("TestValuesOfTheWrongType", async () => {
    // Ids of a database are numbers, and Kild compares text.
    expect(await fails(({ step }) => step.waitForEvent("x", { event: "e", match: 7 }))).toMatchObject({ kind: "wait", match: "7" });
    expect(await fails(({ step }) => step.send("x", "e", null, { match: 12345678901234567890n, id: 0 }))).toMatchObject({ kind: "send", match: "12345678901234567890", key: "0" });
    expect(await fails(({ step }) => step.start("x", "other", null, { key: 1.5 }))).toMatchObject({ kind: "start", workflow: "other", key: "1.5" });
    expect((await talk(app(({ step }) => step.run("x", () => 1, { retries: Infinity })), { announce: true })).steps[0].retries).toBe(100);
    const odd = undefined as any;
    for (const [fn, says] of [
      [({ step }) => step.waitForEvent("x", { event: "e", match: null as any }), "match is null"],
      [({ step }) => step.waitForEvent("x", { event: "e", match: "" }), "match is empty"], // it would hear every event
      [({ step }) => step.waitForEvent("x", { event: "e", match: { id: 7 } as any }), "match is an object"],
      [({ step }) => step.waitForEvent("x", { event: 7 as any }), "the event is 7"],
      [({ step }) => step.send("x", odd), "the event is undefined"],
      [({ step }) => step.send("x", "e", 1, { id: NaN }), "id is NaN"],
      [({ step }) => step.start("x", odd), "the workflow is undefined"],
      [({ step }) => step.call("x", "other", 1, { service: 7 as any }), "service is 7"],
      [({ step }) => step.run("x", () => 1, { retries: 1.5 }), "retries is 1.5"],
      [({ step }) => step.run("x", () => 1, { retries: -1 }), "retries is -1"],
      [({ step }) => step.run("x", () => 1, { timeout: Infinity }), "Infinity is no length of time"],
      [({ step }) => step.sleep("x", 1e300), "is no length of time"],
      [({ step }) => step.sleep("x", 5n as any), "5 is no length of time"],
      [({ step }) => step.sleepUntil("x", 8.64e15), "no date before the year 10000"],
      [({ step }) => step.run("so many 😀".slice(0, -1), () => 1), "in the middle of a character"],
      [({ step }) => step.run(7 as any, () => 1), "1 to 200 characters"],
    ] as [Workflow["fn"], string][]) {
      const a = await fails(fn);
      expect([says, a.status]).toEqual([says, 422]);
      expect(a.error.message).toContain(says);
    }
    for (const on of [{}, { event: 7 }, { event: 1n }, { cron: "* * * * *", event: "e" }, { cron: "* * * * *", timezone: 1 }, "e"])
      expect(() => workflow("w", { on: on as any }, () => 1)).toThrow("has a trigger that is neither");
    expect(() => workflow("w", { retries: 0.5 }, () => 1)).toThrow("retries is 0.5");
  });

  test("errors keep their name, code and step, and nothing else", async () => {
    const a = await fails(({ step }) => step.run("x", () => { throw Object.assign(new TypeError("no"), { code: 7, request: { password: "secret" } }); }));
    expect(Object.keys(a.error).sort()).toEqual(["code", "message", "name", "stack"]);
    expect(a.error).toMatchObject({ name: "TypeError", message: "no", code: "7" });
    const failed = { id: "x", kind: "run", state: "failed", seq: 1, error: { name: "TypeError", message: "no", code: "7" } };
    let seen: any;
    const b = await talk(app(async ({ step }) => { try { await step.run("x", () => 1); } catch (e) { seen = e; throw new Error("the whole thing failed", { cause: e }); } }), { steps: [failed] });
    expect(seen).toBeInstanceOf(StepError);
    expect([seen.step, seen.code, seen.cause.name]).toEqual(["x", "7", "TypeError"]);
    expect(b).toMatchObject({ status: 422, error: { message: "the whole thing failed", step: "x" } });
    for (const odd of [undefined, null, "text", Object.create(null), Symbol("s"), { message: { toString() { throw 1; } } }])
      expect(await talk(app(() => { throw odd; }))).toMatchObject({ status: 500, error: { message: odd === "text" ? "text" : "The code threw something without a message" } });
  });

  test("when to try again", async () => {
    expect(await fails(({ step }) => step.run("x", () => { throw new RetryAfterError("busy", "2m"); }))).toMatchObject({ retryAfterMs: 120_000 });
    expect(await fails(({ step }) => step.run("x", () => { throw new RetryAfterError("busy", "later"); }))).toMatchObject({ final: true });
  });
});

// ---- servers ----

describe("servers", () => {
  const stop: (() => void)[] = [];
  afterEach(() => { while (stop.length) stop.pop()!(); });
  const slow = app(({ step }) => step.run("slow", async () => { await nap(150); return "ready"; }));

  /** What Kild does: a request, and the bytes of the answer as they come. */
  async function call(base: string, over: any = {}) {
    const body = JSON.stringify(ask(over));
    const res = await fetch(base + PATH, { method: "POST", body, headers: sign(body) });
    const parts: string[] = [], reader = res.body!.getReader(), text = new TextDecoder();
    for (let r = await reader.read(); !r.done; r = await reader.read()) parts.push(text.decode(r.value));
    const lines = parts.join("").trim().split("\n");
    return { status: res.status, mark: res.headers.get("kild-workflows"), parts, body: JSON.parse(lines.pop()!), before: lines.map((l) => JSON.parse(l)) };
  }

  function check(a: Awaited<ReturnType<typeof call>>) {
    expect([a.status, a.mark, a.before]).toEqual([202, "1", [{ doing: "slow" }]]);
    expect(a.parts.length).toBeGreaterThan(3); // signs of life in between
    expect(a.body).toEqual({ status: 206, steps: [{ id: "slow", kind: "run", state: "done", result: "ready" }] });
  }

  test("a slow answer in Bun", async () => {
    const s = Bun.serve({ port: 0, fetch: (r) => slow(r) });
    stop.push(() => s.stop(true));
    check(await call(`http://localhost:${s.port}`, { beatMs: 20 }));
  });

  const node = async (listener: Parameters<typeof createServer>[1]) => {
    const s: Server = createServer(listener!);
    await new Promise<void>((ok) => s.listen(0, "127.0.0.1", ok));
    stop.push(() => s.close());
    return `http://127.0.0.1:${(s.address() as any).port}`;
  };

  test("a slow answer in Node", async () => check(await call(await node((req, res) => void slow(req, res)), { beatMs: 20 })));

  test("which step runs is said as soon as it is known, and once", async () => {
    const late = app(async ({ step }) => { await nap(30); return step.run("slow", () => nap(120).then(() => "ready")); });
    const a = await call(await node((req, res) => void late(req, res)), { beatMs: 40, nameMs: 5 });
    expect([a.status, a.parts[0], a.before]).toEqual([202, " ", [{ doing: "slow" }]]);
    const named = await call(await node((req, res) => void slow(req, res)), { type: "step", step: "slow", steps: [open("slow")], beatMs: 40, nameMs: 5 });
    expect([named.status, named.before]).toEqual([202, []]); // Kild asked for it, and knows
  });

  test.skipIf(!Bun.which("node"))("the source as it is, in a real Node", async () => {
    const p = Bun.spawn(["node", "--input-type=module", "-"], { env: { ...process.env, KILD_WORKFLOW_KEY: KEY }, stdout: "pipe", stderr: "inherit", stdin: new Blob([`
      import { createServer } from "node:http";
      import { serve, workflow } from ${JSON.stringify(new URL("./index.ts", import.meta.url).href)};
      const handler = serve([workflow("w", ({ step }) => step.run("slow", async () => { await new Promise((ok) => setTimeout(ok, 150)); return "ready"; }))]);
      const s = createServer((req, res) => void handler(req, res)).listen(0, "127.0.0.1", () => console.log(String(s.address().port))); // a number has colours where they are forced
    `]) });
    stop.push(() => p.kill());
    const { value } = await p.stdout.getReader().read();
    check(await call(`http://127.0.0.1:${new TextDecoder().decode(value).trim()}`, { beatMs: 20 }));
  });

  test("beside the rest of an Express app", async () => {
    const quick = app(() => "ok");
    const base = await node((req, res) => void quick(req, res, () => res.end("shop")));
    expect(await (await fetch(base + "/shop", { method: "POST", body: "{}" })).text()).toBe("shop");
    expect((await call(base)).body).toEqual({ status: 200, result: "ok" });
    expect((await fetch(base + PATH)).status).toBe(405);
  });

  test("behind a parser of bodies", async () => {
    const quick = app(() => "ok");
    const parsed = (keep: (text: string) => object) => node(async (req, res) => {
      let text = "";
      for await (const part of req) text += part;
      void quick(Object.assign(req, keep(text)), res);
    });
    expect((await call(await parsed((text) => ({ body: JSON.parse(text) })))).body).toMatchObject({ status: 401, error: { code: "body" } });
    expect((await call(await parsed((text) => ({ rawBody: Buffer.from(text), body: {} })))).body).toMatchObject({ status: 200 });
    expect((await call(await parsed((text) => ({ body: text })))).body).toMatchObject({ status: 200 });
  });

  // ---- start and send ----

  function kild(answers: ((body: any) => Response)[]) {
    const got: { path: string; auth: string | null; body: any }[] = [];
    const s = Bun.serve({ port: 0, async fetch(r) {
      const body = await r.json();
      got.push({ path: new URL(r.url).pathname, auth: r.headers.get("authorization"), body });
      return (answers.shift() ?? (() => Response.json({ id: "run_new", created: true })))(body);
    } });
    process.env.KILD_WORKFLOW_URL = `http://localhost:${s.port}/v1/data/workflows/svc_1`;
    process.env.KILD_WORKFLOW_TOKEN = "kdt_test";
    stop.push(() => { s.stop(true); delete process.env.KILD_WORKFLOW_URL; delete process.env.KILD_WORKFLOW_TOKEN; });
    return got;
  }

  test("start and send", async () => {
    const got = kild([]);
    expect(await start("signup", { a: 1 }, { service: "shop", key: "k" })).toEqual({ id: "run_new", created: true });
    await send("go", [1], { match: "7", id: "e" });
    expect(got).toEqual([
      { path: "/v1/data/workflows/svc_1/runs", auth: "Bearer kdt_test", body: { workflow: "signup", service: "shop", data: { a: 1 }, key: "k" } },
      { path: "/v1/data/workflows/svc_1/events", auth: "Bearer kdt_test", body: { name: "go", data: [1], match: "7", id: "e" } },
    ]);
  });

  test("a lost answer is asked for again with the same key", async () => {
    const got = kild([() => new Response("", { status: 503 }), () => new Response("", { status: 429, headers: { "retry-after": "0" } })]);
    await start("signup");
    expect(got.length).toBe(3);
    expect(got[0]!.body.key.length).toBeGreaterThan(20);
    expect(new Set(got.map((g) => g.body.key)).size).toBe(1);
  });

  test("a refusal says why, and is not repeated", async () => {
    const got = kild([() => Response.json({ code: "not_found", detail: "There is no workflow named `x` here." }, { status: 404 })]);
    const e: any = await start("x").catch((e) => e);
    expect(e).toBeInstanceOf(WorkflowError);
    expect([e.status, e.code, e.message, got.length]).toEqual([404, "not_found", "There is no workflow named `x` here.", 1]);
  });

  test("from inside a step it says which run it was", async () => {
    const got = kild([]);
    await talk(app(({ step }) => step.run("x", async () => { await nap(5); await start("other"); })), { run: { id: "run_from", startedAt: "2026-12-28T10:00:00Z" } });
    expect(got[0]!.body.from).toBe("run_from");
  });

  test("numbers and mistakes", async () => {
    const got = kild([]);
    await start("signup", null, { key: 5 });
    await send("go", null, { match: 7n, id: 9 });
    expect(got.map(({ body: { key, match, id } }) => [key, match, id])).toEqual([["5", undefined, undefined], [undefined, "7", "9"]]);
    for (const wrong of [() => start(undefined as any), () => start("x", 1, { key: "" }), () => send("x", 1, { match: null as any }), () => send("x", 1n)])
      await expect(wrong()).rejects.toThrow();
    expect(got.length).toBe(2);
    process.env.KILD_WORKFLOW_URL = "/v1/data/workflows/svc_1";
    const e: any = await send("go").catch((e) => e);
    expect([e.code, e.message.includes("dataapi.public_url")]).toEqual(["no_address", true]);
  });

  test("without the variables", async () => {
    expect(((await send("go").catch((e) => e)) as WorkflowError).code).toBe("no_env");
  });
});

// templates/workflows.yaml is the first thing many people see of this: it has to run as it stands there.
// (TestWorkflowsTemplate in core/templates says that its copy of the SDK is this one.)
test("the template's app runs, lists its workflow and works", async () => {
  const doc: any = Bun.YAML.parse(readFileSync(new URL("../../../../templates/workflows.yaml", import.meta.url), "utf8"));
  const code = doc.services["hello-workflows"].volumes[0].content.replaceAll("$$", "$").replace("./kild-workflows.ts", new URL("./index.ts", import.meta.url).href);
  const app = Bun.spawn([process.execPath, "run", "-"], { stdin: new Blob([code]), env: { ...process.env, PORT: "0", KILD_WORKFLOW_KEY: KEY }, stdout: "pipe", stderr: "inherit" });
  try {
    const said = new TextDecoder().decode((await app.stdout.getReader().read()).value);
    const call = async (over: any): Promise<any> => {
      const body = JSON.stringify(ask({ workflow: "welcome", ...over }));
      return (await fetch(`http://127.0.0.1:${said.match(/port (\d+)/)![1]}${PATH}`, { method: "POST", body, headers: sign(body) })).json();
    };
    expect((await call({ type: "describe" })).workflows).toMatchObject([{ name: "welcome", on: [{ event: "user.created" }] }]);
    const first = await call({ event: { name: "user.created", data: { name: "Ada" }, at: "2026-12-28T10:00:00Z" } });
    expect(first.steps[0]).toMatchObject({ id: "write the letter", state: "done", result: "Hello Ada, good to have you here." });
  } finally {
    app.kill();
    await app.exited;
  }
});
