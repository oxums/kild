import { describe, expect, it } from "vitest";
import { allowed, PRESETS, remainingAt, type Rollout } from "./api";
import { nextStep, sameSteps, stepProblems } from "./logic";

const lim = { maxSteps: 10, minStepMs: 30_000 };

describe("stepProblems", () => {
  it("accepts both presets", () => {
    for (const p of PRESETS) expect(stepProblems(p.steps, lim)).toEqual({});
  });
  it("names the bad step", () => {
    expect(stepProblems([{ weight: 50, duration: 600 }, { weight: 25, duration: 600 }], lim)[1]).toMatch(/only moves up/);
    expect(stepProblems([{ weight: 0, duration: 600 }], lim)[0]).toMatch(/0.1 to 100/);
    expect(stepProblems([{ weight: 5.25, duration: 600 }], lim)[0]).toMatch(/one decimal/);
    expect(stepProblems([{ weight: 5, duration: 10 }], lim)[0]).toMatch(/At least 30s/);
    expect(stepProblems([{ weight: 5 }], lim)[0]).toMatch(/how long/);
    expect(stepProblems([{ weight: 5, approval: true }], lim)).toEqual({});
  });
});

describe("nextStep", () => {
  it("goes halfway to 100 and stops there", () => {
    expect(nextStep([]).weight).toBe(50);
    expect(nextStep([{ weight: 50, duration: 1 }]).weight).toBe(75);
    expect(nextStep([{ weight: 100, duration: 1 }]).weight).toBe(100);
  });
  it("matches presets exactly", () => {
    expect(sameSteps(PRESETS[0]!.steps, PRESETS[0]!.steps)).toBe(true);
    expect(sameSteps(PRESETS[0]!.steps, PRESETS[1]!.steps)).toBe(false);
  });
});

const base: Rollout = {
  id: "d2", projectId: "p", environmentId: "e", resourceId: "r", stable: "d1", strategy: "canary",
  steps: [{ weight: 20, duration: 60 }, { weight: 100, approval: true }], onFailure: "abort", replicas: 2, canaryReplicas: 1,
  state: "progressing", step: 0, weight: 200, target: 200, generation: 3, message: "", startedAt: "2026-12-20T10:00:00Z",
};

describe("rollouts", () => {
  it("counts the step down from its start, never below 0", () => {
    const r = { ...base, stepStart: "2026-12-20T10:00:00Z" };
    expect(remainingAt(r, Date.parse("2026-12-20T10:00:20Z"))).toBe(40_000);
    expect(remainingAt(r, Date.parse("2026-12-20T10:05:00Z"))).toBe(0);
    expect(remainingAt({ ...r, state: "paused", elapsedMs: 15_000 }, Date.parse("2026-12-20T11:00:00Z"))).toBe(45_000);
    expect(remainingAt({ ...r, step: 1 }, 0)).toBe(0);
  });
  it("allows what the server allows", () => {
    expect([...allowed(base)].sort()).toEqual(["abort", "pause", "promote", "promote-full"]);
    expect(allowed({ ...base, state: "paused" }).has("resume")).toBe(true);
    expect(allowed({ ...base, state: "done" }).size).toBe(0);
    const bg = { ...base, strategy: "blue-green" as const };
    expect(allowed(bg).has("switch")).toBe(true);
    expect(allowed({ ...bg, step: 1 }).has("switch-back")).toBe(true);
    expect(allowed({ ...bg, step: 1 }).has("abort")).toBe(false);
  });
});
