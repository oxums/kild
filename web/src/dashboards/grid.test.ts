import { describe, expect, it } from "vitest";
import { align, bucketCounts, fmtValue, seriesColor } from "./logic";
import { clampBox, collides, compact, firstFree, moveTo } from "./grid";
import type { Panel } from "./types";

const P = (id: string, x: number, y: number, w: number, h: number): Panel => ({ id, title: id, kind: "line", signal: "metrics", query: "cpu", x, y, w, h });
const pos = (ps: Panel[]) => Object.fromEntries(ps.map((p) => [p.id, [p.x, p.y, p.w, p.h]]));
const noOverlap = (ps: Panel[]) => ps.every((a, i) => ps.every((b, j) => i === j || !collides(a, b)));

describe("grid", () => {
  it("compacts panels upward into empty space", () => {
    expect(pos(compact([P("a", 0, 4, 6, 3), P("b", 6, 9, 6, 3), P("c", 0, 10, 12, 2)]))).toEqual({ a: [0, 0, 6, 3], b: [6, 0, 6, 3], c: [0, 3, 12, 2] });
  });

  it("separates overlapping input", () => {
    const out = compact([P("a", 0, 0, 6, 3), P("b", 0, 0, 6, 3)]);
    expect(noOverlap(out)).toBe(true);
  });

  it("pushes panels a moved panel lands on down", () => {
    const out = moveTo([P("a", 0, 0, 6, 3), P("b", 6, 0, 6, 3), P("c", 0, 3, 12, 3)], "c", { x: 0, y: 0 });
    expect(pos(out)).toEqual({ c: [0, 0, 12, 3], a: [0, 3, 6, 3], b: [6, 3, 6, 3] });
    expect(noOverlap(out)).toBe(true);
  });

  it("swaps when a panel is dragged down past another", () => {
    const out = moveTo([P("a", 0, 0, 6, 3), P("b", 0, 3, 6, 3)], "a", { y: 4 });
    expect(pos(out)).toEqual({ b: [0, 0, 6, 3], a: [0, 3, 6, 3] });
  });

  it("resizes, clamping to the grid", () => {
    const out = moveTo([P("a", 8, 0, 4, 3)], "a", { w: 9, h: 40 });
    expect(pos(out)).toEqual({ a: [3, 0, 9, 12] });
    expect(clampBox(P("z", -3, -1, 0, 0))).toMatchObject({ x: 0, y: 0, w: 1, h: 1 });
  });

  it("finds the first free spot", () => {
    expect(firstFree([P("a", 0, 0, 6, 3)], 6, 3)).toEqual({ x: 6, y: 0 });
    expect(firstFree([P("a", 0, 0, 12, 3)], 4, 2)).toEqual({ x: 0, y: 3 });
    expect(firstFree([], 12, 2)).toEqual({ x: 0, y: 0 });
  });

  it("is a no-op for an unknown id", () => {
    const ps = [P("a", 0, 0, 6, 3)];
    expect(moveTo(ps, "zzz", { x: 3 })).toBe(ps);
  });
});

describe("panel helpers", () => {
  const pal = "blue=#4d94f5, orange=#f2a65a, purple=#a372f6, red=#f26b6b";
  it("colours series: a fixed colour for one, the palette in order without red, grey past the end", () => {
    expect(seriesColor(pal, "red", 0, 1)).toBe("#f26b6b");
    expect(seriesColor(pal, undefined, 0, 3)).toBe("#4d94f5");
    expect(seriesColor(pal, undefined, 2, 3)).toBe("#a372f6");
    expect(seriesColor(pal, undefined, 3, 4)).toBe("#8b8b90");
    expect(seriesColor(pal, "purple", 0, 2)).toBe("#a372f6");
    expect(seriesColor(pal, "purple", 1, 2)).toBe("#4d94f5");
  });
  it("aligns series with gaps", () => {
    expect(align([{ points: [[1, 10], [3, 30]] }, { points: [[2, 2]] }])).toEqual([[1, 2, 3], [10, null, 30], [null, 2, null]]);
  });
  it("buckets counts", () => {
    expect(bucketCounts([0, 5, 15, 99, 200], 0, 100, 10)).toEqual([[0, 2], [10, 1], [90, 1]]);
  });
  it("formats units", () => {
    expect(fmtValue(1536, "bytes")).toBe("1.5kb");
    expect(fmtValue(42.4, "count")).toBe("42");
    expect(fmtValue(0.25, "cores")).toBe("250m");
    expect(fmtValue(5.55, "percent")).toBe("5.5%");
  });
});
