import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { loadResolved } from "@/settings/store";
import { classifyMock, createMockDatabase, redisArgs, sqlStatements } from "./database";
import { mockServer, startMock, stopMock } from "./index";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  vi.useFakeTimers();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0)]);
});
afterEach(() => {
  stopMock();
  vi.useRealTimers();
});

async function go<T>(p: Promise<T>): Promise<T> {
  p.catch(() => {});
  await vi.advanceTimersByTimeAsync(1);
  return p;
}
async function problem(p: Promise<unknown>): Promise<ApiError> {
  const err = await go(p).then(
    () => null,
    (e: unknown) => e,
  );
  expect(err).toBeInstanceOf(ApiError);
  return err as ApiError;
}

function setup() {
  startMock();
  const server = mockServer()!;
  return { api: createMockDatabase(server), server };
}

describe("classifyMock (mirrors core/dbx)", () => {
  it("SQL", () => {
    expect(classifyMock("postgres", "SELECT * FROM users")).toEqual({ write: false, dangerous: false });
    expect(classifyMock("postgres", "select 'drop table x'")).toEqual({ write: false, dangerous: false });
    expect(classifyMock("postgres", "-- delete from users\nSELECT 1").write).toBe(false);
    expect(classifyMock("postgres", "DROP TABLE users")).toMatchObject({ write: true, dangerous: true, reason: "DROP TABLE removes the table and all its rows." });
    expect(classifyMock("postgres", "truncate orders").dangerous).toBe(true);
    expect(classifyMock("postgres", "DELETE FROM users")).toMatchObject({ dangerous: true, reason: "DELETE without WHERE removes every row in the table." });
    expect(classifyMock("postgres", "DELETE FROM users WHERE id = 1")).toMatchObject({ write: true, dangerous: false, reason: "DELETE removes rows." });
    expect(classifyMock("mysql", "UPDATE users SET plan = 'pro'").dangerous).toBe(true);
    expect(classifyMock("postgres", "INSERT INTO users (email) VALUES ('a')")).toMatchObject({ write: true, dangerous: false, reason: "INSERT adds rows." });
    expect(classifyMock("postgres", "SELECT * FROM users FOR UPDATE").write).toBe(true);
    expect(classifyMock("postgres", "EXPLAIN SELECT 1").write).toBe(false);
    expect(classifyMock("postgres", "EXPLAIN ANALYZE DELETE FROM x WHERE a=1").write).toBe(true);
    expect(classifyMock("postgres", "ALTER TABLE users DROP COLUMN name").dangerous).toBe(true);
    expect(classifyMock("postgres", "GRANT ALL ON users TO bob").dangerous).toBe(true);
    expect(classifyMock("postgres", "FROBNICATE").write).toBe(true);
    expect(sqlStatements("select 1; select 2;")).toHaveLength(2);
  });
  it("Redis", () => {
    expect(classifyMock("redis", "GET user:1")).toEqual({ write: false, dangerous: false });
    expect(classifyMock("redis", "flushall").dangerous).toBe(true);
    expect(classifyMock("redis", "DEL user:*")).toMatchObject({ dangerous: true });
    expect(classifyMock("redis", "DEL user:1")).toMatchObject({ write: true, dangerous: false, reason: "DEL deletes keys." });
    expect(classifyMock("redis", "SET a b")).toMatchObject({ write: true, dangerous: false });
    expect(classifyMock("redis", 'GET "unclosed')).toMatchObject({ write: true });
    expect(redisArgs('GET "a\\"b"')).toEqual(["GET", 'a"b']);
    expect(redisArgs("  ")).toEqual([]);
    expect(redisArgs(" GET a  ")).toEqual(["GET", "a"]);
    expect(redisArgs('SET "a b" \'c\'')).toEqual(["SET", "a b", "c"]);
  });
  it("Mongo", () => {
    expect(classifyMock("mongo", '{"find":"users","filter":{}}')).toEqual({ write: false, dangerous: false });
    expect(classifyMock("mongo", '{"drop":"posts"}')).toMatchObject({ dangerous: true });
    expect(classifyMock("mongo", '{"delete":"users","deletes":[{"q":{}}]}')).toMatchObject({ dangerous: true });
    expect(classifyMock("mongo", '{"delete":"users","deletes":[{"q":{"a":1}}]}')).toMatchObject({ dangerous: false, write: true });
    expect(classifyMock("mongo", '{"aggregate":"x","pipeline":[{"$out":"y"}]}').write).toBe(true);
    expect(classifyMock("mongo", "not json").write).toBe(true);
    expect(classifyMock("", "x").write).toBe(true);
  });
});

describe("mock database API", () => {
  it("describes a Postgres database with pooling and browses a table in pages", async () => {
    const { api } = setup();
    const v = await go(api.database("res_pg"));
    expect(v).toMatchObject({ engine: "postgres", running: true, explorer: true, extensions: true, version: "17" });
    expect(v.pooling?.enabled).toBe(false);
    const objs = await go(api.objects("res_pg"));
    expect(objs.map((o) => o.name)).toContain("users");
    const p1 = await go(api.browse("res_pg", { schema: "public", name: "users", limit: 100 }));
    expect(p1.rows).toHaveLength(100);
    expect(p1.next).toBe("100");
    const p2 = await go(api.browse("res_pg", { schema: "public", name: "users", limit: 100, cursor: p1.next }));
    expect(p2.rows[0]![0]).toBe(101);
  });

  it("refuses writes in Read-only mode and asks for the name on dangerous ones", async () => {
    const { api } = setup();
    expect((await problem(api.query("res_pg", { query: "DELETE FROM users WHERE id = 1" }))).code).toBe("db_read_only");
    expect((await problem(api.query("res_pg", { query: "DROP TABLE orders", write: true, confirm: "yes" }))).code).toBe("confirmation_required");
    const ok = await go(api.query("res_pg", { query: "DROP TABLE orders", write: true, confirm: "Postgres" }));
    expect(ok.classification.dangerous).toBe(true);
    expect((await go(api.objects("res_pg"))).map((o) => o.name)).not.toContain("orders");
    expect((await problem(api.query("res_pg", { query: "SELECT * FROM orders" }))).message).toMatch(/does not exist/);
    expect((await problem(api.query("res_pg", { query: "select 1; select 2" }))).code).toBe("db_multiple_statements");
  });

  it("browses Redis keys with a pattern and shows a key's value", async () => {
    const { api } = setup();
    const keys = await go(api.browse("res_redis", { name: "db0", pattern: "user:*", limit: 10 }));
    expect(keys.columns.map((c) => c.name)).toEqual(["key", "type", "ttl", "size"]);
    expect(keys.rows).toHaveLength(10);
    expect(keys.next).toBeDefined();
    const h = await go(api.browse("res_redis", { name: "db0", key: "user:1" }));
    expect(h.columns.map((c) => c.name)).toEqual(["field", "value"]);
    const out = await go(api.query("res_redis", { query: "SET hello world", write: true, confirm: "yes" }));
    expect(out.result.rows).toEqual([["OK"]]);
    expect((await go(api.query("res_redis", { query: "GET hello" }))).result.rows).toEqual([["world"]]);
  });

  it("lists extensions with image variants and stages the switch", async () => {
    const { api, server } = setup();
    const xs = await go(api.extensions("res_pg"));
    const vec = xs.find((x) => x.name === "vector")!;
    expect(vec).toMatchObject({ available: false, image: "pgvector/pgvector:pg17" });
    const out = await go(api.setExtension("res_pg", "vector", { enabled: true }));
    expect(out).toMatchObject({ state: "staged", image: "pgvector/pgvector:pg17" });
    expect(server.view("env_staging").changeset?.changes.some((c) => c.resourceId === "res_pg" && c.path === "source")).toBe(true);
    expect((await problem(api.setExtension("res_pg", "citext", { enabled: false }))).code).toBe("confirmation_required");
    expect((await go(api.setExtension("res_pg", "citext", { enabled: true }))).state).toBe("enabled");
    expect((await go(api.extensions("res_pg"))).find((x) => x.name === "citext")?.installedVersion).toBe("1.6");
  });

  it("stages a pooler on, retunes it, and takes it away again", async () => {
    const { api, server } = setup();
    const on = await go(api.setPooling("res_pg", { enabled: true, mode: "session" }));
    expect(on.pooling).toMatchObject({ enabled: true, name: "Postgres-pooler", mode: "session" });
    const pooler = server.draftResources("env_staging").find((r) => r.id === on.pooling.resourceId);
    expect(pooler?.source?.image).toMatch(/pgbouncer/);
    const tuned = await go(api.setPooling("res_pg", { enabled: true, defaultPoolSize: 40 }));
    expect(tuned.pooling.defaultPoolSize).toBe(40);
    const off = await go(api.setPooling("res_pg", { enabled: false }));
    expect(off.pooling.enabled).toBe(false);
    expect(server.draftResources("env_staging").some((r) => r.id === on.pooling.resourceId)).toBe(false);
    expect(server.view("env_staging").changeset?.changes.some((c) => c.resourceId === "res_pg") ?? false).toBe(false);
  });

  it("says why when the database isn't running or isn't a database", async () => {
    const { api } = setup();
    expect((await problem(api.objects("res_web"))).code).toBe("not_a_database");
  });
});
