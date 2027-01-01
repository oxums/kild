import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { parseJsonBytes } from "@/live/frames";
import type { CronRun } from "@/panel/runtime/api";
import { loadResolved } from "@/settings/store";
import { mockServer, startMock, stopMock } from "./index";
import { createMockRuntime } from "./runtime";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  vi.useFakeTimers();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.mock.deploy_failure_rate", 0), set("ui.mock.component_crash_every", 0)]);
});

afterEach(() => {
  stopMock();
  vi.useRealTimers();
});

function setup() {
  startMock();
  const server = mockServer()!;
  const events: CronRun[] = [];
  const publish = server.publish.bind(server);
  vi.spyOn(server, "publish").mockImplementation((topic, kind, id, payload, logged) => {
    if (kind === "cron.run" && payload?.case === "json") events.push(parseJsonBytes<CronRun>(payload.value as Uint8Array));
    return publish(topic, kind, id, payload, logged);
  });
  return { server, rt: createMockRuntime(server), events };
}

/** Lets the mock's timers run; a rejection is held (not unhandled) until the caller awaits it. */
const settle = async <T>(p: Promise<T>): Promise<T> => {
  const held = p.then((v) => ({ v }), (e: unknown) => ({ e }));
  await vi.advanceTimersByTimeAsync(5);
  const r = await held;
  if ("e" in r) throw r.e;
  return r.v;
};

describe("mock runtime", () => {
  it("serves the cron view with next runs and a seeded history", async () => {
    const { rt } = setup();
    const v = await settle(rt.cron("res_digest"));
    expect(v.schedule).toBe("*/2 * * * *");
    expect(v.nextRuns).toHaveLength(5);
    expect(v.nextRuns[0]).toMatch(/^\d{4}-\d\d-\d\dT\d\d:\d\d:00Z$/);
    expect(v.runs.length).toBeGreaterThan(0);
    expect(v.runs.every((r) => r.status !== "running")).toBe(true);
  });

  it("Run now publishes cron.run at start and end with the same id", async () => {
    const { rt, events } = setup();
    const run = await settle(rt.runCron("res_digest"));
    expect(run).toMatchObject({ trigger: "manual", status: "running" });
    await vi.advanceTimersByTimeAsync(7000);
    const mine = events.filter((e) => e.id === run.id);
    expect(mine.map((e) => e.status)).toEqual(["running", "succeeded"]);
    expect(mine[1]).toMatchObject({ exitCode: 0, durationMs: expect.any(Number) });
    expect((await settle(rt.cron("res_digest"))).runs.find((r) => r.id === run.id)?.output?.length).toBeGreaterThan(0);
  });

  it("stops a running run and records it as failed", async () => {
    const { rt, events } = setup();
    const run = await settle(rt.runCron("res_digest"));
    await settle(rt.stopCronRun("res_digest", run.id));
    await vi.advanceTimersByTimeAsync(700);
    expect(events.filter((e) => e.id === run.id).at(-1)).toMatchObject({ status: "failed", exitCode: 143 });
    await expect(settle(rt.stopCronRun("res_digest", run.id))).rejects.toMatchObject({ code: "not_running" });
  });

  it("refuses Run now on a service without a schedule", async () => {
    const { rt } = setup();
    await expect(settle(rt.runCron("res_bot"))).rejects.toMatchObject({ status: 409, code: "no_cron" });
  });

  it("puts a service to sleep and wakes it with the server's messages", async () => {
    const { rt, server } = setup();
    const asleep = await settle(rt.sleep("res_bot"));
    expect(asleep).toMatchObject({ state: "sleeping", message: expect.stringMatching(/^Sleeping/) });
    expect(server.headResource("res_bot")?.status?.state).toBe("sleeping");
    await expect(settle(rt.sleep("res_bot"))).rejects.toMatchObject({ status: 409 });
    const p = rt.wake("res_bot");
    await vi.advanceTimersByTimeAsync(10);
    expect(server.headResource("res_bot")?.status?.message).toMatch(/^Waking up/);
    await vi.advanceTimersByTimeAsync(2500);
    expect(await p).toMatchObject({ state: "active", message: expect.stringMatching(/^Running \(woke up in/) });
    await expect(settle(rt.sleep("res_digest"))).rejects.toMatchObject({ status: 400 });
  });

  it("pauses a service that asks for it, and wakes it without a step of a start", async () => {
    const { rt, server } = setup();
    server.headResource("res_bot")!.config!.pauseWhenSleeping = true;
    expect(await settle(rt.sleep("res_bot"))).toMatchObject({ state: "sleeping", message: "Asleep, paused: put to sleep by hand. The next request wakes it" });
    const p = rt.wake("res_bot");
    await vi.advanceTimersByTimeAsync(100);
    expect(await p).toMatchObject({ state: "active", message: expect.stringMatching(/^Running \(woke up in \d+ms\)$/) });
  });

  it("shows every step of a wake in turn", async () => {
    const { rt, server } = setup();
    const said = new Set<string>();
    const wake = async () => {
      await settle(rt.sleep("res_bot"));
      let end: unknown;
      const p = rt.wake("res_bot").then((d) => (end = d), (e: unknown) => (end = e));
      for (let i = 0; i < 2000 && !end; i++) {
        await vi.advanceTimersByTimeAsync(100);
        said.add(server.headResource("res_bot")?.status?.message ?? "");
      }
      await p;
      return end;
    };
    for (let i = 0; i < 3; i++) expect(await wake()).toMatchObject({ state: "active" });
    expect(await wake()).toMatchObject({ code: "wake_failed" });
    for (const s of ["pulling its image", "waiting for a machine", "starting", "waiting for its health check"]) expect([...said].some((m) => m.startsWith(`Waking up: ${s}`))).toBe(true);
    expect(server.headResource("res_bot")?.status).toMatchObject({ state: "sleeping", message: expect.stringMatching(/^Could not wake up: the disk filled up/) });
  });

  it("pauses, keeps a new deploy paused, and resumes it", async () => {
    const { rt, server } = setup();
    const paused = await settle(rt.pause("res_bot"));
    expect(paused).toMatchObject({ state: "paused", message: "Paused by Ada Lovelace" });
    expect(server.headResource("res_bot")?.status?.state).toBe("paused");
    await expect(settle(rt.pause("res_bot"))).rejects.toMatchObject({ status: 409 });
    const next = server.createDeployment("res_bot", { title: "next", skipBuild: true });
    await vi.advanceTimersByTimeAsync(3000);
    expect(next).toMatchObject({ state: "paused", message: expect.stringMatching(/^Paused: built but not started/) });
    expect(server.state.deployments.find((d) => d.id === paused.id)?.state).toBe("removed");
    const p = rt.resume("res_bot");
    await vi.advanceTimersByTimeAsync(2500);
    expect(await p).toMatchObject({ id: next.id, state: "active", message: expect.stringMatching(/^Running \(resumed in/) });
    await expect(settle(rt.resume("res_bot"))).rejects.toMatchObject({ status: 409 });
  });
});
