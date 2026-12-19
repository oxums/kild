import { describe, expect, it } from "vitest";
import { carried, centre, edgesAt, fitAround, groupAt, resize } from "./groups-geom";

const g = (id: string, x: number, y: number, w: number, h: number) => ({ id, x, y, w, h });
const card = (id: string, x: number, y: number) => ({ id, rect: { x, y, w: 200, h: 100 } });

describe("groupAt", () => {
  const outer = g("outer", 0, 0, 1000, 1000);
  const inner = g("inner", 100, 100, 300, 300);
  it("finds the smallest box under the point", () => {
    expect(groupAt({ x: 200, y: 200 }, [outer, inner])?.id).toBe("inner");
    expect(groupAt({ x: 200, y: 200 }, [inner, outer])?.id).toBe("inner");
    expect(groupAt({ x: 800, y: 800 }, [outer, inner])?.id).toBe("outer");
  });
  it("is empty outside every box", () => expect(groupAt({ x: -5, y: 10 }, [outer, inner])).toBeUndefined());
  it("counts the border as inside", () => expect(groupAt({ x: 0, y: 1000 }, [outer])?.id).toBe("outer"));
});

describe("carried", () => {
  const box = g("a", 0, 0, 500, 400);
  it("takes the cards whose centre is inside, not the ones only overlapping", () => {
    const cards = [card("in", 50, 50), card("edge", 350, 50), card("out", 420, 50), card("far", 900, 900)];
    // "edge" centre x = 450 (inside); "out" centre x = 520 (outside) even though it overlaps.
    expect(carried(box, cards, []).cards).toEqual(["in", "edge"]);
  });
  it("takes groups wholly inside, never itself or a partly overlapping one", () => {
    const groups = [box, g("nested", 10, 10, 100, 100), g("half", 400, 10, 300, 100)];
    expect(carried(box, [], groups).groups).toEqual(["nested"]);
  });
});

describe("fitAround", () => {
  it("pads every side and adds the header on top", () => {
    expect(fitAround([{ x: 100, y: 100, w: 200, h: 100 }, { x: 400, y: 300, w: 200, h: 100 }], 20, 40)).toEqual({ x: 80, y: 40, w: 540, h: 380 });
  });
  it("puts every fitted card's centre inside the box", () => {
    const rects = [{ x: 13.4, y: 7.7, w: 216, h: 108 }];
    const box = { id: "g", ...fitAround(rects, 0, 0)! };
    expect(groupAt(centre(rects[0]!), [box])?.id).toBe("g");
  });
  it("is null without cards", () => expect(fitAround([], 20, 40)).toBeNull());
});

describe("resize", () => {
  const start = { x: 100, y: 100, w: 400, h: 300 };
  const min = { w: 200, h: 120 };
  it("moves only the dragged edges", () => {
    expect(resize(start, { r: true, b: true }, 50, 20, min)).toEqual({ x: 100, y: 100, w: 450, h: 320 });
    expect(resize(start, { l: true }, -30, 999, min)).toEqual({ x: 70, y: 100, w: 430, h: 300 });
  });
  it("stops at the minimum size, keeping the opposite edge still", () => {
    expect(resize(start, { l: true, t: true }, 1000, 1000, min)).toEqual({ x: 300, y: 280, w: 200, h: 120 });
    expect(resize(start, { r: true, b: true }, -1000, -1000, min)).toEqual({ x: 100, y: 100, w: 200, h: 120 });
  });
  it("snaps the dragged edge to the grid", () => expect(resize(start, { r: true }, 13, 0, min, 20)).toEqual({ x: 100, y: 100, w: 420, h: 300 }));
});

describe("edgesAt", () => {
  const r = { x: 0, y: 0, w: 100, h: 100 };
  it("finds corners and edges", () => {
    expect(edgesAt({ x: 99, y: 101 }, r, 4)).toMatchObject({ r: true, b: true, l: false, t: false });
    expect(edgesAt({ x: 50, y: -2 }, r, 4)).toMatchObject({ t: true, l: false, r: false });
  });
  it("is null inside", () => expect(edgesAt({ x: 50, y: 50 }, r, 4)).toBeNull());
});
