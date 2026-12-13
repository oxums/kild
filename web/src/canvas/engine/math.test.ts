import { describe, expect, it } from "vitest";
import {
  alignGuides,
  fitRect,
  lerpVp,
  marqueeHits,
  nearestInDirection,
  normalizeWheel,
  rectFrom,
  screenToWorld,
  snapMove,
  wheelZoomFactor,
  worldToScreen,
  zoomAt,
} from "./math";

describe("viewport", () => {
  const vp = { x: 100, y: -50, zoom: 2 };
  it("screen ↔ world round-trips", () => {
    const w = screenToWorld(vp, { x: 300, y: 150 });
    expect(w).toEqual({ x: 100, y: 100 });
    expect(worldToScreen(vp, w)).toEqual({ x: 300, y: 150 });
  });
  it("zooms toward a point, keeping it fixed", () => {
    const p = { x: 240, y: 180 };
    const before = screenToWorld(vp, p);
    const next = zoomAt(vp, p, 3, 0.25, 4);
    expect(next.zoom).toBe(3);
    const after = screenToWorld(next, p);
    expect(after.x).toBeCloseTo(before.x);
    expect(after.y).toBeCloseTo(before.y);
  });
  it("clamps zoom", () => {
    expect(zoomAt(vp, { x: 0, y: 0 }, 99, 0.25, 4).zoom).toBe(4);
    expect(zoomAt(vp, { x: 0, y: 0 }, 0.01, 0.25, 4).zoom).toBe(0.25);
  });
  it("fits a rect centred with padding", () => {
    const v = fitRect({ x: 0, y: 0, w: 400, h: 200 }, { w: 1000, h: 1000 }, 0.25, 0.1, 1);
    expect(v.zoom).toBe(1); // capped by max
    const c = screenToWorld(v, { x: 500, y: 500 });
    expect(c).toEqual({ x: 200, y: 100 });
    const tight = fitRect({ x: 0, y: 0, w: 4000, h: 200 }, { w: 1000, h: 1000 }, 0.25, 0.1, 1);
    expect(tight.zoom).toBeCloseTo(1000 / 5000);
  });
  it("interpolates viewports from a to b", () => {
    const size = { w: 800, h: 600 };
    const a = { x: 0, y: 0, zoom: 1 };
    const b = { x: -400, y: 100, zoom: 4 };
    expect(lerpVp(a, b, 0, size)).toEqual(a);
    const end = lerpVp(a, b, 1, size);
    expect(end.x).toBeCloseTo(b.x);
    expect(end.y).toBeCloseTo(b.y);
    expect(lerpVp(a, b, 0.5, size).zoom).toBeCloseTo(2); // geometric
  });
});

describe("wheel", () => {
  it("converts line and page deltas to pixels", () => {
    expect(normalizeWheel({ deltaX: 0, deltaY: 3, deltaMode: 1 })).toEqual({ dx: 0, dy: 48, discrete: true });
    expect(normalizeWheel({ deltaX: 0, deltaY: 1, deltaMode: 2 }, 700).dy).toBe(700);
  });
  it("tells a mouse notch from a trackpad stream", () => {
    expect(normalizeWheel({ deltaX: 0, deltaY: 100, deltaMode: 0 }).discrete).toBe(true);
    expect(normalizeWheel({ deltaX: 0, deltaY: 125, deltaMode: 0 }).discrete).toBe(true);
    expect(normalizeWheel({ deltaX: 0, deltaY: 4.5, deltaMode: 0 }).discrete).toBe(false);
    expect(normalizeWheel({ deltaX: 2, deltaY: 100, deltaMode: 0 }).discrete).toBe(false);
  });
  it("turns shift+wheel sideways", () => {
    expect(normalizeWheel({ deltaX: 0, deltaY: 100, deltaMode: 0, shiftKey: true })).toMatchObject({ dx: 100, dy: 0 });
  });
  it("zooms one step per notch and smoothly for pinch", () => {
    expect(wheelZoomFactor({ dx: 0, dy: 100, discrete: true }, 1.2, 0.01)).toBeCloseTo(1 / 1.2);
    expect(wheelZoomFactor({ dx: 0, dy: -100, discrete: true }, 1.2, 0.01)).toBeCloseTo(1.2);
    expect(wheelZoomFactor({ dx: 0, dy: -10, discrete: false }, 1.2, 0.01)).toBeCloseTo(Math.exp(0.1));
    // A runaway delta is capped.
    expect(wheelZoomFactor({ dx: 0, dy: -5000, discrete: false }, 1.2, 0.01)).toBeCloseTo(Math.exp(1));
  });
});

describe("marquee", () => {
  const items = [
    { id: "a", rect: { x: 0, y: 0, w: 100, h: 50 } },
    { id: "b", rect: { x: 200, y: 0, w: 100, h: 50 } },
  ];
  it("normalises a drag in any direction", () => {
    expect(rectFrom({ x: 50, y: 60 }, { x: 10, y: 20 })).toEqual({ x: 10, y: 20, w: 40, h: 40 });
  });
  it("selects touched or enclosed items", () => {
    const m = rectFrom({ x: 50, y: 10 }, { x: 250, y: 20 });
    expect(marqueeHits(items, m, "touch")).toEqual(["a", "b"]);
    expect(marqueeHits(items, m, "enclose")).toEqual([]);
    expect(marqueeHits(items, { x: -10, y: -10, w: 120, h: 70 }, "enclose")).toEqual(["a"]);
  });
});

describe("snapping", () => {
  const other = { x: 0, y: 0, w: 100, h: 100 };
  it("aligns left edges within the threshold and draws a guide", () => {
    const s = alignGuides({ x: 3, y: 300, w: 50, h: 50 }, [other], 5);
    expect(s.dx).toBe(-3);
    expect(s.dy).toBe(0);
    expect(s.guides).toEqual([{ axis: "x", at: 0, from: 0, to: 350 }]);
  });
  it("aligns centres", () => {
    const s = alignGuides({ x: 300, y: 22, w: 50, h: 50 }, [other], 5);
    expect(s.dy).toBe(3); // centre 47 → 50
  });
  it("ignores far rects", () => {
    expect(alignGuides({ x: 40, y: 300, w: 50, h: 50 }, [other], 5)).toEqual({ dx: 0, dy: 0, guides: [] });
  });
  it("grid snaps the axes no guide claimed", () => {
    const s = snapMove({ x: 3, y: 311, w: 50, h: 50 }, [other], { guides: true, threshold: 5, grid: 24 });
    expect(s.dx).toBe(-3); // guide
    expect(s.dy).toBe(312 - 311); // grid
    expect(snapMove({ x: 13, y: 0, w: 10, h: 10 }, [], { guides: false, threshold: 5, grid: 0 })).toEqual({ dx: 0, dy: 0, guides: [] });
  });
});

describe("spatial navigation", () => {
  const items = [
    { id: "right", rect: { x: 300, y: 10, w: 100, h: 50 } },
    { id: "far-right-aligned", rect: { x: 600, y: 0, w: 100, h: 50 } },
    { id: "below", rect: { x: 0, y: 300, w: 100, h: 50 } },
  ];
  const from = { x: 0, y: 0, w: 100, h: 50 };
  it("picks the nearest in the direction", () => {
    expect(nearestInDirection(from, items, "right")).toBe("right");
    expect(nearestInDirection(from, items, "down")).toBe("below");
    expect(nearestInDirection(from, items, "left")).toBeUndefined();
  });
});
