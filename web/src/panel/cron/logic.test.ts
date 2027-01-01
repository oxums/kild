import { describe, expect, it } from "vitest";
import type { CronRun, CronView } from "@/panel/runtime/api";
import { mergeRun } from "./logic";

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
  it("ignores a late start event for a run that already finished", () => {
    const v0 = view([run("b", 2, { status: "succeeded" })]);
    expect(mergeRun(v0, run("b", 2, { status: "running" }))).toBe(v0);
  });

  it("caps the history but never drops a running run", () => {
    const v = mergeRun(view([run("a", 3), run("b", 2)]), run("old", 0, { status: "running" }), 2);
    expect(v.runs.map((r) => r.id)).toEqual(["a", "b", "old"]);
    expect(mergeRun(view([run("a", 3), run("b", 2)]), run("c", 4), 2).runs.map((r) => r.id)).toEqual(["c", "a"]);
  });
});
