import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { loadResolved } from "@/settings/store";
import { startMock, stopMock } from "./index";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  vi.useFakeTimers();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.mock.api_failure_rate", 0), set("ui.mock.component_crash_every", 0)]);
});
afterEach(() => {
  stopMock();
  vi.useRealTimers();
});

const run = async <T>(p: Promise<T>) => {
  await vi.advanceTimersByTimeAsync(1000);
  return p;
};
const fails = async (p: Promise<unknown>) => {
  const r = p.catch((e: unknown) => e);
  await vi.advanceTimersByTimeAsync(1000);
  return (await r) as ApiError;
};

describe("component default hand-over", () => {
  it("refuses the only instance while resources use it", async () => {
    const { api } = startMock();
    const usage = await run(api.componentUsage("cmp_buildkit"));
    expect(usage.count).toBeGreaterThan(0);
    const err = await fails(api.setComponentEnabled("cmp_buildkit", false));
    expect(err.code).toBe("component_in_use");
  });
});
