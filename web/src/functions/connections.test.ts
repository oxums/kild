import { describe, expect, it } from "vitest";
import type { Resource } from "@/api/types";
import type { FunctionConnectionView, FunctionRunnerView, FunctionView } from "./api";
import { accessText, pickLanguage, stagedCount, stagedText } from "./connections";
import { mockConnections } from "./mock-connections";

const connection = (p: Partial<FunctionConnectionView>): FunctionConnectionView => ({ id: "res_1", name: "cache", kind: "kv", access: ["read"], variables: ["KV_URL"], state: "ready", snippets: [], ...p });
const languages = ["rust", "go", "javascript", "python"].map((id) => ({ id, label: id }));

describe("connections", () => {
  it("says what the function may do, or what to use instead", () => {
    expect(accessText(connection({}), false)).toBe("Can read");
    expect(accessText(connection({ access: ["read", "write"] }), false)).toBe("Can read and write");
    expect(accessText(connection({ access: ["publish", "consume"] }), false)).toBe("Can publish and consume");
    expect(accessText(connection({ state: "sql_off" }), false)).toBe("SQL is off");
    expect(accessText(connection({ state: "sql_off" }), true)).toBe("Use its variables");
  });

  it("starts with the language picked last, then the function's own, then the first", () => {
    expect(pickLanguage(languages, "go", { preset: "python" })).toBe("go");
    expect(pickLanguage(languages, "cobol", { preset: "python" })).toBe("python");
    expect(pickLanguage(languages, null, { preset: "bun" })).toBe("javascript");
    expect(pickLanguage(languages, null, { entry: "src/index.ts" })).toBe("javascript");
    expect(pickLanguage(languages, null, { entry: "src/lib.rs" })).toBe("rust");
    expect(pickLanguage(languages, null, { preset: "ruby", entry: "function.rb" })).toBe("rust");
    expect(pickLanguage([], null, {})).toBe("");
  });

  it("counts the references that are not applied yet", () => {
    expect(stagedCount(["res_1", "res_2"], [connection({})])).toBe(1);
    expect(stagedCount(["res_1"], [connection({}), connection({ id: "res_3" })])).toBe(0);
    expect(stagedText(1)).toBe("1 connection is staged. It works once you apply the changes.");
    expect(stagedText(2)).toMatch(/^2 connections are staged\. They work/);
  });
});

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

  it("say why there is no token", () => {
    expect(mockConnections(state, { ...fn, serving: undefined }, wasm).token.state).toBe("not_deployed");
    expect(mockConnections(state, fn, { ...wasm, component: "f/deno", artifacts: false }).token).toMatchObject({ state: "unsupported", reason: expect.stringContaining("f/deno") });
  });
});
