import { describe, expect, it } from "vitest";
import {
  keeperOf,
  losesData,
  lossText,
  stageOf,
  stageText,
  type UpgradeRun,
  type UpgradeState
} from "./upgrade-logic";

const T0 = Date.parse("2026-12-22T14:00:00Z");
const at = (s: number) => new Date(T0 + s * 1000).toISOString();
const DAY = 86_400;

const run = (p: Partial<UpgradeRun> = {}): UpgradeRun => ({
  id: "rst_1", mode: "rehearsal", state: "done", fromImage: "postgres:16", toImage: "postgres:18", fromMajor: 16, toMajor: 18, method: "dump", why: "",
  steps: ["check", "copy", "upgrade", "compare"].map((name) => ({ name, state: "done", startedAt: null, finishedAt: null, message: "" })),
  startedAt: at(0), endedAt: at(60), writesStoppedAt: null, writesResumedAt: null, estimateMs: 40_000, estimateMaxMs: 60_000, sizeBytes: 4 * 2 ** 30,
  findings: [], compared: null, error: null, noHarm: false, undoing: false, keptUntil: null, canRevert: false, ...p,
});
const real = (p: Partial<UpgradeRun> = {}) => run({ id: "rst_2", mode: "run", startedAt: at(100), ...p });
const state = (p: Partial<UpgradeState> = {}): UpgradeState => ({
  resourceId: "pg", environmentId: "e1", name: "shop-db", image: "postgres:16", major: 16, supported: true, phase: "idle",
  rehearsal: null, run: null, revert: null, writes: null, revertWindowMs: 7 * DAY * 1000, stopLimitMs: 600_000, ...p,
});
const title = (s: UpgradeState, now = T0) => stageText(stageOf(s), s, now).title;

describe("words", () => {
  it("says what going back loses, and never 0 for unknown", () => {
    expect(lossText({ known: true, rows: 0 }, "18")).toBe("Nothing was written since the upgrade to 18, so nothing is lost.");
    expect(lossText({ known: true, rows: 1 }, "18")).toBe("1 changed row since the upgrade to 18 would be missing.");
    expect(lossText({ known: true, rows: 1240 }, "18")).toBe("1,240 changed rows since the upgrade to 18 would be missing.");
    for (const w of [{ known: false, rows: 0 }, null, undefined]) {
      expect(lossText(w, "18")).toMatch(/can't tell/);
      expect(lossText(w, "18")).not.toMatch(/\b0\b|Nothing/);
      expect(losesData(w)).toBe(true);
    }
    expect(losesData({ known: true, rows: 0 })).toBe(false);
  });
});

describe("phase to view", () => {
  const upgraded = state({ phase: "upgraded", image: "postgres:18", rehearsal: run(), run: real({ endedAt: at(200), writesStoppedAt: at(110), writesResumedAt: at(148), keptUntil: at(200 + 7 * DAY), canRevert: true }) });

  it("says that no data changed only when the server does", () => {
    const failed = (r: UpgradeRun) => state({ phase: "failed", run: r.mode === "run" ? r : null, rehearsal: r.mode === "rehearsal" ? r : null });
    expect(title(failed(run({ state: "failed", noHarm: true })))).toBe("Still on 16. No data changed.");
    expect(title(failed(real({ state: "failed", noHarm: true })))).toBe("Still on 16. No data changed.");
    expect(title(failed(real({ state: "failed", noHarm: false })))).toBe("The database may not be running");
    expect(stageText("stopped", state({ run: real({ state: "stopped", noHarm: false }) }), T0).sub).not.toMatch(/No data changed/);
  });

  it("knows which volume can be given up", () => {
    expect(keeperOf(upgraded)?.id).toBe("rst_2");
    expect(keeperOf({ ...upgraded, phase: "rehearsing" })).toBeNull();
    expect(keeperOf(state())).toBeNull();
  });
});
