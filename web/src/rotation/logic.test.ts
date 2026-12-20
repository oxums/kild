import { describe, expect, it } from "vitest";
import type { RunView } from "./api";
import { ageLabel, cancelBlocked, cancelNote, defaultRotator, defaultUserVar, intervalLabel, parseIntervals, phaseOf, referenceOf, runDuration, stepperOf } from "./logic";

const run = (over: Partial<RunView>): RunView => ({
  id: "rot_1",
  projectId: "prj_1",
  environmentId: "env_1",
  owner: "res_db",
  ownerName: "Postgres",
  name: "POSTGRES_PASSWORD",
  rotator: "database",
  trigger: "manual",
  by: "usr_1",
  state: "running",
  step: "create",
  dependents: [],
  waves: [],
  wave: 0,
  steps: [],
  createdAt: "2026-12-20T10:00:00Z",
  updatedAt: "2026-12-20T10:00:00Z",
  ...over,
});

const states = (r: RunView) => stepperOf(r).map((s) => s.state);

describe("ageLabel", () => {
  it("keeps at most 5 characters at every scale", () => {
    expect(ageLabel(0)).toBe("<1d");
    expect(ageLabel(0.7)).toBe("<1d");
    expect(ageLabel(12)).toBe("12d");
    expect(ageLabel(59)).toBe("59d");
    expect(ageLabel(60)).toBe("1mo");
    expect(ageLabel(250)).toBe("8mo");
    expect(ageLabel(729)).toBe("23mo");
    expect(ageLabel(730)).toBe("1y");
    expect(ageLabel(9999, true).length).toBeLessThanOrEqual(5);
    for (const d of [0, 9, 59, 400, 729, 3000]) expect(ageLabel(d, true).length).toBeLessThanOrEqual(5);
  });
  it("marks a lower bound, but not under a day, and survives bad input", () => {
    expect(ageLabel(40, true)).toBe("≥40d");
    expect(ageLabel(0, true)).toBe("<1d");
    expect(ageLabel(-3)).toBe("<1d");
    expect(ageLabel(Number.NaN)).toBe("<1d");
  });
});

describe("parseIntervals", () => {
  it("reads days in order, skipping repeats and bad entries", () => {
    expect(parseIntervals("30,60,90,180,365")).toEqual([30, 60, 90, 180, 365]);
    expect(parseIntervals(" 7d, 30 ,30, x, -1, 0, 14D")).toEqual([7, 30, 14]);
  });
  it("falls back when nothing is valid", () => {
    expect(parseIntervals("", "30,60")).toEqual([30, 60]);
    expect(parseIntervals(null)).toEqual([30, 60, 90, 180, 365]);
    expect(parseIntervals("nope,0")).toEqual([30, 60, 90, 180, 365]);
  });
  it("labels whole years as years", () => {
    expect(intervalLabel(90)).toBe("90d");
    expect(intervalLabel(365)).toBe("1y");
    expect(intervalLabel(730)).toBe("2y");
  });
});

describe("references and defaults", () => {
  it("writes the reference other services use", () => {
    expect(referenceOf("res_db", "Postgres", "POSTGRES_PASSWORD")).toBe("${{ Postgres.POSTGRES_PASSWORD }}");
    expect(referenceOf("shared", "shared", "API_KEY")).toBe("${{ shared.API_KEY }}");
  });
  it("picks database only for a password on a database", () => {
    expect(defaultRotator("POSTGRES_PASSWORD", "database")).toBe("database");
    expect(defaultRotator("POSTGRES_PASSWORD", "service")).toBe("random");
    expect(defaultRotator("SESSION_SECRET", "database")).toBe("random");
    expect(defaultRotator("DB_PASSWORD", undefined)).toBe("random");
  });
  it("guesses the login variable like the server", () => {
    expect(defaultUserVar("POSTGRES_PASSWORD")).toBe("POSTGRES_USER");
    expect(defaultUserVar("MYSQL_ROOT_PASSWORD")).toBe("root");
    expect(defaultUserVar("TOKEN")).toBe("TOKEN_USER");
  });
});

describe("stepperOf", () => {
  it("maps create, set and test to Create", () => {
    for (const step of ["create", "set", "test"] as const) expect(states(run({ step }))).toEqual(["active", "pending", "pending", "pending", "pending"]);
  });
  it("shows waiting on the step it waits at", () => {
    expect(states(run({ step: "create", state: "waiting", waiting: "A deploy runs" }))).toEqual(["waiting", "pending", "pending", "pending", "pending"]);
  });
  it("reads verify as Redeploy until the last wave, then Verify", () => {
    const waves = [["a"], ["b"], ["c"]];
    const first = stepperOf(run({ step: "verify", waves, wave: 0, switchedAt: "x" }));
    expect(first.map((s) => s.state)).toEqual(["done", "done", "active", "pending", "pending"]);
    expect(first[2]!.wave).toEqual({ n: 1, m: 3 });
    expect(states(run({ step: "verify", waves, wave: 2, switchedAt: "x" }))).toEqual(["done", "done", "done", "active", "pending"]);
    expect(states(run({ step: "verify", waves: [["a"]], wave: 0, switchedAt: "x" }))).toEqual(["done", "done", "done", "active", "pending"]);
  });
  it("waits at Retire old while the old value is in use", () => {
    expect(states(run({ step: "finish", state: "waiting" }))).toEqual(["done", "done", "done", "done", "waiting"]);
  });
  it("is all done after success; a cancel at retire marks only that step", () => {
    expect(states(run({ step: "done", state: "succeeded" }))).toEqual(["done", "done", "done", "done", "done"]);
    expect(states(run({ step: "done", state: "succeeded", cancelAsked: true }))).toEqual(["done", "done", "done", "done", "cancelled"]);
  });
  it("marks the failed step from the log while undoing and after", () => {
    const steps = [
      { step: "create", state: "info" as const, at: "t1" },
      { step: "test", state: "failed" as const, message: "can't connect", at: "t2" },
    ];
    expect(states(run({ step: "undo", steps }))).toEqual(["failed", "pending", "pending", "pending", "pending"]);
    expect(states(run({ step: "done", state: "failed", steps }))).toEqual(["failed", "pending", "pending", "pending", "pending"]);
  });
  it("marks a rollback at the wave that failed", () => {
    const steps = [
      { step: "switch", state: "done" as const, at: "t1" },
      { step: "verify", state: "failed" as const, at: "t2" },
    ];
    const r = run({ step: "rollback", steps, waves: [["a"], ["b"]], wave: 0, switchedAt: "x" });
    expect(states(r)).toEqual(["done", "done", "failed", "pending", "pending"]);
    expect(states({ ...r, step: "done", state: "rolled-back" })).toEqual(["done", "done", "failed", "pending", "pending"]);
  });
  it("marks a cancel, not a failure", () => {
    const steps = [{ step: "set", state: "info" as const, message: "Cancel asked for", at: "t1" }];
    expect(states(run({ step: "done", state: "cancelled", steps }))).toEqual(["cancelled", "pending", "pending", "pending", "pending"]);
    expect(states(run({ step: "undo", cancelAsked: true, steps }))).toEqual(["cancelled", "pending", "pending", "pending", "pending"]);
  });
  it("maps unknown steps nowhere", () => {
    expect(phaseOf("done", { wave: 0, waves: [] })).toBe(-1);
  });
});

describe("cancel", () => {
  it("says what cancelling does at each point", () => {
    expect(cancelNote(run({ step: "test" }))).toMatch(/Nothing has changed/);
    expect(cancelNote(run({ step: "verify", switchedAt: "x" }))).toMatch(/old value is put back/);
    expect(cancelNote(run({ step: "finish" }))).toMatch(/old value stays valid/);
  });
  it("is blocked when ended, undoing or already asked", () => {
    expect(cancelBlocked(run({}))).toBe(false);
    expect(cancelBlocked(run({ state: "failed" }))).toBeTruthy();
    expect(cancelBlocked(run({ step: "rollback" }))).toBeTruthy();
    expect(cancelBlocked(run({ cancelAsked: true }))).toBeTruthy();
  });
});

describe("runDuration", () => {
  it("counts to the end, or to now while running", () => {
    expect(runDuration({ createdAt: "2026-12-20T10:00:00Z", finishedAt: "2026-12-20T10:00:42Z" })).toBe("42s");
    expect(runDuration({ createdAt: "2026-12-20T10:00:00Z", finishedAt: "2026-12-20T10:03:05Z" })).toBe("3m 05s");
    expect(runDuration({ createdAt: "2026-12-20T10:00:00Z" }, Date.parse("2026-12-20T12:10:00Z"))).toBe("2h 10m");
    expect(runDuration({ createdAt: "2026-12-20T10:00:00Z" }, Date.parse("2026-12-21T14:00:00Z"))).toBe("1d 4h");
  });
});
