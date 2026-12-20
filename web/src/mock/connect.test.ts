import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { isLive } from "@/connect/logic";
import { loadResolved } from "@/settings/store";
import { mockConnect } from "./connect";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

let t = 1_000_000_000;
const now = () => t;
beforeEach(() => {
  vi.useFakeTimers();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0)]);
});
afterEach(() => vi.useRealTimers());

const run = async <T>(p: Promise<T>) => {
  await vi.advanceTimersByTimeAsync(1000);
  return p;
};

describe("mock kild connect", () => {
  it("lists live, quiet and never-seen devices, yours and a teammate's, newest first", async () => {
    const i = await run(mockConnect(now).info("env_prod"));
    expect(i).toMatchObject({ available: true, canManage: true, command: "kild connect production --project example-project" });
    expect(i.tunnel).toMatch(/:\d+$/);
    const d = i.devices!;
    expect(d.map((x) => Date.parse(x.createdAt))).toEqual([...d.map((x) => Date.parse(x.createdAt))].sort((a, b) => b - a));
    expect(d.some((x) => x.mine) && d.some((x) => !x.mine)).toBe(true);
    expect(d.filter((x) => isLive(x.lastSeenAt, t))).toHaveLength(2);
    expect(d.some((x) => !x.lastSeenAt)).toBe(true);
    expect(d.some((x) => x.lastSeenAt && !isLive(x.lastSeenAt, t))).toBe(true);
    expect(d.find((x) => x.mode === "tunnel")?.address).toMatch(/^10\.249\.\d+\.\d+$/);
  });

  it("says why ports mode can't work on staging, and has no devices on side-quest", async () => {
    const c = mockConnect(now);
    expect((await run(c.info("env_staging"))).gateway).toMatch(/sshgw\.listen/);
    expect((await run(c.info("env_sq"))).devices).toEqual([]);
  });

  it("reads the switch and the modes from the settings store", async () => {
    loadResolved([set("connect.environment.enabled", false), set("connect.environment.modes", "tunnel")]);
    expect(await run(mockConnect(now).info("env_prod"))).toMatchObject({ enabled: false, modes: "tunnel" });
  });

  it("removes a revoked device, and answers 404 for one already gone", async () => {
    const c = mockConnect(now);
    const id = (await run(c.info("env_prod"))).devices![0]!.id;
    await run(c.revoke(id));
    expect((await run(c.info("env_prod"))).devices!.some((x) => x.id === id)).toBe(false);
    const err = await run(c.revoke(id).catch((e: unknown) => e));
    expect(err).toBeInstanceOf(ApiError);
    expect(err).toMatchObject({ status: 404, code: "not_found" });
  });
});
