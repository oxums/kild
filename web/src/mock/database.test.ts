import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { loadResolved } from "@/settings/store";
import { classifyMock, createMockDatabase, redisArgs } from "./database";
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
});

describe("mock database API", () => {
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
});
