import { describe, expect, it } from "vitest";
import { align, zeroGrid } from "./logic";
import { isolated, tickLabels } from "./PanelChart";

describe("tickLabels", () => {
  const fmt = (unit: string) => (v: number) => `${v} ${unit}`;
  it("drops a long shared unit", () => expect(tickLabels([0, 0.5], fmt("requests/s"))).toEqual(["0", "0.5"]));
  it("keeps short units", () => expect(tickLabels([0, 5], fmt("ms"))).toEqual(["0 ms", "5 ms"]));
  it("keeps mixed units", () => expect(tickLabels([1, 2], (v) => (v > 1 ? "2 MiB/s" : "1 KiB/s"))).toEqual(["1 KiB/s", "2 MiB/s"]));
  it("keeps unitless numbers", () => expect(tickLabels([1, 2], String)).toEqual(["1", "2"]));
});

describe("isolated", () => {
  it("finds points with gaps on both sides", () => expect(isolated([null, 1, null, 2, 3, null, 4])).toEqual([1, 6]));
  it("treats the edges as gaps", () => expect(isolated([1, null, 2])).toEqual([0, 2]));
});

describe("align with a grid", () => {
  const s = (pts: [number, number][]) => ({ points: pts });
  it("fills every step of the range with 0, on the points' phase", () =>
    expect(align([s([[25, 3]]), s([[45, 1]])], { startMs: 0, endMs: 60, stepMs: 10 })).toEqual([
      [5, 15, 25, 35, 45, 55],
      [0, 0, 3, 0, 0, 0],
      [0, 0, 0, 0, 1, 0],
    ]));
  it("leaves gaps without a grid", () => expect(align([s([[1, 2]]), s([[2, 3]])])).toEqual([[1, 2], [2, null], [null, 3]]));
  it("adds nothing to a result with no points", () => expect(align([s([])], { startMs: 0, endMs: 60, stepMs: 10 })).toEqual([[], []]));
  it("keeps gaps for durations", () => {
    const r = { startMs: 0, endMs: 1, stepMs: 1, series: [], warnings: [] };
    expect(zeroGrid({ ...r, unit: "ms" }, true)).toBeNull();
    expect(zeroGrid({ ...r, unit: "%" }, false)).toBeNull();
    expect(zeroGrid({ ...r, unit: "%" }, true)).not.toBeNull();
  });
  it("draws a gap, not 0, where the data was deleted", () => {
    const r = { startMs: 0, endMs: 50, stepMs: 10, series: [s([[20, 3], [40, 1]])] };
    expect(align(r.series, zeroGrid({ ...r, warnings: [{ code: "W_RANGE_CLAMPED" }] }, true))[1]).toEqual([null, null, 3, 0, 1]);
    expect(align(r.series, zeroGrid({ ...r, warnings: [] }, true))[1]).toEqual([0, 0, 3, 0, 1]);
  });
});
