import { describe, expect, it } from "vitest";
import { inSafeZone, pointInTriangle, safeTriangle } from "./safe-triangle";

const sub = { left: 200, top: 100, right: 360, bottom: 300 };

describe("pointInTriangle", () => {
  const a = { x: 0, y: 0 }, b = { x: 10, y: 0 }, c = { x: 0, y: 10 };
  it("detects inside, edge and outside", () => {
    expect(pointInTriangle({ x: 2, y: 2 }, a, b, c)).toBe(true);
    expect(pointInTriangle({ x: 5, y: 0 }, a, b, c)).toBe(true);
    expect(pointInTriangle({ x: 8, y: 8 }, a, b, c)).toBe(false);
    expect(pointInTriangle({ x: -1, y: 2 }, a, b, c)).toBe(false);
  });
  it("is independent of winding order", () => {
    expect(pointInTriangle({ x: 2, y: 2 }, a, c, b)).toBe(true);
  });
});

describe("safeTriangle", () => {
  it("points at the submenu's left edge when it opens to the right", () => {
    const [apex, top, bottom] = safeTriangle({ x: 190, y: 150 }, sub, 4, 6);
    expect(apex).toEqual({ x: 186, y: 150 });
    expect(top).toEqual({ x: 200, y: 94 });
    expect(bottom).toEqual({ x: 200, y: 306 });
  });
  it("points at the right edge when the submenu flipped to the left", () => {
    const left = { left: 20, top: 100, right: 180, bottom: 300 };
    const [apex, top] = safeTriangle({ x: 190, y: 150 }, left, 4, 6);
    expect(apex.x).toBe(194);
    expect(top.x).toBe(180);
  });
});

describe("inSafeZone", () => {
  const exit = { x: 190, y: 120 };
  it("keeps the submenu while moving diagonally towards it", () => {
    expect(inSafeZone(exit, { x: 195, y: 140 }, sub)).toBe(true);
    expect(inSafeZone(exit, { x: 198, y: 250 }, sub)).toBe(true);
  });
  it("lets go when the pointer moves away or straight down a long way", () => {
    expect(inSafeZone(exit, { x: 150, y: 140 }, sub)).toBe(false);
    expect(inSafeZone(exit, { x: 190, y: 200 }, sub)).toBe(false);
  });
  it("is safe anywhere inside the submenu", () => {
    expect(inSafeZone(exit, { x: 300, y: 290 }, sub)).toBe(true);
  });
  it("tolerates jitter just behind the exit point", () => {
    expect(inSafeZone(exit, { x: 188, y: 120 }, sub)).toBe(true);
  });
});
