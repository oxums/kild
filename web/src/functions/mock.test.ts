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

  const head = (last: number[]) => new Uint8Array([0x00, 0x61, 0x73, 0x6d, ...last]);
  const component = new File([head([0x0d, 0, 1, 0]), "more"], "app.wasm");
  const wasmFn = async (api: ReturnType<typeof mockFunctions>, p: object = {}) => (await api.create("env_prod", { name: "hello", runner: "cmp_wasm", ...p })).function;
  /** Runs an upload to its end: its progress moves on timers. */
  const finish = async <T>(p: Promise<T>) => {
    const done = p.then(
      (v) => ({ v }),
      (e: unknown) => ({ e }),
    );
    await vi.advanceTimersByTimeAsync(2000);
    const r = await done;
    if ("e" in r) throw r.e;
    return r.v;
  };

  it("starts a component function with the starter, and replaces it with an upload", async () => {
    const api = mockFunctions();
    const fn = await wasmFn(api);
    expect(fn.spec).toMatchObject({ artifact: { name: "starter.wasm" } });
    expect(fn.spec.files).toBeUndefined();
    const sent: number[] = [];
    const res = await finish(api.putArtifact(fn.id, component, { onProgress: (n) => sent.push(n) }));
    expect(sent.at(-1)).toBe(component.size);
    expect(res.function.spec.artifact).toMatchObject({ name: "app.wasm", size: 12 });
    expect(res.deployment?.state).toBe("building");
    expect((await api.artifact(fn.id)).size).toBe(12);
  });

  it("refuses what is not a component, and files runners refuse components", async () => {
    const api = mockFunctions();
    const fn = await wasmFn(api);
    await expect(finish(api.putArtifact(fn.id, new File([head([1, 0, 0, 0])], "mod.wasm")))).rejects.toMatchObject({ status: 422, detail: expect.stringMatching(/core WebAssembly module/) });
    await expect(finish(api.uploadArtifact("res_fn", component))).rejects.toMatchObject({ code: "runner_takes_files" });
    await expect(finish(api.uploadArtifact("res_fn", component, { runner: "cmp_wasm" }))).resolves.toMatchObject({ name: "app.wasm" });
    await expect(api.save(fn.id, { spec: { ...fn.spec, artifact: undefined, files: [{ path: "index.ts", content: "" }] } })).rejects.toMatchObject({ detail: expect.stringMatching(/not source files/) });
    await expect(api.save(fn.id, { spec: fn.spec, runner: "cmp_deno" })).rejects.toMatchObject({ detail: expect.stringMatching(/pick f\/wasm/) });
  });

  it("can stop an upload", async () => {
    const api = mockFunctions();
    const fn = await wasmFn(api);
    const ac = new AbortController();
    const p = api.putArtifact(fn.id, component, { signal: ac.signal });
    ac.abort();
    await expect(finish(p)).rejects.toMatchObject({ name: "AbortError" });
    expect((await api.get(fn.id)).spec.artifact?.name).toBe("starter.wasm");
  });

  it("pulls a registry reference at every deploy", async () => {
    const api = mockFunctions();
    const fn = await wasmFn(api, { source: { kind: "oci", ref: "ghcr.io/acme/hello:1.0" } });
    vi.advanceTimersByTime(2000);
    const after = await api.get(fn.id);
    expect(after.code).toMatchObject({ files: [], artifact: { name: "hello.wasm" }, origin: { kind: "oci", ref: "ghcr.io/acme/hello:1.0" } });
    expect(after.code?.origin.image).toMatch(/^ghcr\.io\/acme\/hello@sha256:[0-9a-f]{64}$/);
    await expect(api.putArtifact(fn.id, component)).rejects.toMatchObject({ code: "source_not_manual" });
    await api.save(fn.id, { spec: { ...after.spec, source: { kind: "oci", ref: "ghcr.io/acme/missing:1" } }, deploy: true });
    vi.advanceTimersByTime(2000);
    expect((await api.get(fn.id)).latest).toMatchObject({ state: "failed", message: expect.stringMatching(/redeploy/) });
  });

  it("reports a broken file in the check", async () => {
    const api = mockFunctions();
    const fn = await api.get("res_fn");
    const res = await api.check("res_fn", { spec: { ...fn.spec, files: [{ path: "index.ts", content: "ok\nthis is a syntax error" }] } });
    expect(res.errors?.[0]).toMatch(/^index\.ts:2:/);
  });
});
