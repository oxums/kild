import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { loadResolved } from "@/settings/store";
import { startMock, stopMock } from "./index";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  localStorage.clear();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.mock.api_failure_rate", 0)]);
});
afterEach(() => {
  stopMock();
  vi.useRealTimers();
});

describe("mock file mounts (D24)", () => {
  it("mounts, edits, renders and unmounts files like core/api", async () => {
    const { api } = startMock();
    let v = await api.environmentView("env_prod");
    const redis = v.resources.find((r) => r.id === "res_redis")!;
    expect(redis.files?.map((f) => [f.name, f.source])).toEqual([
      ["redis.conf", "text"],
      ["ca-bundle.pem", "shared"],
    ]);
    expect(v.sharedFiles?.[0]).toMatchObject({ name: "ca-bundle.pem", mountedBy: ["res_redis"] });

    // Add a secret and a file in a volume (refused with the reason).
    const keep = redis.files!.map((f) => ({ id: f.id, path: f.path, ...(f.shared ? { shared: f.shared } : { sealed: f.sealed, template: f.template }) }));
    await expect(api.stageUpdate("env_prod", "res_redis", { files: [...keep, { path: "/data/x.conf", content: "" }] })).rejects.toMatchObject({ code: "file_in_volume" });
    await api.stageUpdate("env_prod", "res_redis", { files: [...keep, { path: "/run/secrets/key", content: "s3cret", sealed: true }] });
    v = await api.environmentView("env_prod");
    const files = v.resources.find((r) => r.id === "res_redis")!.files!;
    const key = files.find((f) => f.name === "key")!;
    expect(key).toMatchObject({ sealed: true, sizeBytes: 0 });
    expect(key.content).toBeUndefined();
    expect(JSON.stringify(v.changeset)).not.toContain("s3cret");

    // Rendered: ${{ REDIS_PASSWORD }} filled from the service's variables (unknown references stay).
    const conf = files.find((f) => f.name === "redis.conf")!;
    const raw = await (await api.fileContent("res_redis", conf.id)).text();
    expect(raw).toContain("${{ REDIS_PASSWORD }}");
    expect(await (await api.fileContent("res_redis", key.id)).text()).toBe("s3cret");

    // Deleting the shared file unmounts it everywhere, staged.
    await api.stageSharedFiles("env_prod", { "ca-bundle.pem": null });
    v = await api.environmentView("env_prod");
    expect(v.sharedFiles).toEqual([]);
    expect(v.resources.find((r) => r.id === "res_redis")!.files!.map((f) => f.name)).toEqual(["redis.conf", "key"]);
    await expect(api.stageSharedFiles("env_prod", { "bad name": { content: "" } })).rejects.toBeInstanceOf(ApiError);
  });
});
