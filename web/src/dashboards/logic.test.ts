import { describe, expect, it } from "vitest";
import { donutSlices, sliceValue, stack, summarize, switchKinds } from "./logic";

describe("stack", () => {
  it("piles each series on the ones before it, gaps as 0 once something is under them", () => {
    const { data, bands } = stack([
      [1, 2, 3],
      [1, null, 2],
      [10, 20, null],
      [null, null, null],
    ]);
    expect(data).toEqual([
      [1, 2, 3],
      [1, null, 2],
      [11, 20, 2],
      [11, 20, 2],
    ]);
    expect(bands).toEqual([{ series: [2, 1] }, { series: [3, 2] }]);
  });
  it("one series needs no band", () => {
    expect(stack([[1], [5]]).bands).toEqual([]);
  });
});

describe("summarize", () => {
  it("reads now, min, avg, max and sum", () => {
    const [s] = summarize([{ label: "a", color: "#000000", points: [[1, 2], [2, 4], [3, 3]] }]);
    expect(s).toMatchObject({ last: 3, min: 2, avg: 3, max: 4, sum: 9 });
    expect(sliceValue(s!, "count")).toBe(9);
    expect(sliceValue(s!, "bytes")).toBe(3);
  });
  it("a series with no points has no values", () => {
    const [s] = summarize([{ label: "a", color: "#000000", points: null }]);
    expect(s).toMatchObject({ last: undefined, avg: undefined, sum: 0 });
  });
});

describe("donutSlices", () => {
  const it3 = [
    { label: "b", color: "b", value: 2 },
    { label: "a", color: "a", value: 6 },
    { label: "c", color: "c", value: 2 },
  ];
  it("sorts largest first with shares", () => {
    expect(donutSlices(it3, 6).map((s) => [s.label, s.share])).toEqual([
      ["a", 0.6],
      ["b", 0.2],
      ["c", 0.2],
    ]);
  });
  it("merges the smallest past the cap into Other", () => {
    const s = donutSlices(it3, 2, "grey");
    expect(s.map((x) => [x.label, x.value, x.color])).toEqual([
      ["a", 6, "a"],
      ["Other (2)", 4, "grey"],
    ]);
  });
  it("drops zero, negative and broken values; nothing left is no slices", () => {
    expect(donutSlices([{ label: "z", color: "", value: 0 }, { label: "n", color: "", value: -1 }, { label: "x", color: "", value: NaN }], 6)).toEqual([]);
  });
});

describe("switchKinds", () => {
  it("offers what keeps the query valid", () => {
    expect(switchKinds("logs")).toEqual([]);
    expect(switchKinds("heatmap")).toEqual(["heatmap", "histogram", "stat"]);
    expect(switchKinds("line")).toContain("pie");
  });
});
