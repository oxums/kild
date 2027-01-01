import { describe, expect, it } from "vitest";
import { instantsOf, rfc3339, toWall, shortStamp } from "./time";

const iso = (a: number[] | null) => a?.map((t) => new Date(t).toISOString().replace(".000", ""));

describe("wall time to instants", () => {
  it.each([
    ["Europe/Rome", "2026-10-25T02:30:15", ["2026-10-25T00:30:15Z", "2026-10-25T01:30:15Z"]],
    ["America/New_York", "2026-11-01T01:30:00", ["2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z"]],
    ["Australia/Lord_Howe", "2026-04-05T01:45:00", ["2026-04-04T14:45:00Z", "2026-04-04T15:15:00Z"]], // half an hour
  ])("%s: %s happened twice", (tz, wall, want) => expect(iso(instantsOf(wall, tz))).toEqual(want));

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
});
