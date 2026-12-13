import { describe, expect, it } from "vitest";
import type { CronRun, CronView } from "@/panel/runtime/api";
import { dropPast, mergeRun, runDuration, runSummary, until } from "./logic";

const t = (min: number) => new Date(Date.UTC(2026, 11, 13, 12, min)).toISOString();
const run = (id: string, min: number, o: Partial<CronRun> = {}): CronRun => ({
  id,
  environmentId: "env",
  resourceId: "res",
  deploymentId: "dep",
  trigger: "schedule",
  scheduledAt: t(min),
  startedAt: t(min),
  status: "succeeded",
  ...o,
});
const view = (runs: CronRun[]): CronView => ({ schedule: "* * * * *", overlap: "skip", timeoutMs: 60_000, nextRuns: [], runs });

describe("mergeRun", () => {
  it("adds a started run at the top", () => {
    const v = mergeRun(view([run("a", 1)]), run("b", 2, { status: "running" }));
    expect(v.runs.map((r) => r.id)).toEqual(["b", "a"]);
  });

  it("replaces the running row when its end event arrives (same id)", () => {
    let v = mergeRun(view([run("a", 1)]), run("b", 2, { status: "running" }));
    v = mergeRun(v, run("b", 2, { status: "failed", exitCode: 3, finishedAt: t(3), output: ["boom"] }));
    expect(v.runs).toHaveLength(2);
    expect(v.runs[0]).toMatchObject({ id: "b", status: "failed", exitCode: 3, output: ["boom"] });
  });

  it("ignores a late start event for a run that already finished", () => {
    const v0 = view([run("b", 2, { status: "succeeded" })]);
    expect(mergeRun(v0, run("b", 2, { status: "running" }))).toBe(v0);
  });

  it("keeps newest first even when events arrive out of order", () => {
    const v = mergeRun(view([run("c", 5)]), run("a", 1));
    expect(v.runs.map((r) => r.id)).toEqual(["c", "a"]);
  });

  it("caps the history but never drops a running run", () => {
    const v = mergeRun(view([run("a", 3), run("b", 2)]), run("old", 0, { status: "running" }), 2);
    expect(v.runs.map((r) => r.id)).toEqual(["a", "b", "old"]);
    expect(mergeRun(view([run("a", 3), run("b", 2)]), run("c", 4), 2).runs.map((r) => r.id)).toEqual(["c", "a"]);
  });
});

describe("next-run text", () => {
  it("counts down in readable steps", () => {
    expect(until(400)).toBe("now");
    expect(until(45_000)).toBe("in 45s");
    expect(until(5 * 60_000)).toBe("in 5m");
    expect(until(130 * 60_000)).toBe("in 2h 10m");
    expect(until(120 * 60_000)).toBe("in 2h");
    expect(until(72 * 3_600_000)).toBe("in 3d");
  });

  it("drops firings that already passed", () => {
    expect(dropPast([t(1), t(2), t(3)], Date.parse(t(2)))).toEqual([t(3)]);
  });
});

describe("run details", () => {
  it("takes the duration from the server, else the timestamps", () => {
    expect(runDuration(run("a", 1, { durationMs: 1234 }))).toBe(1234);
    expect(runDuration(run("a", 1, { finishedAt: t(3) }))).toBe(120_000);
    expect(runDuration(run("a", 1, { status: "running" }), Date.parse(t(2)))).toBe(60_000);
    expect(runDuration(run("a", 1, { startedAt: undefined, status: "missed" }))).toBeUndefined();
  });

  it("explains each status when the server sent no message", () => {
    expect(runSummary(run("a", 1, { status: "failed", exitCode: 2 }))).toBe("Exited with code 2");
    expect(runSummary(run("a", 1, { status: "timed_out" }))).toMatch(/timeout/);
    expect(runSummary(run("a", 1, { status: "failed", message: "OOM" }))).toBe("OOM");
    expect(runSummary(run("a", 1, { status: "failed", exitCode: 1, output: ["start", "Error: boom", ""] }))).toBe("Error: boom");
  });
});
