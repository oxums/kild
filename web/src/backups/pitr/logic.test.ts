import { describe, expect, it } from "vitest";
import { restoreInput, targetMismatch, wizard } from "../logic";
import type { Backup } from "../types";
import type { PitrStatus, PitrTimeline } from "./api";
import { baseMoment, chipOf, costText, judge, keyMove, quickPicks, settle, spansOf, thin, totalFor } from "./logic";

const T = (s: string) => Date.parse(`2026-12-21T${s}Z`);
const now = T("14:00:00");
const GB = 2 ** 30;
const DAY = 86_400_000;
const status = (o: Partial<PitrStatus> = {}): PitrStatus => ({ resourceId: "pg", available: true, enabled: true, state: "protected", chainId: "b", coveredAt: "2026-12-21T13:59:50.4Z", earliest: "2026-12-21T08:00:00.5Z", problem: null, windowMs: 7 * DAY, destinationId: "d", destination: "local", keep: null, storedBytes: 0, estimate: null, warnings: [], nextBaseAt: null, ...o });
const timeline: PitrTimeline = {
  windows: [
    { chainId: "a", from: "2026-12-21T08:00:00.5Z", to: "2026-12-21T10:00:00.9Z", live: false },
    { chainId: "b", from: "2026-12-21T12:00:00Z", to: "2026-12-21T13:59:40Z", live: true },
  ],
  gaps: [{ from: "2026-12-21T10:00:00.9Z", to: "2026-12-21T12:00:00Z", code: "slot_lost", reason: "The log was dropped." }],
  bases: [],
  marks: [
    { at: "2026-12-21T09:00:00Z", kind: "deployment", text: "Deployed API" },
    { at: "2026-12-21T13:30:00.7Z", kind: "deployment", text: "Deployed Web" },
    { at: "2026-12-21T11:00:00Z", kind: "write", text: "Changed data", detail: "DELETE" },
  ],
  now: "2026-12-21T14:00:00Z",
};
const spans = spansOf(timeline, status(), now);

describe("spans", () => {
  it("round inwards to whole seconds, and the live one ends where the status says", () => {
    expect(spans).toEqual([{ from: T("08:00:01"), to: T("10:00:00") }, { from: T("12:00:00"), to: T("13:59:50") }]);
  });

  it("another archive's coveredAt moves nothing", () => {
    expect(spansOf(timeline, status({ chainId: "c" }), now)[1]!.to).toBe(T("13:59:40"));
  });

  it("asleep: later moments are the same data, restored at the archive's exact end", () => {
    const s = spansOf(timeline, status({ state: "asleep" }), now);
    expect(s[1]!.to).toBe(now);
    expect(judge(T("13:59:55"), s, [], "UTC", now)).toEqual({ ok: true, moment: { targetTime: "2026-12-21T13:59:50.4Z" }, note: "Nothing was written after 13:59:50, so you get the same data." });
  });

  it("a window shorter than a second keeps the server's exact moment", () => {
    const at = "2026-12-21T09:00:00.3Z";
    const [s] = spansOf({ ...timeline, windows: [{ chainId: "a", from: at, to: at, live: false }] }, status(), now);
    expect(judge(s!.from, [s!], [], "UTC", now)).toEqual({ ok: true, moment: { targetTime: at, chainId: "a" } });
  });
});

describe("the playhead", () => {
  it("never rests in a gap: the nearest edge, or the next one in a direction", () => {
    expect(settle(T("10:10:00"), spans)).toBe(T("10:00:00"));
    expect(settle(T("11:50:00"), spans)).toBe(T("12:00:00"));
    expect(settle(T("10:10:00"), spans, 1)).toBe(T("12:00:00"));
    expect(settle(T("11:50:00"), spans, -1)).toBe(T("10:00:00"));
    expect(settle(T("09:00:00"), spans)).toBe(T("09:00:00"));
    expect(settle(T("09:00:00"), [])).toBeNull();
  });

  it.each([
    ["ArrowRight", false, "09:00:01"],
    ["ArrowUp", false, "09:00:01"],
    ["ArrowLeft", false, "08:59:59"],
    ["ArrowDown", false, "08:59:59"],
    ["ArrowRight", true, "09:01:00"],
    ["ArrowLeft", true, "08:59:00"],
    ["PageUp", false, "10:00:00"],
    ["PageDown", false, "08:00:01"], // clamped to the start
    ["Home", false, "08:00:01"],
    ["End", false, "13:59:50"],
  ])("%s (shift %s) goes to %s", (key, shift, want) => expect(keyMove(key, shift, T("09:00:00"), spans)).toBe(T(want)));

  it("keys cross a gap, stop at the ends and leave others alone", () => {
    expect(keyMove("ArrowRight", false, T("10:00:00"), spans)).toBe(T("12:00:00"));
    expect(keyMove("ArrowLeft", false, T("12:00:00"), spans)).toBe(T("10:00:00"));
    expect(keyMove("PageUp", false, T("13:30:00"), spans)).toBe(T("13:59:50"));
    expect(keyMove("ArrowLeft", false, T("08:00:01"), spans)).toBe(T("08:00:01"));
    expect(keyMove("a", false, T("09:00:00"), spans)).toBeNull();
  });
});

describe("judge", () => {
  const j = (t: string) => judge(T(t), spans, timeline.gaps, "UTC", now);
  it("says why a moment can't be restored and offers the nearest ones", () => {
    expect(j("11:00:00")).toEqual({ ok: false, why: "No moment between 10:00:00 and 12:00:00 can be restored. The log was dropped.", offer: [T("10:00:00"), T("12:00:00")] });
    expect(j("07:00:00")).toMatchObject({ ok: false, offer: [T("08:00:01")] });
    expect(j("13:59:55")).toMatchObject({ ok: false, offer: [T("13:59:50")] });
    expect(j("15:00:00")).toMatchObject({ ok: false, why: "That moment is in the future." });
    expect(judge(now, [], [], "UTC", now)).toMatchObject({ ok: false, offer: [] });
  });
  it("sends the moment with the zone's offset", () => {
    expect(judge(T("09:00:00"), spans, [], "Europe/Rome", now)).toEqual({ ok: true, moment: { targetTime: "2026-12-21T10:00:00+01:00" } });
  });
});

describe("quick picks", () => {
  it("one second before the newest deployment and write; disabled with the reason when it can't be restored", () => {
    const [five, deploy, write] = quickPicks(timeline, spans, "UTC", now);
    expect(five).toMatchObject({ t: T("13:55:00") });
    expect(five!.why).toBeUndefined();
    expect(deploy).toMatchObject({ t: T("13:29:59"), detail: "Deployed Web" });
    expect(write!.why).toContain("The log was dropped."); // it falls in the gap
  });
  it("without such events, or before the window", () => {
    const old = { ...timeline, marks: [{ at: "2026-12-20T09:00:00Z", kind: "write" as const, text: "Changed data" }] };
    const [, deploy, write] = quickPicks(old, spans, "UTC", now);
    expect(deploy).toMatchObject({ t: null, why: expect.stringContaining("No deployment") });
    expect(write!.why).toContain("older than the archive");
  });
});

describe("words", () => {
  const e = { logPerDay: 1.2 * GB, baseBytes: 1.1 * GB, perDay: 2.3 * GB, total: 0 };
  it("cost, for the window chosen", () => {
    expect(costText(null, 7 * DAY)).toBe("Not enough writes measured yet to estimate the cost.");
    // Nine base backups and eight days of log.
    expect(totalFor(e, 7 * DAY) / GB).toBeCloseTo(9 * 1.1 + 8 * 1.2);
    expect(totalFor(e, DAY)).toBeLessThan(totalFor(e, 7 * DAY));
    expect(costText(e, 7 * DAY)).toMatch(/^About .+ a day, .+ once 7 days are full, before compression\.$/);
    expect(costText(e, DAY)).toContain("once 1 day is full");
  });

  it.each([
    ["protected", "ok"],
    ["starting", "warn"],
    ["behind", "warn"],
    ["attention", "warn"],
    ["asleep", "idle"],
    ["stopped", "idle"],
  ] as const)("chip: %s is %s", (state, tone) => expect(chipOf(status({ state }), "UTC", now)).toMatchObject({ tone }));

  it("chip: the problem is its tooltip, and it is hidden while off", () => {
    expect(chipOf(status({ state: "behind", problem: { code: "x", what: "Can't reach offsite", why: "It timed out.", fix: "Check it." } }), "UTC", now)!.tip).toBe("Can't reach offsite. It timed out. Check it.");
    expect(chipOf(status({ state: "off", enabled: false }), "UTC", now)).toBeNull();
    expect(chipOf(undefined, "UTC", now)).toBeNull();
  });
});

describe("the wizard", () => {
  const source = { envId: "e1", resourceId: "pg" };
  const moment = { targetTime: "2026-12-21T10:00:00+01:00", chainId: "a" };
  it("a moment's request names the source and no backup", () => {
    const body = restoreInput({ moment }, source, "e2", "pg2");
    expect(body).toEqual({ targetTime: moment.targetTime, chainId: "a", sourceEnvironmentId: "e1", sourceResourceId: "pg", targetEnvironmentId: "e2", targetResourceId: "pg2" });
    expect("backupId" in body).toBe(false);
    expect(restoreInput({ backupId: "b1" }, source, "e2", "pg2")).toEqual({ backupId: "b1", targetEnvironmentId: "e2", targetResourceId: "pg2" });
  });
  it("a moment and a backup replace each other", () => {
    const s = wizard({ step: "backup", backupId: "b1" }, { type: "pickMoment", moment });
    expect(s).toMatchObject({ step: "target", moment, backupId: undefined });
    expect(wizard(s, { type: "pickBackup", id: "b2" })).toMatchObject({ backupId: "b2", moment: undefined });
  });
  it("a base backup goes to Postgres only, at the moment it ended", () => {
    const b = { method: "base", engine: "postgres", resourceName: "db", meta: { end_time: "2026-12-21T09:00:00.3Z", chain: "a" } } as unknown as Backup;
    expect(baseMoment(b)).toEqual({ targetTime: "2026-12-21T09:00:00.3Z", chainId: "a" });
    expect(baseMoment({ ...b, method: "dump" })).toBeUndefined();
    expect(targetMismatch(b, { kind: "database", name: "cache", icon: "redis", source: { image: "redis:7" } } as never)).toContain("runs redis");
    expect(targetMismatch(b, { kind: "database", name: "pg", icon: "postgres", source: { image: "postgres:17" } } as never)).toBeNull();
  });
});

it("thins out base backups that would run into each other, never pinned ones or the newest", () => {
  const xs = Array.from({ length: 366 }, (_, i) => ({ i, pinned: i === 1 || i === 100 }));
  const out = thin(xs, 60);
  expect(out.length).toBeLessThanOrEqual(62);
  expect(out.map((x) => x.i)).toEqual(expect.arrayContaining([1, 100, 365]));
  expect(thin(xs.slice(0, 7), 60)).toHaveLength(7);
  expect(thin([], 60)).toEqual([]);
});
