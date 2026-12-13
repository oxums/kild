import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { loadResolved } from "@/settings/store";
import { createMockBackups } from "./backups";
import { mockServer, startMock, stopMock } from "./index";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  vi.useFakeTimers();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.backups.mock_speed", 1)]);
});
afterEach(() => {
  stopMock();
  vi.useRealTimers();
});

/** Settles a mock call: its latency sleep is a timer. */
async function go<T>(p: Promise<T>): Promise<T> {
  p.catch(() => {});
  await vi.advanceTimersByTimeAsync(1);
  return p;
}

function setup() {
  startMock();
  const server = mockServer()!;
  const kinds: string[] = [];
  const publish = server.publish.bind(server);
  vi.spyOn(server, "publish").mockImplementation((topic, kind, id, payload) => {
    kinds.push(`${topic} ${kind}`);
    return publish(topic, kind, id, payload);
  });
  return { api: createMockBackups(server), server, kinds };
}

describe("mock backups", () => {
  it("runs a manual backup to success and publishes every step", async () => {
    const { api, kinds } = setup();
    const b = await go(api.createBackup({ environmentId: "env_staging", resourceId: "res_pg", note: "before migration" }));
    expect(b.state).toBe("queued");
    await vi.advanceTimersByTimeAsync(30_000);
    const done = await go(api.backup(b.id));
    expect(done.state).toBe("succeeded");
    expect(done.sizeBytes).toBeGreaterThan(0);
    expect(kinds).toContain("env.env_staging backup.created");
    expect(kinds.filter((k) => k === "env.env_staging backup.updated").length).toBeGreaterThanOrEqual(2);
    // A second request while it runs returns the same backup, like the server.
    const again = await go(api.createBackup({ environmentId: "env_staging", resourceId: "res_pg" }));
    const third = await go(api.createBackup({ environmentId: "env_staging", resourceId: "res_pg" }));
    expect(third.id).toBe(again.id);
  });

  it("lists policies with the server's row shape and newest succeeded backup", async () => {
    const { api } = setup();
    const rows = await go(api.policies("env_staging"));
    const pg = rows.find((r) => r.resourceId === "res_pg")!;
    expect(pg).toMatchObject({ kind: "database", resourceName: expect.any(String), policy: { inherited: false, detected: { method: "dump" } } });
    expect(pg.lastBackup?.state).toBe("succeeded");
  });

  it("tests destinations step by step and refuses to remove one that holds backups", async () => {
    const { api, kinds } = setup();
    const t = api.testDestination("bdst_local");
    await vi.advanceTimersByTimeAsync(1000);
    expect((await t).checks?.map((c) => c.name)).toContain("Write");
    await expect(go(api.deleteDestination("bdst_local", "nope"))).rejects.toMatchObject({ code: "confirmation_required" });
    await expect(go(api.deleteDestination("bdst_local", "local"))).rejects.toMatchObject({ status: 409 });
    const d = await go(api.createDestination({ name: "spare", kind: "s3", config: { endpoint: "https://s3.example.com", bucket: "b", accessKeyId: "a", secretAccessKey: "s3cret" } }));
    expect(d.config).toMatchObject({ secretAccessKey: "set", sessionToken: "unset" });
    await go(api.deleteDestination(d.id, "spare"));
    expect(kinds).toContain("instance backup_destination.deleted");
  });

  it("fails a backup with what / why / fix when the note says fail", async () => {
    const { api } = setup();
    const b = await go(api.createBackup({ environmentId: "env_staging", resourceId: "res_pg", note: "please fail" }));
    await vi.advanceTimersByTimeAsync(30_000);
    const f = await go(api.backup(b.id));
    expect(f.state).toBe("failed");
    expect(f.error).toMatchObject({ code: "disk_full", what: expect.any(String), why: expect.any(String), fix: expect.any(String) });
  });

  it("refuses to delete without the id's last 6 characters, and refuses pinned backups (like the server)", async () => {
    const { api } = setup();
    const { items } = await go(api.backups({ environmentId: "env_staging", resourceId: "res_pg", limit: 100 }));
    const plain = items.find((x) => !x.pinned && x.state === "succeeded")!;
    await expect(go(api.deleteBackup(plain.id, plain.resourceName))).rejects.toMatchObject({ status: 428, code: "confirmation_required" });
    const pinned = items.find((x) => x.pinned)!;
    await expect(go(api.deleteBackup(pinned.id, pinned.id.slice(-6)))).rejects.toMatchObject({ code: "backup_pinned" });
    await go(api.deleteBackup(plain.id, plain.id.slice(-6)));
    await expect(go(api.backup(plain.id))).rejects.toMatchObject({ code: "not_found" });
  });

  it("restores through every step, then swaps in only with the typed name, staging a change", async () => {
    const { api, server } = setup();
    const { items } = await go(api.backups({ environmentId: "env_staging", resourceId: "res_pg", limit: 100 }));
    const good = items.find((x) => x.state === "succeeded" && !/bad key/i.test(x.note))!;
    const r = await go(api.createRestore({ backupId: good.id, targetEnvironmentId: "env_staging", targetResourceId: "res_pg" }));
    await vi.advanceTimersByTimeAsync(60_000);
    const ready = await go(api.restore(r.id));
    expect(ready.state).toBe("ready");
    expect(ready.steps!.map((s) => s.name)).toEqual(["check", "pre_restore_backup", "volume", "workload", "restore", "verify", "cleanup"]);
    expect(ready.steps!.every((s) => s.state === "done")).toBe(true);
    await expect(go(api.swapRestore(r.id, "postgres?"))).rejects.toMatchObject({ code: "confirmation_required" });
    const { restore, changesetId } = await go(api.swapRestore(r.id, ready.targetResourceName));
    expect(restore.state).toBe("swapped");
    expect(changesetId).toBeTruthy();
    expect(server.state.changesets.env_staging?.changes.some((c) => c.resourceId === "res_pg" && c.path === "data")).toBe(true);
  });

  it("stops at the restore step with a resumable wrong-key error, and resumes", async () => {
    const { api } = setup();
    const { items } = await go(api.backups({ environmentId: "env_staging", resourceId: "res_pg", limit: 100 }));
    const bad = items.find((x) => /bad key/i.test(x.note))!;
    const r = await go(api.createRestore({ backupId: bad.id, targetEnvironmentId: "env_staging", targetResourceId: "res_pg" }));
    await vi.advanceTimersByTimeAsync(60_000);
    const failed = await go(api.restore(r.id));
    expect(failed).toMatchObject({ state: "failed", resumable: true, error: { code: "wrong_key" } });
    expect(failed.steps!.find((s) => s.name === "restore")?.state).toBe("failed");
    await go(api.resumeRestore(r.id));
    await vi.advanceTimersByTimeAsync(60_000);
    expect((await go(api.restore(r.id))).state).toBe("ready");
  });
});
