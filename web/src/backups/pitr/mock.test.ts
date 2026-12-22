import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { createMockBackups } from "@/mock/backups";
import { createMockDatabase } from "@/mock/database";
import { mockServer, startMock, stopMock } from "@/mock/index";
import { loadResolved } from "@/settings/store";
import { baseMoment, spansOf } from "./logic";
import { createMockPitr } from "./mock";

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
/** Settles a mock call: its latency sleeps are timers. */
async function go<T>(p: Promise<T>): Promise<T> {
  p.catch(() => {});
  await vi.advanceTimersByTimeAsync(5);
  return p;
}
const E = "env_staging";
const setup = () => {
  startMock();
  const server = mockServer()!;
  return { pitr: createMockPitr(server), backups: createMockBackups(server), data: createMockDatabase(server) };
};

it("protects, asks once about its replication slots, and shows the gap", async () => {
  const { pitr } = setup();
  const s = await go(pitr.status(E, "res_pg"));
  expect(s).toMatchObject({ available: true, enabled: true, state: "protected" });
  await vi.advanceTimersByTimeAsync(20_000);
  const later = await go(pitr.status(E, "res_pg"));
  expect(Date.parse(later.coveredAt!)).toBeGreaterThan(Date.parse(s.coveredAt!));

  expect(await go(pitr.put(E, "res_pg", { enabled: false }))).toMatchObject({ enabled: false, state: "off" });
  await expect(go(pitr.put(E, "res_pg", { enabled: true }))).rejects.toMatchObject({ status: 428, code: "confirmation_required" });
  expect(await go(pitr.put(E, "res_pg", { enabled: true, confirm: "yes" }))).toMatchObject({ state: "starting" });
  await vi.advanceTimersByTimeAsync(10_000);
  expect(await go(pitr.status(E, "res_pg"))).toMatchObject({ state: "protected" });
  const t = await go(pitr.timeline(E, "res_pg"));
  expect(t.windows.map((w) => w.live)).toEqual([false, false, true]);
  expect(t.gaps.at(-1)!.code).toBe("turned_off");
});

it("restores a copy to a moment, shows its tables, starts it again and swaps it in", async () => {
  const { pitr, backups, data } = setup();
  const span = spansOf(await go(pitr.timeline(E, "res_pg")), await go(pitr.status(E, "res_pg")), Date.now()).at(-1)!;
  const targetTime = new Date(span.from + 60_000).toISOString();
  const from = { sourceEnvironmentId: E, sourceResourceId: "res_pg", targetEnvironmentId: E, targetResourceId: "res_pg" };
  await expect(go(backups.createRestore({ ...from, targetTime: new Date(Date.now() + 60_000).toISOString() }))).rejects.toMatchObject({ code: "target_in_future" });

  const r = await go(backups.createRestore({ ...from, targetTime }));
  expect(r).toMatchObject({ targetTime, preRestoreBackupId: "" });
  await vi.advanceTimersByTimeAsync(60_000);
  const ready = await go(backups.restore(r.id));
  expect(ready.state).toBe("ready");
  expect(Date.parse(ready.previewUntil!)).toBeGreaterThan(Date.now());
  expect((await go(data.objects(r.id))).length).toBeGreaterThan(0);
  expect((await go(pitr.query(r.id, "SELECT * FROM orders LIMIT 1"))).columns.length).toBeGreaterThan(0);

  vi.setSystemTime(Date.now() + 3_700_000); // jumps: running an hour of the mock's timers takes too long
  expect(Date.parse((await go(pitr.startPreview(r.id))).previewUntil!)).toBeGreaterThan(Date.now());

  const swapped = await go(backups.swapRestore(r.id, r.targetResourceName));
  expect(swapped.restore.state).toBe("swapped");
  expect(swapped.restore.previewUntil).toBeUndefined();
});

it("takes a base backup that restores to the moment it ended", async () => {
  const { pitr, backups } = setup();
  const b = await go(pitr.base(E, "res_pg"));
  expect(b).toMatchObject({ method: "base", state: "running" });
  await vi.advanceTimersByTimeAsync(10_000);
  expect(baseMoment(await go(backups.backup(b.id)))).toMatchObject({ targetTime: expect.any(String), chainId: "chn_b" });
  expect((await go(pitr.timeline(E, "res_pg"))).bases.at(-1)!.backupId).toBe(b.id);
});
