import { describe, expect, it } from "vitest";
import { instantsOf, lengthText, rfc3339, since, skippedEdges, stamp, toWall, shortStamp } from "./time";

const iso = (a: number[] | null) => a?.map((t) => new Date(t).toISOString().replace(".000", ""));

describe("wall time to instants", () => {
  it("finds the one instant on an ordinary day", () => {
    expect(iso(instantsOf("2026-12-21T14:02:07", "Europe/Rome"))).toEqual(["2026-12-21T13:02:07Z"]);
    expect(iso(instantsOf("2026-12-21T14:02", "Asia/Kolkata"))).toEqual(["2026-12-21T08:32:00Z"]);
  });

  it.each([
    ["Europe/Rome", "2026-10-25T02:30:15", ["2026-10-25T00:30:15Z", "2026-10-25T01:30:15Z"]],
    ["America/New_York", "2026-11-01T01:30:00", ["2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z"]],
    ["Australia/Lord_Howe", "2026-04-05T01:45:00", ["2026-04-04T14:45:00Z", "2026-04-04T15:15:00Z"]], // half an hour
  ])("%s: %s happened twice", (tz, wall, want) => expect(iso(instantsOf(wall, tz))).toEqual(want));

  it.each([
    ["Europe/Rome", "2026-03-29T02:30:00", ["2026-03-29T00:59:59Z", "2026-03-29T01:00:00Z"]],
    ["America/New_York", "2026-03-08T02:30:00", ["2026-03-08T06:59:59Z", "2026-03-08T07:00:00Z"]],
  ])("%s: %s was skipped, with both edges", (tz, wall, edges) => {
    expect(instantsOf(wall, tz)).toEqual([]);
    expect(iso(skippedEdges(wall, tz))).toEqual(edges);
  });

  it("refuses what is no time", () => {
    for (const w of ["", "2026-02-30T10:00:00", "2026-12-21", "soon"]) expect(instantsOf(w, "UTC")).toBeNull();
  });

  it("writes RFC 3339 with the offset in force then", () => {
    const [a, b] = instantsOf("2026-10-25T02:30:15", "Europe/Rome")!;
    expect(rfc3339(a!, "Europe/Rome")).toBe("2026-10-25T02:30:15+02:00");
    expect(rfc3339(b!, "Europe/Rome")).toBe("2026-10-25T02:30:15+01:00");
    expect(rfc3339(b!, "America/St_Johns")).toBe("2026-10-24T23:00:15-02:30");
    expect(toWall(a!, "UTC")).toBe("2026-10-25T00:30:15");
  });

  it("short times name their offset in the hour that exists twice, only there", () => {
    const at = (iso: string) => shortStamp(Date.parse(iso), "Europe/Rome", Date.parse("2026-10-25T14:00:00Z"));
    expect(at("2026-10-25T00:30:15Z")).toBe("02:30:15 +02:00");
    expect(at("2026-10-25T01:30:15Z")).toBe("02:30:15 +01:00");
    expect(at("2026-10-25T02:30:15Z")).toBe("03:30:15");
  });

  it("names the year of another year, on the clocks there", () => {
    const at = (iso: string, tz = "UTC") => stamp(Date.parse(iso), tz, Date.parse("2027-01-02T00:00:00Z"));
    expect(at("2026-12-31T23:30:00Z")).toMatch(/2026/);
    expect(at("2027-01-01T10:00:00Z")).not.toMatch(/2027/);
    expect(at("2026-12-31T23:30:00Z", "Europe/Rome")).not.toMatch(/202[67]/); // the new year has begun there
  });

  it("words", () => {
    expect([0, 59_999, 60_000, 7_200_000, 259_200_000].map(since)).toEqual(["0 s ago", "59 s ago", "1 min ago", "2 h ago", "3 days ago"]);
    expect([1, 24, 36, 168].map((h) => lengthText(h * 3_600_000))).toEqual(["1 hour", "1 day", "36 hours", "7 days"]);
  });
});
