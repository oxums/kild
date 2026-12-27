import { describe, expect, it } from "vitest";
import { bars, fmtMs, fmtUnit, heatGrid, intensity, line, mean, parseLines, quantile } from "./heat";

const result = {
  buckets: [
    { lo: 0, hi: 1 },
    { lo: 1, hi: 10 },
    { lo: 10, hi: 100 },
    { lo: 100, hi: 0 },
  ],
  heat: [
    { labels: { service: "a" }, times: [1000, 2000], counts: [[0, 2, 0, 0], [0, 1, 3, 0]] },
    { labels: { service: "b" }, times: [2000], counts: [[0, 1, 0, 0]] },
  ],
};

describe("heatGrid", () => {
  it("merges groups by time and trims empty buckets", () => {
    expect(heatGrid(result)).toEqual({
      times: [1000, 2000],
      buckets: [
        { lo: 1, hi: 10 },
        { lo: 10, hi: 100 },
      ],
      cells: [
        [2, 0],
        [2, 3],
      ],
      max: 3,
      total: 7,
    });
  });

  it("opens the last bucket and handles no data", () => {
    const g = heatGrid({ buckets: result.buckets, heat: [{ labels: {}, times: [1], counts: [[0, 0, 0, 5]] }] });
    expect(g.buckets).toEqual([{ lo: 100, hi: Infinity }]);
    expect(heatGrid({ buckets: result.buckets, heat: [] })).toEqual({ times: [], buckets: [], cells: [], max: 0, total: 0 });
  });
});

describe("quantile and mean", () => {
  const b = [
    { lo: 1, hi: 10 },
    { lo: 10, hi: 100 },
  ];
  it("interpolates on a log scale inside a bucket", () => {
    expect(quantile([2, 2], b, 0.5)).toBeCloseTo(10);
    expect(quantile([2, 2], b, 0.75)).toBeCloseTo(10 * Math.sqrt(10));
    expect(quantile([4], [{ lo: 0, hi: 10 }], 0.5)).toBeCloseTo(5);
    expect(quantile([0, 3], [b[0]!, { lo: 10, hi: Infinity }], 0.99)).toBe(10);
    expect(quantile([0, 0], b, 0.5)).toBeNull();
  });
  it("averages bucket midpoints", () => {
    expect(mean([1, 1], [{ lo: 1, hi: 100 }, { lo: 100, hi: Infinity }])).toBeCloseTo(55);
    expect(mean([0, 0], b)).toBeNull();
  });
});

describe("lines and bars", () => {
  const g = heatGrid(result);
  it("draws one value per time", () => {
    const p50 = line(g, "p50");
    expect(p50).toHaveLength(2);
    expect(p50[0]).toBeCloseTo(Math.sqrt(10));
    expect(line(g, "avg")[0]).toBeCloseTo(Math.sqrt(10));
  });
  it("sums every time into bars", () => {
    expect(bars(g)).toEqual([
      { lo: 1, hi: 10, count: 4 },
      { lo: 10, hi: 100, count: 3 },
    ]);
  });
  it("reads the percentile lines setting", () => {
    expect(parseLines("P50, p99, nope,avg")).toEqual(["p50", "p99", "avg"]);
  });
});

describe("intensity", () => {
  it("is 0 for empty cells, 1 at the max and rises on a log scale", () => {
    expect(intensity(0, 10)).toBe(0);
    expect(intensity(10, 10)).toBeCloseTo(1);
    const lo = intensity(1, 1000);
    expect(lo).toBeGreaterThan(0.12);
    expect(lo).toBeLessThan(intensity(10, 1000));
  });
});

describe("formatting", () => {
  it("shortens durations", () => {
    expect([0.4, 12, 1200, 210_000, Infinity].map(fmtMs)).toEqual(["0.4ms", "12ms", "1.2s", "3.5min", "∞"]);
  });
  it("formats by unit", () => {
    expect(fmtUnit(null)).toBe("–");
    expect(fmtUnit(2048, "B")).toBe("2 KiB");
    expect([fmtUnit(0, "B/s"), fmtUnit(1_200_000, "B/s")]).toEqual(["0 B/s", "1.2 MB/s"]);
    expect(fmtUnit(12.5, "%")).toBe("12.5%");
    expect(fmtUnit(3, "req/s")).toBe("3 req/s");
  });
});
