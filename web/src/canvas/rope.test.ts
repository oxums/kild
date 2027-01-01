import { describe, expect, it } from "vitest";
import { Rope, type RopeParams } from "./rope";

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

  it("handles zero-length ropes (both ends on the same point)", () => {
    const r = new Rope(18);
    r.reset(50, 50, 50, 50, P);
    r.settle(50, 50, 50, 50, P, 0.02, 3000);
    expect(finite(r)).toBe(true);
    // Hangs as a loop of at least the minimum length.
    expect(r.length()).toBeGreaterThan(P.minLength * 0.9);
    expect(Math.max(...r.y)).toBeGreaterThan(50 + 10);
  });
});
