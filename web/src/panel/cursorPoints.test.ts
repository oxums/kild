import { describe, expect, it } from "vitest";
import { ceilNudge } from "./cursorPoints";

describe("ceilNudge", () => {
  it("undoes uPlot's ceil so the dot lands on the exact position", () => {
    for (const p of [0, 12, 12.2, 12.8, 40.0001]) expect(Math.ceil(p) + ceilNudge(p)).toBeCloseTo(p, 9);
  });
  it("never shifts more than a CSS pixel, and only up or left", () => {
    expect(ceilNudge(12.2)).toBeCloseTo(-0.8, 9);
    expect(ceilNudge(12)).toBe(0);
  });
});
