import { describe, expect, it } from "vitest";
import { numberIn, parseTime, unitFor } from "./duration";

describe("round trip", () => {
  it("shows and reads back every ms exactly", () => {
    for (const ms of [0, 1, 999, 1000, 1500, 61_001, 90_000, 86_400_000, 86_400_001, 129_600_000, 3_599_999]) {
      const u = unitFor(ms);
      expect(parseTime(numberIn(ms, u), u)).toBe(ms);
    }
  });
});
