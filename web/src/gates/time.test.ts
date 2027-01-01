import { describe, expect, it } from "vitest";
import { fromZoned, toZoned } from "./time";

describe("zoned wall clock", () => {
  it("round-trips, including the day DST starts", () => {
    const cases: [string, string][] = [
      ["2026-03-29T03:30", "Europe/Rome"],
      ["2026-11-01T12:15", "America/New_York"],
      ["2026-01-01T00:00", "Asia/Kolkata"],
    ];
    for (const [local, tz] of cases) {
      expect(toZoned(fromZoned(local, tz)!, tz)).toBe(local);
    }
  });
});
