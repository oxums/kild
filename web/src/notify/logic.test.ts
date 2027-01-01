import { describe, expect, it } from "vitest";
import { dayLabel, toggleEvent } from "./logic";
import type { EventType } from "./types";

const ev = (name: string, group: string): EventType => ({ name, group, title: name, description: "", severity: "info" });
const ALL: EventType[] = [
  ev("alert.firing", "Alerts"),
  ev("alert.resolved", "Alerts"),
  ev("deployment.failed", "Deployments"),
  ev("deployment.succeeded", "Deployments"),
  ev("custom.message", "Custom"),
  ev("other.thing", "Custom"),
];

describe("days", () => {
  const now = new Date(2026, 11, 13, 15, 0).getTime();
  const at = (d: number, h = 10) => new Date(2026, 11, 13 - d, h, 0).toISOString();

  it("labels today, yesterday, weekdays and older dates", () => {
    expect(dayLabel(at(0, 1), now)).toBe("Today");
    expect(dayLabel(at(1, 23), now)).toBe("Yesterday");
    expect(dayLabel(at(3), now)).toBe(new Date(at(3)).toLocaleDateString(undefined, { weekday: "long" }));
    expect(dayLabel(at(10), now)).toBe(new Date(at(10)).toLocaleDateString(undefined, { weekday: "short", month: "short", day: "numeric" }));
    expect(dayLabel(new Date(2025, 5, 1).toISOString(), now)).toContain("2025");
  });
});

describe("event patterns", () => {
  it("keeps patterns the catalogue doesn't know", () => {
    expect(toggleEvent(["future.*"], "alert.firing", ALL)).toEqual(["alert.firing", "future.*"]);
  });
});
