import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Spec } from "./api";
import { mockFunctions } from "./mock";

const git = (path: string): Spec["source"] => ({ kind: "git", repo: "github.com/acme/edge", branch: "main", path });

describe("functions mock", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("fetches a git source when the deploy finishes", async () => {
    const api = mockFunctions();
    const fn = await api.get("res_fn");
    const saved = await api.save("res_fn", { spec: { ...fn.spec, source: git("workers/hello.ts"), origin: { kind: "git", repo: "x", fetchedAt: "" } }, baseRevision: fn.revision, deploy: true });
    expect(saved.function.latest?.state).toBe("building");
    expect(saved.function.spec.origin).toBeUndefined();
    expect((await api.get("res_fn")).code).toBeUndefined();
    vi.advanceTimersByTime(2000);
    const after = await api.get("res_fn");
    expect(after.latest?.state).toBe("active");
    expect(after.serving?.id).toBe(after.latest?.id);
    expect(after.code?.files?.map((f) => f.path)).toEqual(["hello.ts"]);
    expect(after.code?.origin).toMatchObject({ kind: "git", repo: "github.com/acme/edge", branch: "main", path: "workers/hello.ts" });
    expect(after.code?.origin.commit).toMatch(/^[0-9a-f]{40}$/);
  });

  it("fails a missing path with what, why and how to fix", async () => {
    const api = mockFunctions();
    const fn = await api.get("res_fn");
    await api.save("res_fn", { spec: { ...fn.spec, source: git("workers/missing.ts") }, deploy: true });
    vi.advanceTimersByTime(2000);
    const after = await api.get("res_fn");
    expect(after.latest?.state).toBe("failed");
    expect(after.latest?.message).toMatch(/workers\/missing\.ts is not in github\.com\/acme\/edge@main.*redeploy/);
  });

  it("refuses a git source on the process runner", async () => {
    const api = mockFunctions();
    const fn = await api.get("res_fn");
    const body = { spec: { ...fn.spec, source: git("workers") }, runner: "cmp_fsource", deploy: true };
    await expect(api.check("res_fn", body)).rejects.toMatchObject({ status: 422, code: "source_needs_isolate" });
    await expect(api.save("res_fn", body)).rejects.toMatchObject({ code: "source_needs_isolate" });
  });

  it("clears the fetched code on a manual save", async () => {
    const api = mockFunctions();
    const fn = await api.get("res_fn");
    await api.save("res_fn", { spec: { ...fn.spec, source: git("") }, deploy: true });
    vi.advanceTimersByTime(2000);
    const fetched = await api.get("res_fn");
    expect(fetched.code?.files?.map((f) => f.path)).toEqual(["worker.ts", "lib/util.ts"]);
    const manual = await api.save("res_fn", { spec: { ...fetched.spec, source: { kind: "manual" } }, deploy: true });
    expect(manual.function.code).toBeUndefined();
    expect(manual.function.spec.origin).toBeUndefined();
  });

  it("reports a broken file in the check", async () => {
    const api = mockFunctions();
    const fn = await api.get("res_fn");
    const res = await api.check("res_fn", { spec: { ...fn.spec, files: [{ path: "index.ts", content: "ok\nthis is a syntax error" }] } });
    expect(res.errors?.[0]).toMatch(/^index\.ts:2:/);
  });
});
