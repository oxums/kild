import { describe, expect, it } from "vitest";
import { project, Rope, ropePath, type RopeParams } from "./rope";

const P: RopeParams = { slack: 1.12, gravity: 900, damping: 0.06, iterations: 12, minLength: 60 };
const dt = 1 / 60;

function finite(r: Rope) {
  for (let i = 0; i < r.n; i++) if (!Number.isFinite(r.x[i]!) || !Number.isFinite(r.y[i]!)) return false;
  return true;
}

describe("Rope", () => {
  it("settles to rest and then stays asleep", () => {
    const r = new Rope(18);
    r.reset(0, 0, 300, 0);
    let still = 0;
    let frames = 0;
    for (; frames < 2000 && still < 20; frames++) still = r.step(dt, 0, 0, 300, 0, P) < 0.02 ? still + 1 : 0;
    expect(still).toBe(20);
    expect(frames).toBeLessThan(1000);
    // Hangs below the line between its ends.
    expect(r.y[9]!).toBeGreaterThan(10);
  });

  it("roughly preserves its length (slack × distance)", () => {
    const r = new Rope(18);
    r.reset(0, 0, 400, 100);
    r.settle(0, 0, 400, 100, P, 0.001, 2000);
    const want = Math.hypot(400, 100) * P.slack;
    expect(Math.abs(r.length() - want) / want).toBeLessThan(0.05);
  });

  it("stays finite under a huge dt", () => {
    const r = new Rope(18);
    r.reset(0, 0, 300, 0);
    for (let i = 0; i < 50; i++) r.step(1000, 0, 0, 300, 0, P);
    expect(finite(r)).toBe(true);
  });

  it("stays finite with NaN/negative dt", () => {
    const r = new Rope(10);
    r.reset(0, 0, 100, 0);
    r.step(NaN, 0, 0, 100, 0, P);
    r.step(-5, 0, 0, 100, 0, P);
    expect(finite(r)).toBe(true);
  });

  it("survives teleporting endpoints and comes to rest again", () => {
    const r = new Rope(18);
    r.reset(0, 0, 300, 0);
    for (let i = 0; i < 30; i++) r.step(dt, i % 2 ? 1e6 : -1e6, i * 1e5, 300, -1e6, P);
    expect(finite(r)).toBe(true);
    const frames = r.settle(0, 0, 300, 0, P, 0.02, 5000);
    expect(frames).toBeLessThan(5000);
    expect(finite(r)).toBe(true);
    expect(Math.abs(r.length() - 300 * P.slack) / (300 * P.slack)).toBeLessThan(0.05);
  });

  it("handles zero-length ropes (both ends on the same point)", () => {
    const r = new Rope(18);
    r.reset(50, 50, 50, 50, P);
    r.settle(50, 50, 50, 50, P, 0.02, 3000);
    expect(finite(r)).toBe(true);
    // Hangs as a loop of at least the minimum length.
    expect(r.length()).toBeGreaterThan(P.minLength * 0.9);
    expect(Math.max(...r.y)).toBeGreaterThan(50 + 10);
  });

  it("kick makes it swing, then it settles", () => {
    const r = new Rope(18);
    r.reset(0, 0, 300, 0);
    r.settle(0, 0, 300, 0, P, 0.01);
    r.kick(0, 400);
    expect(r.step(dt, 0, 0, 300, 0, P)).toBeGreaterThan(1);
    expect(r.settle(0, 0, 300, 0, P, 0.02, 2000)).toBeLessThan(2000);
  });

  it("hang draws a static sag of the right length", () => {
    const r = new Rope(32);
    r.hang(0, 0, 300, 0, P);
    expect(r.y[16]!).toBeGreaterThan(20);
    expect(Math.abs(r.length() - 300 * P.slack) / (300 * P.slack)).toBeLessThan(0.08);
  });
});

describe("path and projection", () => {
  it("draws a smooth path through the points", () => {
    expect(ropePath([0, 10, 20], [0, 10, 0])).toBe("M0 0Q10 10 15 5L20 0");
    expect(ropePath([0, 1], [0, 1])).toBe("M0 0L1 1");
  });

  it("projects onto the nearest segment with its tangent", () => {
    const p = project([0, 100, 200], [0, 0, 100], 50, 20);
    expect(p.x).toBeCloseTo(50);
    expect(p.y).toBeCloseTo(0);
    expect(p.dist).toBeCloseTo(20);
    expect(p.tx).toBeCloseTo(1);
    expect(p.t).toBeCloseTo(0.25);
  });
});
