import { describe, expect, it } from "vitest";
import { fromZoned, toZoned } from "./time";

describe("zoned wall clock", () => {
  it("reads a wall-clock time in the given zone", () => {
    expect(fromZoned("2026-12-19T22:00", "Europe/Rome")?.toISOString()).toBe(
      "2026-12-19T21:00:00.000Z",
    );
    expect(
      fromZoned("2026-07-01T09:00", "America/New_York")?.toISOString(),
    ).toBe("2026-07-01T13:00:00.000Z");
    expect(fromZoned("2026-07-01T09:00", "UTC")?.toISOString()).toBe(
      "2026-07-01T09:00:00.000Z",
    );
  });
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
  it("refuses bad input", () => {
    expect(fromZoned("tomorrow", "UTC")).toBeNull();
    expect(fromZoned("2026-01-01T00:00", "Not/AZone")).toBeNull();
  });
});
