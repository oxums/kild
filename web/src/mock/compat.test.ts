import { afterEach, beforeEach, describe, expect, it } from "vitest";
import type { Resource } from "@/api/types";
import { loadResolved } from "@/settings/store";
import { createMockCompat } from "./compat";
import { mockServer, startMock, stopMock } from "./index";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });
const res = (id: string, kind: "kv" | "queue", compat: object) => ({ id, name: id, kind, environmentId: "env_prod", hostname: id, config: { compat }, references: [], volumes: [] }) as unknown as Resource;

beforeEach(() => {
  sessionStorage.clear();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.mock.api_failure_rate", 0)]);
  startMock();
  mockServer()!.state.resources.env_prod!.push(res("cache", "kv", { enabled: true, public: true }), res("jobs", "queue", { enabled: true, fifo: true }), res("idle", "kv", {}));
});
afterEach(() => stopMock());

describe("mock connection strings", () => {
  it("has a primary key while on, and masks it until revealed", async () => {
    const c = createMockCompat(mockServer()!);
    const v = await c.get("cache");
    expect(v.keys).toHaveLength(1);
    expect(v.keys[0]).toMatchObject({ name: "First key", primary: true });
    expect(v.variables.find((x) => x.name === "REDIS_URL")!.value).toContain("••••");
    const s = await c.reveal("cache");
    expect(s.values.REDIS_URL).toMatch(/^redis:\/\/default:mock\w+@kv-cache\.internal:6379\/0$/);
    expect(s.values.REDIS_PUBLIC_URL).toMatch(/^rediss:/);
    expect((await c.reveal("jobs")).values.SQS_QUEUE_URL).toMatch(/\/jobs\.fifo$/);
  });
  it("has none while off, or before the deploy", async () => {
    const c = createMockCompat(mockServer()!);
    expect((await c.get("idle")).keys).toEqual([]);
    await expect(c.reveal("idle")).rejects.toMatchObject({ code: "compat_not_on" });
    await expect(c.get("staged-only")).rejects.toMatchObject({ status: 404 });
  });
  it("rotates beside the old key, and always keeps one primary", async () => {
    const c = createMockCompat(mockServer()!);
    const first = (await c.get("cache")).keys[0]!;
    const r = await c.rotate("cache", false);
    expect(r.old).toBe(first.id);
    expect((await c.reveal("cache", first.id)).key.primary).toBe(false); // still works
    await c.createKey("cache", { name: "reports", permission: "read" });
    const out = await c.revoke("cache", r.key.id, false);
    expect(out.key.id).toBe(first.id); // the read-only one can't be primary
    await c.revoke("cache", first.id, false);
    expect((await c.get("cache")).keys.filter((k) => k.primary)).toHaveLength(1);
    await expect(c.createKey("jobs", { permission: "read" })).rejects.toMatchObject({ code: "queue_key_permission" });
  });
  it("tells the environment when keys change", async () => {
    const seen: string[] = [];
    const server = mockServer()!;
    const publish = server.publish.bind(server);
    server.publish = ((...a: Parameters<typeof publish>) => (seen.push(`${a[0]} ${a[1]} ${a[2]}`), publish(...a))) as typeof publish;
    await createMockCompat(server).createKey("cache", { name: "x" });
    expect(seen).toContain("env.env_prod compat.updated cache");
  });
});
