import { describe, expect, it } from "vitest";
import { layered, unstack } from "./layout";

const n = (id: string, refs: string[] = [], y = 0) => ({ id, refs, x: 0, y, h: 100 });

describe("layered", () => {
  it("puts dependencies left of the services that use them", () => {
    const p = layered([n("web", ["api"]), n("api", ["db", "cache"]), n("db"), n("cache")], 200, 100, 50);
    expect(p.db!.x).toBeLessThan(p.api!.x);
    expect(p.api!.x).toBeLessThan(p.web!.x);
    expect(p.db!.x).toBe(p.cache!.x);
    expect(Math.abs(p.db!.y - p.cache!.y)).toBe(150);
  });

  it("survives cycles and self references", () => {
    const p = layered([n("a", ["b", "a"]), n("b", ["a"])], 200, 100, 50);
    expect(Object.keys(p).sort()).toEqual(["a", "b"]);
    for (const v of Object.values(p)) expect(Number.isFinite(v.x) && Number.isFinite(v.y)).toBe(true);
  });

  it("keeps the layout centred where it was", () => {
    const p = layered([n("a", [], 1000), n("b", [], 1200)], 200, 100, 50);
    const cy = (p.a!.y + p.b!.y + 100) / 2;
    expect(cy).toBeCloseTo(1150, 0);
  });

  it("handles an empty canvas", () => {
    expect(layered([], 200, 100, 50)).toEqual({});
  });
});

describe("unstack", () => {
  it("pushes later stacked cards right until free, and leaves the rest", () => {
    const moved = unstack(
      [
        { id: "a", x: 0, y: 0 },
        { id: "b", x: 3, y: -2 },
        { id: "c", x: 0, y: 0 },
        { id: "d", x: 500, y: 0 },
      ],
      400,
      12,
    );
    expect(moved).toEqual({ b: { x: 403, y: -2 }, c: { x: 800, y: 0 } });
  });
  it("is off at 0", () => {
    expect(unstack([{ id: "a", x: 0, y: 0 }, { id: "b", x: 0, y: 0 }], 400, 0)).toEqual({});
  });
});
