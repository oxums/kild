import { describe, expect, it } from "vitest";
import type { Resource } from "@/api/types";
import type { FunctionRunnerView, FunctionView } from "./api";
import { mockConnections } from "./mock-connections";

describe("the mock's connections", () => {
  const resource = (id: string, kind: string, image?: string) => ({ id, name: id, kind, hostname: id, internalHost: `${id}.internal`, source: image ? { image } : undefined }) as Resource;
  const variable = (name: string, ref: string) => ({ name, value: `\${{ ${ref} }}`, scope: "both" as const });
  const state = {
    resources: { env_1: [resource("fn", "function"), resource("jobs", "queue"), resource("cache", "kv"), resource("db", "database", "postgres:17"), resource("redis", "database", "redis:8"), resource("other", "bucket")] },
    variables: { fn: [variable("JOBS_URL", "jobs.QUEUE_URL"), variable("KV_URL", "cache.KV_URL"), variable("KV_TOKEN", "cache.KV_TOKEN"), variable("DATABASE_URL", "db.DATABASE_URL"), variable("REDIS_URL", "redis.REDIS_URL")] },
  } as unknown as Parameters<typeof mockConnections>[0];
  const fn = { id: "fn", environmentId: "env_1", serving: { id: "dep_1" } } as FunctionView;
  const wasm = { component: "f/wasm", artifacts: true } as FunctionRunnerView;

  it("are what the function's variables refer to", () => {
    const v = mockConnections(state, fn, wasm);
    expect(v.token.state).toBe("ready");
    expect(v.connections.map((c) => [c.name, c.kind, c.state, c.variables])).toEqual([
      ["cache", "kv", "ready", ["KV_URL", "KV_TOKEN"]],
      ["db", "database", "sql_off", ["DATABASE_URL"]],
      ["jobs", "queue", "ready", ["JOBS_URL"]],
      ["redis", "database", "unreachable", ["REDIS_URL"]],
    ]);
    const read = v.connections[0]!.snippets.filter((s) => s.action === "read");
    expect(read.map((s) => s.language)).toEqual(["rust", "go", "javascript", "python"]);
    for (const s of read) {
      expect(s.code).toContain("/v1/data/kv/cache/keys/greeting");
      expect(s.code).toContain("KILD_TOKEN");
    }
  });
});
