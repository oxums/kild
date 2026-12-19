import { describe, expect, it } from "vitest";
import { MetricWindow } from "@/live/stores";
import { approach, bucketize, easeOutCubic, linear, retarget, targetRange, tween, tweenAt, tweenDone, xAt } from "./sparkmath";

function ring(samples: [number, number][], cap = 64) {
  const w = new MetricWindow(cap);
  for (const [t, v] of samples) w.push(t, v, 0, 0, 0);
  return w;
}

describe("tween", () => {
  it("runs from start to target and retargets from where it is", () => {
    const tw = tween(0, linear);
    retarget(tw, 100, 0, 1000);
    expect(tweenAt(tw, 500)).toBe(50);
    retarget(tw, 200, 500, 1000); // a new sample mid-slide
    expect(tweenAt(tw, 500)).toBe(50); // no jump
    expect(tweenAt(tw, 1000)).toBe(125);
    expect(tweenDone(tw, 1500)).toBe(true);
    expect(tweenAt(tw, 9999)).toBe(200);
  });

  it("snaps with duration 0 (reduced motion) and from NaN", () => {
    const tw = tween(NaN, easeOutCubic);
    retarget(tw, 5, 0, 0);
    expect(tweenAt(tw, 0)).toBe(5);
    expect(tweenDone(tw, 0)).toBe(true);
  });
});

describe("approach", () => {
  it("eases toward the target independent of frame rate", () => {
    let a = 0;
    for (let i = 0; i < 10; i++) a = approach(a, 1, 10, 400, 0);
    let b = 0;
    for (let i = 0; i < 5; i++) b = approach(b, 1, 20, 400, 0);
    expect(a).toBeCloseTo(b, 10);
    expect(a).toBeGreaterThan(0);
    expect(a).toBeLessThan(1);
  });

  it("lands exactly within eps, snaps with no duration or no start", () => {
    expect(approach(0.9999, 1, 16, 400, 1e-3)).toBe(1);
    expect(approach(0, 1, 16, 0, 0)).toBe(1);
    expect(approach(NaN, 1, 16, 400, 0)).toBe(1);
  });
});

describe("bucketize", () => {
  it("groups by absolute time so a new sample never moves finished buckets", () => {
    const ts = new Float64Array(8);
    const vs = new Float32Array(8);
    const w = ring([[1000, 1], [2000, 3], [3000, 5], [4000, 7], [5000, 9]]);
    const n = bucketize(w, w.netIn, 2000, 0, ts, vs);
    // buckets [0,2000) [2000,4000) [4000,6000)
    expect(n).toBe(3);
    expect([...ts.slice(0, n)]).toEqual([1000, 3000, 5000]);
    expect([...vs.slice(0, n)]).toEqual([1, 4, 8]);

    w.push(6000, 11, 0, 0, 0);
    const before = [...ts.slice(0, 3)];
    const m = bucketize(w, w.netIn, 2000, 0, ts, vs);
    expect(m).toBe(4);
    expect([...ts.slice(0, 3)]).toEqual(before);
    expect(vs[3]).toBe(11);
  });

  it("skips samples before `from` and never overflows the output", () => {
    const w = ring(Array.from({ length: 20 }, (_, i) => [i * 1000, i] as [number, number]));
    const ts = new Float64Array(3);
    const vs = new Float32Array(3);
    expect(bucketize(w, w.netIn, 1000, 15000, ts, vs)).toBe(3);
    expect(ts[0]).toBe(15000);
    expect(bucketize(w, w.netIn, 1000, 0, ts, vs)).toBe(3);
    expect(bucketize(ring([]), w.netIn, 1000, 0, ts, vs)).toBe(0);
  });
});

describe("targetRange", () => {
  it("is min and max, or a band around a flat line", () => {
    expect(targetRange(new Float32Array([3, 1, 2]), 3)).toEqual([1, 3]);
    expect(targetRange(new Float32Array([4, 4]), 2)).toEqual([0, 8]);
    const [lo, hi] = targetRange(new Float32Array([0, 0]), 2);
    expect(hi).toBeGreaterThan(lo);
  });
});

describe("xAt", () => {
  it("puts the head at the right edge and one window back at the left", () => {
    expect(xAt(10_000, 10_000, 5000, 0, 100)).toBe(100);
    expect(xAt(5000, 10_000, 5000, 0, 100)).toBe(0);
    // Sliding the head by one 1 s step moves every point left by span/window.
    expect(xAt(9000, 10_000, 5000, 0, 100) - xAt(9000, 11_000, 5000, 0, 100)).toBe(20);
  });
});
