import { describe, expect, it } from "vitest";
import type { InsightDim, InsightSuggestion } from "./api";
import { barScale, barWidth, changeText, copyText, daysLeftText, evidenceText, sortSuggestions, sparkPath, suggestionMenu } from "./logic";

const MiB = 1 << 20;
const sg = (p: Partial<InsightSuggestion>): InsightSuggestion =>
  ({
    id: "env~res~memory",
    environmentId: "env",
    resourceId: "res",
    name: "api",
    kind: "service",
    dimension: "memory",
    direction: "lower",
    current: 1024 * MiB,
    suggested: 512 * MiB,
    config: "memoryLimit",
    confidence: "high",
    summary: "api: memory limit 1 GiB to 512 MiB, peak 310 MiB in 7 days",
    why: ["Peak 310 MiB."],
    evidence: { peak: 310 * MiB, percentile: 300 * MiB, pctOf: 99, coverage: 1, days: 7 },
    ...p,
  }) as InsightSuggestion;

describe("right-sizing text", () => {
  it("reads a change, with new when there was no limit", () => {
    expect(changeText(sg({}))).toEqual({ from: "1.0gb", to: "512mb" });
    expect(changeText(sg({ direction: "new", current: 0 }))).toEqual({ from: "none", to: "512mb", tag: "new" });
    expect(changeText(sg({ dimension: "replicas", current: 3, suggested: 2 }))).toEqual({ from: "3", to: "2" });
  });
  it("says what the evidence is", () => {
    expect(evidenceText(sg({}), 7)).toBe("peak 310mb in 7 days");
    expect(evidenceText(sg({ oom: true, evidence: { peak: 0, percentile: 0, pctOf: 99, coverage: 0, days: 1, oomKills: 2 } }), 7)).toBe("killed for memory 2 times in 7 days");
  });
  it("copies the summary, the reasons and the warnings", () => {
    expect(copyText(sg({ warnings: ["careful"], quota: "Memory quota exceeded" }))).toBe(
      "api: memory limit 1 GiB to 512 MiB, peak 310 MiB in 7 days\n- Peak 310 MiB.\n! careful\n! Memory quota exceeded",
    );
  });
});

describe("order and menus", () => {
  it("puts kills first, then raises, then the biggest change", () => {
    const list = [sg({ id: "a", direction: "lower", suggested: 900 * MiB }), sg({ id: "b", direction: "raise" }), sg({ id: "c", oom: true, direction: "raise" }), sg({ id: "d" })];
    expect(sortSuggestions(list).map((s) => s.id)).toEqual(["c", "b", "d", "a"]);
  });
  it("has Apply, Why, both dismissals and Copy, and says why when you can't stage", () => {
    const noop = () => undefined;
    const m = suggestionMenu(sg({}), 30, { apply: noop, dismiss: noop, dismissForGood: noop, why: noop, copy: noop, copyId: noop }, false);
    const items = m.filter((e) => e.kind === "item");
    expect(items.map((e) => e.label)).toEqual(["Apply…", "Why?", "Dismiss for 30 days", "Dismiss for good", "Copy", "Copy id"]);
    expect(items[0]?.disabled).toBe("You can't edit this environment");
    expect(items[1]?.disabled).toBeUndefined();
  });
});

describe("capacity", () => {
  const dim = (p: Partial<InsightDim>): InsightDim =>
    ({ capacity: 4, limits: 0, reserved: 0, used: 0, unlimited: 0, committed: 0, free: 4, limitsPct: 0, reservedPct: 0, usedPct: 0, committedPct: 0, known: true, ...p }) as InsightDim;
  it("draws an overcommitted node past 100% instead of clamping", () => {
    const d = dim({ limitsPct: 150, committedPct: 160, usedPct: 40 });
    expect(barScale(d)).toBe(160);
    expect(barWidth(100, barScale(d))).toBe("62.50%");
    expect(barWidth(160, barScale(d))).toBe("100.00%");
    expect(barScale(dim({ usedPct: 30 }))).toBe(100);
  });
  it("says the days until full or that it is not growing", () => {
    expect(daysLeftText(12.4, true)).toBe("12 days");
    expect(daysLeftText(0.2, true)).toBe("Under a day");
    expect(daysLeftText(undefined, false)).toBe("Not growing");
  });
  it("draws a path that fits the box", () => {
    const d = sparkPath(
      [
        { t: 0, v: 0 },
        { t: 10, v: 5 },
        { t: 20, v: 10 },
      ],
      100,
      20,
    );
    expect(d).toBe("M0.0,19.0L50.0,10.0L100.0,1.0");
  });
});
