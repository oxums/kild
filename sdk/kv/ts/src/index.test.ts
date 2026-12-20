import { afterAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { KV, KVError, KVNetworkError, envNames } from "./index";

type Rec = { method: string; path: string; rawPath: string; query: URLSearchParams; headers: Headers; body: Uint8Array };
const BASE = "/v1/data/kv/s1";
const quick = { backoffBaseMs: 1, backoffMaxMs: 2 };

function fake(handler: (r: Rec, n: number) => Response | Promise<Response>, opts = {}) {
  const calls: Rec[] = [];
  const server = Bun.serve({
    port: 0,
    idleTimeout: 0,
    async fetch(req) {
      const u = new URL(req.url);
      const rec = {
        method: req.method, rawPath: u.pathname, path: decodeURIComponent(u.pathname).slice(BASE.length),
        query: u.searchParams, headers: req.headers, body: new Uint8Array(await req.arrayBuffer()),
      };
      calls.push(rec);
      return handler(rec, calls.length);
    },
  });
  servers.push(server);
  const kv = new KV(`http://localhost:${server.port}${BASE}/`, "kdt_test", { ...quick, ...opts });
  return { kv, calls };
}
const servers: { stop(close?: boolean): void }[] = [];
afterAll(() => servers.forEach((s) => s.stop(true)));

const json = (v: unknown, status = 200, headers: Record<string, string> = {}) =>
  new Response(JSON.stringify(v), { status, headers: { "content-type": "application/json", ...headers } });
const problem = (status: number, code: string, extra: Record<string, unknown> = {}, headers: Record<string, string> = {}) =>
  json({ status, code, title: "t " + code, detail: "d " + code, ...extra }, status, { ...headers, "content-type": "application/problem+json" });
const text = (b: Uint8Array) => new TextDecoder().decode(b);
const enc = new TextEncoder();
const sse = (body: string, keepOpen = false) =>
  new Response(new ReadableStream({ start(c) { if (body) c.enqueue(enc.encode(body)); if (!keepOpen) c.close(); } }), {
    headers: { "content-type": "text/event-stream" },
  });

describe("env names", () => {
  test("follow the shared rule in sdk/envnames.json", () => {
    const v = JSON.parse(readFileSync(new URL("../../../envnames.json", import.meta.url), "utf8"));
    const cases = v.cases.filter((c: any) => c.kind === "kv");
    expect(cases.length).toBeGreaterThan(0);
    for (const c of cases) expect([c.name, envNames(c.name)]).toEqual([c.name, { url: c.url, token: c.token }]);
  });
  test("fromEnv names the missing variable and the fix", () => {
    expect(() => KV.fromEnv("sessions", {}, {})).toThrow(/SESSIONS_KV_URL.*canvas.*redeploy/);
    expect(() => KV.fromEnv("sessions", {}, { SESSIONS_KV_URL: "http://x" })).toThrow(/SESSIONS_KV_TOKEN/);
    expect(KV.fromEnv("sessions_kv", {}, { SESSIONS_KV_URL: "http://x/kv/", SESSIONS_KV_TOKEN: "t" }).url).toBe("http://x/kv");
    expect(KV.fromEnv(undefined, {}, { KV_URL: "http://y", KV_TOKEN: "t" }).url).toBe("http://y");
  });
});

describe("keys", () => {
  test("put sends conditions, ttl and content type; get reads the headers", async () => {
    const f = fake((r) => r.method === "PUT"
      ? json({ version: 9, expiresAt: 5000 })
      : new Response('{"n":1}', { headers: { "content-type": "application/json", etag: '"9"', "kild-version": "9", "kild-expires-at": "5000" } }));
    expect(await f.kv.put("k", { n: 1 }, { ttl: 1.5, ifVersion: 3, keepTtl: true })).toEqual({ version: 9, expiresAt: 5000 });
    const p = f.calls[0];
    expect([p.path, p.query.toString(), text(p.body)]).toEqual(["/keys/k", "ttl=2", '{"n":1}']);
    expect(p.headers.get("authorization")).toBe("Bearer kdt_test");
    expect(p.headers.get("if-match")).toBe('"3"');
    expect(p.headers.get("kild-keep-ttl")).toBe("1");
    expect(p.headers.get("content-type")).toBe("application/json");
    await f.kv.put("k", new Uint8Array([0, 1]), { ifAbsent: true });
    expect(f.calls[1].headers.get("if-none-match")).toBe("*");
    expect(f.calls[1].headers.get("content-type")).toBe("application/octet-stream");
    expect(f.calls[1].query.toString()).toBe("");
    const e = (await f.kv.get("k"))!;
    expect([e.json(), e.version, e.expiresAt, e.contentType]).toEqual([{ n: 1 }, 9, 5000, "application/json"]);
    await expect(f.kv.put("k", "x", { ifAbsent: true, ifVersion: 1 })).rejects.toThrow(/cannot be combined/);
    await expect(f.kv.put("k", "x", { ttl: -1 })).rejects.toThrow(/not a positive/);
  });

  test("a missing key is null; a plain 404 (wrong url) is an error", async () => {
    const f = fake((_r, n) => (n === 1 ? problem(404, "not_found") : new Response("no such page", { status: 404 })));
    expect(await f.kv.get("gone")).toBeNull();
    await expect(f.kv.get("gone")).rejects.toBeInstanceOf(KVError);
  });

  test("edge: keys with spaces, %, #, ? and unicode round-trip, / stays literal", async () => {
    const f = fake(() => new Response(""));
    const keys = ["a b", "100%", "x#y", "q?z=1&b", "ünï/cødé ✓", "dir/sub key/+plus"];
    for (const k of keys) await f.kv.get(k);
    keys.forEach((k, i) => {
      expect(f.calls[i].path).toBe("/keys/" + k);
      expect(f.calls[i].rawPath.split("/").length).toBe((BASE + "/keys/" + k).split("/").length);
      expect(f.calls[i].query.toString()).toBe("");
    });
  });

  test("412 carries currentVersion and is not retried", async () => {
    const f = fake(() => problem(412, "version_mismatch", { currentVersion: 7 }));
    const err = await f.kv.put("k", "v", { ifVersion: 3 }).catch((e) => e);
    expect(err).toBeInstanceOf(KVError);
    expect([err.versionMismatch, err.code, err.currentVersion, err.index]).toEqual([true, "version_mismatch", 7, -1]);
    const d = await f.kv.delete("k", { ifVersion: 3 }).catch((e) => e);
    expect(d.versionMismatch).toBe(true);
    expect(f.calls[1].headers.get("if-match")).toBe('"3"');
    expect(f.calls.length).toBe(2);
  });

  test("delete in a namespace", async () => {
    const f = fake(() => json({ deleted: true }));
    expect(await f.kv.namespace("tenant 1").delete("k")).toBe(true);
    expect([f.calls[0].method, f.calls[0].query.get("ns")]).toEqual(["DELETE", "tenant 1"]);
    expect(f.kv.ns).toBe("");
  });

  test("reads retry 429 (Retry-After), 503 and network errors", async () => {
    const f = fake((_r, n) => (n === 1 ? problem(429, "rate_limited", {}, { "retry-after": "0" }) : n === 2 ? problem(503, "store_unavailable") : new Response("v")));
    expect((await f.kv.get("k"))!.text()).toBe("v");
    expect(f.calls.length).toBe(3);
    let n = 0;
    const kv = new KV("http://x/kv", "t", { ...quick, fetch: (async () => { if (++n === 1) throw new TypeError("socket closed"); return new Response("v"); }) as any });
    expect((await kv.get("k"))!.text()).toBe("v");
    expect(n).toBe(2);
  });
});

describe("edge: incr never counts twice", () => {
  test("429 is retried, 503 is not", async () => {
    const a = fake((_r, n) => (n === 1 ? problem(429, "rate_limited") : json({ value: 5, version: 2 })));
    expect(await a.kv.incr("hits", 5, { ttl: 60 })).toEqual({ value: 5, version: 2 });
    expect(text(a.calls[0].body)).toBe('{"delta":5,"ttl":60}');
    expect(a.calls.length).toBe(2);
    const b = fake(() => problem(503, "store_unavailable"));
    await expect(b.kv.incr("hits")).rejects.toBeInstanceOf(KVError);
    expect(b.calls.length).toBe(1);
  });
  test("a failure after the request left is not retried; one that never left is", async () => {
    let n = 0;
    const after = new KV("http://x/kv", "t", { ...quick, fetch: (async () => { n++; throw new TypeError("socket closed"); }) as any });
    const err = await after.incr("hits").catch((e) => e);
    expect([err instanceof KVNetworkError, err.sent, n]).toEqual([true, true, 1]);
    n = 0;
    const refused = new KV("http://x/kv", "t", {
      ...quick,
      fetch: (async () => { if (++n < 3) throw Object.assign(new TypeError("fetch failed"), { cause: { code: "ECONNREFUSED" } }); return json({ value: 1, version: 1 }); }) as any,
    });
    expect((await refused.incr("hits")).value).toBe(1);
    expect(n).toBe(3);
  });
  test("409 not_a_number", async () => {
    const f = fake(() => problem(409, "not_a_number"));
    const err = await f.kv.incr("k").catch((e) => e);
    expect([err.status, err.code]).toEqual([409, "not_a_number"]);
  });
});

describe("lists and bulk", () => {
  test("the iterator follows cursors, decodes values and stops on an empty cursor", async () => {
    const f = fake((r) => r.query.get("cursor") === "c1"
      ? json({ keys: [{ key: "c", version: 3, contentType: "application/octet-stream", data: btoa("\xff") }] })
      : json({ keys: [
        { key: "a", version: 1, size: 7, contentType: "application/json", value: { n: 1 } },
        { key: "b", version: 2, expiresAt: 9000, contentType: "text/plain", text: "hi" },
      ], cursor: "c1" }));
    const got: string[] = [];
    for await (const k of f.kv.keys({ prefix: "a%_", limit: 2, values: true })) got.push(`${k.key}=${Array.from(k.value!)}@${k.version}/${k.expiresAt}`);
    expect(got).toEqual([`a=${Array.from(enc.encode('{"n":1}'))}@1/0`, "b=104,105@2/9000", "c=255@3/0"]);
    expect(f.calls[0].query.toString()).toBe("prefix=a%25_&limit=2&values=1");
    expect(f.calls.length).toBe(2);
  });
  test("a repeated cursor stops the iterator", async () => {
    const f = fake(() => json({ keys: [], cursor: "same" }));
    const err = await (async () => { for await (const _ of f.kv.keys()) { /* none */ } })().catch((e) => e);
    expect(String(err)).toContain("same cursor");
    expect(f.calls.length).toBe(2);
  });
  test("bulkGet keeps request order with null for missing", async () => {
    const f = fake(() => json({ entries: [{ key: "a", found: true, version: 4, contentType: "text/plain", text: "x" }, { key: "b", found: false }] }));
    const es = await f.kv.bulkGet(["a", "b"]);
    expect([es[0]!.text(), es[0]!.version, es[1]]).toEqual(["x", 4, null]);
    expect([f.calls[0].path, text(f.calls[0].body)]).toEqual(["/bulk/get", '{"keys":["a","b"]}']);
  });
  test("bulk wire shape and 412 index", async () => {
    const f = fake((_r, n) => (n === 1 ? json({ versions: [5, 6, 7] }) : problem(412, "version_mismatch", { index: 1, currentVersion: 4 })));
    expect(await f.kv.bulk([
      { op: "put", key: "a", value: { n: 1 }, ttl: 10, ifAbsent: true },
      { op: "put", key: "b", value: new Uint8Array([1]), ifVersion: 2 },
      { op: "delete", key: "c" },
    ])).toEqual([5, 6, 7]);
    expect(JSON.parse(text(f.calls[0].body)).ops).toEqual([
      { op: "put", key: "a", value: { n: 1 }, contentType: "application/json", ttl: 10, ifAbsent: true },
      { op: "put", key: "b", ifVersion: 2, data: "AQ==", contentType: "application/octet-stream" },
      { op: "delete", key: "c" },
    ]);
    const err = await f.kv.bulk([{ op: "delete", key: "a", ifVersion: 3 }, { op: "delete", key: "b", ifVersion: 3 }]).catch((e) => e);
    expect([err.versionMismatch, err.index, err.currentVersion]).toEqual([true, 1, 4]);
  });
  test("expire and stats", async () => {
    const f = fake((r) => (r.path === "" ? json({ keys: 3, sizeBytes: 40, version: 12 }) : json({ version: 8, expiresAt: 0 })));
    expect(await f.kv.expire("k", 0)).toEqual({ version: 8, expiresAt: 0 });
    expect([f.calls[0].path, text(f.calls[0].body)]).toEqual(["/expire/k", '{"ttl":0}']);
    expect(await f.kv.stats()).toEqual({ keys: 3, sizeBytes: 40, version: 12 });
  });
});

describe("watch", () => {
  test("edge: parses ids, comments and CR/LF, resumes after the last delivered event, ends on resync", async () => {
    const f = fake((_r, n) => n === 1
      ? sse(': ping\r\n\r\nid: 5\r\nevent: put\r\ndata: {"key":"a","ns":"",\r\ndata: "version":5,"expiresAt":7000}\r\n\r\nid: 6\nevent: delete\ndata: {"key":"b","version":6}\n')
      : sse('retry: 1\nid: 6\nevent: delete\ndata: {"key":"b","version":6}\n\nid: 7\revent: resync\rdata: {}\r\r'));
    const errs: unknown[] = [];
    const got: string[] = [];
    for await (const ev of f.kv.watch({ prefix: "p/", since: 4, onError: (e) => errs.push(e) })) got.push(`${ev.type} ${ev.key} ${ev.version} ${ev.expiresAt}`);
    expect(got).toEqual(["put a 5 7000", "delete b 6 0", "resync  7 0"]);
    expect(f.calls[0].query.toString()).toBe("prefix=p%2F&since=4");
    expect(f.calls[0].headers.get("last-event-id")).toBeNull();
    expect(f.calls[0].headers.get("accept")).toBe("text/event-stream");
    expect(f.calls[1].query.toString()).toBe("prefix=p%2F");
    expect(f.calls[1].headers.get("last-event-id")).toBe("5");
    expect(errs.length).toBe(1);
    expect(String(errs[0])).toContain("after version 5");
  });
  test("edge: a silent connection is dropped after the idle time and resumed", async () => {
    const f = fake((_r, n) => (n === 1 ? sse("", true) : sse("id: 3\nevent: resync\n\n")), { watchIdleMs: 50 });
    const errs: unknown[] = [];
    const got = [];
    for await (const ev of f.kv.watch({ since: 2, onError: (e) => errs.push(e) })) got.push(ev);
    expect(got.map((e) => [e.type, e.version])).toEqual([["resync", 3]]);
    expect(String(errs[0])).toContain("no data for");
  });
  test("410 too_old throws; a watch from now starts at the store version", async () => {
    const f = fake((r) => (r.path === "" ? json({ keys: 0, sizeBytes: 0, version: 41 }) : problem(410, "too_old")));
    const err = await (async () => { for await (const _ of f.kv.namespace("t").watch()) { /* none */ } })().catch((e) => e);
    expect(err.tooOld).toBe(true);
    expect(f.calls[1].query.toString()).toBe("ns=t&since=41");
  });
  test("503 reconnects, 501 no_watch throws, break stops", async () => {
    const f = fake((_r, n) => (n === 1 ? problem(503, "store_unavailable", {}, { "retry-after": "0" }) : sse('id: 9\nevent: clear\ndata: {"ns":"","version":9}\n\n', true)));
    for await (const ev of f.kv.watch({ since: 1 })) {
      expect([ev.type, ev.version]).toEqual(["clear", 9]);
      break;
    }
    expect(f.calls.length).toBe(2);
    const g = fake(() => problem(501, "no_watch"));
    const err = await (async () => { for await (const _ of g.kv.watch({ since: 1 })) { /* none */ } })().catch((e) => e);
    expect(err.code).toBe("no_watch");
  });
});
