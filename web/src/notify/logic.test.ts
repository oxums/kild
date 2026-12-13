import { describe, expect, it } from "vitest";
import { coverage, rangeIds, dayLabel, eventGroups, eventSummary, groupByDay, healthOf, matches, normalize, targetSummary, toggleAll, toggleEvent, toggleGroup, unreadLabel, urlProblem, validateChannel } from "./logic";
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

  it("groups newest-first items by local day, keeping order", () => {
    const items = [at(0, 14), at(0, 9), at(1, 22), at(1, 1), at(5)].map((createdAt, i) => ({ id: String(i), createdAt }));
    const g = groupByDay(items, now);
    expect(g.map((x) => x.label.slice(0, 5))).toEqual(["Today", "Yeste", g[2]!.label.slice(0, 5)]);
    expect(g.map((x) => x.items.map((i) => i.id))).toEqual([["0", "1"], ["2", "3"], ["4"]]);
  });
});

describe("event patterns", () => {
  it("matches *, group.* and exact names", () => {
    expect(matches("*", "x.y")).toBe(true);
    expect(matches("alert.*", "alert.firing")).toBe(true);
    expect(matches("alert.*", "alerts.x")).toBe(false);
    expect(matches("deployment.failed", "deployment.failed")).toBe(true);
  });

  it("finds group patterns only for single-prefix groups", () => {
    const g = eventGroups(ALL);
    expect(g.find((x) => x.group === "Alerts")!.pattern).toBe("alert.*");
    expect(g.find((x) => x.group === "Custom")!.pattern).toBeNull();
  });

  it("collapses a full group to group.* and everything to *", () => {
    let p = toggleEvent([], "alert.firing", ALL);
    expect(p).toEqual(["alert.firing"]);
    p = toggleEvent(p, "alert.resolved", ALL);
    expect(p).toEqual(["alert.*"]);
    expect(normalize(new Set(ALL.map((e) => e.name)), ALL)).toEqual(["*"]);
  });

  it("expands * when one event is turned off", () => {
    const p = toggleEvent(["*"], "deployment.succeeded", ALL);
    expect(p).toEqual(["alert.*", "deployment.failed", "custom.message", "other.thing"]);
    expect(coverage(p, ALL)).toBe("some");
  });

  it("toggles groups and everything", () => {
    const alerts = eventGroups(ALL)[0]!;
    expect(toggleGroup([], alerts, ALL)).toEqual(["alert.*"]);
    expect(toggleGroup(["alert.firing"], alerts, ALL)).toEqual(["alert.*"]);
    expect(toggleGroup(["alert.*"], alerts, ALL)).toEqual([]);
    expect(toggleAll([], ALL)).toEqual(["*"]);
    expect(toggleAll(["*"], ALL)).toEqual([]);
    expect(toggleAll(normalize(new Set(ALL.map((e) => e.name)), ALL), ALL)).toEqual([]);
  });

  it("keeps patterns the catalogue doesn't know", () => {
    expect(toggleEvent(["future.*"], "alert.firing", ALL)).toEqual(["alert.firing", "future.*"]);
  });
});

describe("summaries", () => {
  it("names groups, events and the severity floor", () => {
    expect(eventSummary(["alert.*", "deployment.failed"], "warning", ALL)).toBe("Alerts, deployment.failed · warning+");
    expect(eventSummary(["*"], "info", ALL)).toBe("Everything");
    expect(eventSummary(["*"], "critical", ALL)).toBe("Everything · critical only");
    expect(eventSummary(["a", "b", "c", "d", "e"], "info", ALL)).toBe("a, b, c +2 more");
  });

  it("says where a channel delivers", () => {
    expect(targetSummary({ type: "email", scope: "user", emails: [] })).toBe("Your email address");
    expect(targetSummary({ type: "email", scope: "project", emails: ["a@x.io", "b@x.io", "c@x.io"] })).toBe("a@x.io, b@x.io +1");
    expect(targetSummary({ type: "slack", scope: "project", url: "https://hooks.slack.com/…/x9Qa" })).toBe("hooks.slack.com/…/x9Qa");
    expect(targetSummary({ type: "inapp", scope: "user" })).toBe("Your inbox");
  });

  it("derives health", () => {
    const base = { enabled: true, failures: 0 };
    expect(healthOf({ ...base, enabled: false })).toBe("off");
    expect(healthOf(base)).toBe("idle");
    expect(healthOf({ ...base, lastSuccessAt: "2026-12-01T00:00:00Z" })).toBe("ok");
    expect(healthOf({ ...base, lastSuccessAt: "2026-12-01T00:00:00Z", lastErrorAt: "2026-12-02T00:00:00Z" })).toBe("failing");
    expect(healthOf({ ...base, failures: 2 })).toBe("failing");
  });

  it("caps the badge at 99+", () => {
    expect(unreadLabel(7)).toBe("7");
    expect(unreadLabel(99)).toBe("99");
    expect(unreadLabel(100)).toBe("99+");
  });
});

describe("validation", () => {
  it("checks webhook URLs per type", () => {
    expect(urlProblem("slack", "https://hooks.slack.com/services/T/B/X", false)).toBeNull();
    expect(urlProblem("slack", "https://example.com/x", false)).toMatch(/hooks.slack.com/);
    expect(urlProblem("discord", "https://discord.com/api/webhooks/1/a", false)).toBeNull();
    expect(urlProblem("discord", "https://discord.com/channels/1", false)).toMatch(/api\/webhooks/);
    expect(urlProblem("webhook", "ftp://x", false)).toMatch(/http/);
    expect(urlProblem("webhook", "", true)).toBeNull();
    expect(urlProblem("webhook", "", false)).not.toBeNull();
  });

  it("validates a channel", () => {
    expect(validateChannel({ name: " ", type: "email", emails: ["nope"], events: [] }, { scope: "user", editing: false })).toEqual({
      name: expect.any(String),
      emails: expect.stringContaining("nope"),
      events: expect.any(String),
    });
    expect(validateChannel({ name: "Mail", type: "email", emails: [], events: ["*"] }, { scope: "user", editing: false })).toEqual({});
    expect(validateChannel({ name: "Mail", type: "email", emails: [], events: ["*"] }, { scope: "project", editing: false })).toHaveProperty("emails");
  });
});

describe("range selection", () => {
  it("selects between two ids either way", () => {
    expect(rangeIds(["a", "b", "c", "d"], "b", "d")).toEqual(["b", "c", "d"]);
    expect(rangeIds(["a", "b", "c", "d"], "c", "a")).toEqual(["a", "b", "c"]);
    expect(rangeIds(["a"], "zz", "a")).toEqual(["a"]);
  });
});
