import { describe, expect, it } from "vitest";
import { formatTime, fromMs, nearestStop, numberIn, parseLadder, parseTime, snapPoints, spokenTime, timeBase, toMs, unitFor } from "./duration";

const LADDER = parseLadder("1s, 2s, 5s, 10s, 15s, 30s, 1m, 2m, 5m, 10m, 15m, 30m, 1h, 2h, 6h, 12h, 1d, 2d, 7d, 14d, 30d");

describe("timeBase", () => {
  it("knows durations and time units, nothing else", () => {
    expect(timeBase({ kind: "duration", unit: "ms" })).toBe(1);
    expect(timeBase({ kind: "int", unit: "s" })).toBe(1000);
    expect(timeBase({ kind: "int", unit: "days" })).toBe(86_400_000);
    expect(timeBase({ kind: "int", unit: "h" })).toBe(3_600_000);
    expect(timeBase({ kind: "int", unit: "px" })).toBeUndefined();
    expect(timeBase({ kind: "int" })).toBeUndefined();
    expect(timeBase({ kind: "string", unit: "s" })).toBeUndefined();
  });
});

describe("unitFor / formatTime", () => {
  it("picks the largest whole unit", () => {
    expect(formatTime(86_400_000)).toBe("1 d");
    expect(formatTime(10_000)).toBe("10 s");
    expect(formatTime(30_000)).toBe("30 s");
    expect(formatTime(300_000)).toBe("5 min");
    expect(formatTime(5_400_000)).toBe("90 min");
    expect(formatTime(129_600_000)).toBe("36 h");
  });
  it("keeps sub-second precision exactly", () => {
    expect(formatTime(1500)).toBe("1.5 s");
    expect(formatTime(61_001)).toBe("61.001 s");
    expect(formatTime(250)).toBe("250 ms");
    expect(formatTime(0)).toBe("0 s");
  });
  it("never goes below the stored unit", () => {
    expect(unitFor(3_600_000 * 2, 3_600_000)).toBe("h");
    expect(unitFor(0, 3_600_000)).toBe("h");
    expect(formatTime(toMs(48, 3_600_000), 3_600_000)).toBe("2 d");
    expect(formatTime(toMs(0.3, 1000), 1000)).toBe("0.3 s");
  });
  it("speaks the full word", () => {
    expect(spokenTime(86_400_000)).toBe("1 day");
    expect(spokenTime(90_000)).toBe("90 seconds");
  });
});

describe("parseTime", () => {
  it("reads a plain number in the shown unit", () => {
    expect(parseTime("5", "min")).toBe(300_000);
    expect(parseTime("1.5", "h")).toBe(5_400_000);
    expect(parseTime(" 24 ", "h")).toBe(86_400_000);
    expect(parseTime(".5", "s")).toBe(500);
  });
  it("reads suffixes and sums pairs", () => {
    expect(parseTime("90s", "h")).toBe(90_000);
    expect(parseTime("5m", "s")).toBe(300_000);
    expect(parseTime("5 min", "s")).toBe(300_000);
    expect(parseTime("2h", "s")).toBe(7_200_000);
    expect(parseTime("1d", "s")).toBe(86_400_000);
    expect(parseTime("1h 30m", "s")).toBe(5_400_000);
    expect(parseTime("2 Days", "s")).toBe(172_800_000);
    expect(parseTime("1w", "s")).toBe(604_800_000);
    expect(parseTime("250ms", "s")).toBe(250);
  });
  it("refuses what it can't read", () => {
    expect(parseTime("", "s")).toBeUndefined();
    expect(parseTime("abc", "s")).toBeUndefined();
    expect(parseTime("5 parsecs", "s")).toBeUndefined();
    expect(parseTime("5m x", "s")).toBeUndefined();
    expect(parseTime("-5", "s")).toBeUndefined();
  });
});

describe("round trip", () => {
  it("shows and reads back every ms exactly", () => {
    for (const ms of [0, 1, 999, 1000, 1500, 61_001, 90_000, 86_400_000, 86_400_001, 129_600_000, 3_599_999]) {
      const u = unitFor(ms);
      expect(parseTime(numberIn(ms, u), u)).toBe(ms);
    }
  });
  it("converts back to the stored unit", () => {
    expect(fromMs(86_400_000, 1, "duration")).toBe(86_400_000);
    expect(fromMs(7_200_000, 3_600_000, "int")).toBe(2);
    expect(fromMs(300, 1000, "float")).toBe(0.3);
  });
});

describe("snapPoints", () => {
  it("walks the ladder inside the range, ends included", () => {
    expect(snapPoints(LADDER, 0, 60_000)).toEqual([0, 1000, 2000, 5000, 10_000, 15_000, 30_000, 60_000]);
    expect(snapPoints(LADDER, 2000, 600_000)).toEqual([2000, 5000, 10_000, 15_000, 30_000, 60_000, 120_000, 300_000, 600_000]);
  });
  it("keeps the odd range end reachable", () => {
    const p = snapPoints(LADDER, 1000, 100_000);
    expect(p.at(0)).toBe(1000);
    expect(p.at(-1)).toBe(100_000);
  });
  it("walks a narrow range in whole units", () => {
    expect(snapPoints(LADDER, 2000, 10_000)).toEqual([2000, 3000, 4000, 5000, 6000, 7000, 8000, 9000, 10_000]);
    expect(snapPoints(LADDER, 3_600_000, 7_200_000)).toHaveLength(61);
  });
  it("respects the stored unit", () => {
    const h = 3_600_000;
    expect(snapPoints(LADDER, h, 720 * h, h)).toEqual([1, 2, 6, 12, 24, 48, 168, 336, 720].map((x) => x * h));
  });
  it("finds the nearest stop on a log scale", () => {
    const p = snapPoints(LADDER, 0, 60_000);
    expect(nearestStop(p, 30_000)).toBe(6);
    expect(nearestStop(p, 40_000)).toBe(6);
    expect(nearestStop(p, 0)).toBe(0);
    expect(nearestStop(p, 999_999)).toBe(7);
  });
});
