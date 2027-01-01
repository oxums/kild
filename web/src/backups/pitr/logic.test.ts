import { describe, expect, it } from "vitest";
import { wizard } from "../logic";
import type { PitrStatus, PitrTimeline } from "./api";
import { judge, quickPicks, spansOf } from "./logic";

const T = (s: string) => Date.parse(`2026-12-21T${s}Z`);
const now = T("14:00:00");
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
  it("asleep: later moments are the same data, restored at the archive's exact end", () => {
    const s = spansOf(timeline, status({ state: "asleep" }), now);
    expect(s[1]!.to).toBe(now);
    expect(judge(T("13:59:55"), s, [], "UTC", now)).toEqual({ ok: true, moment: { targetTime: "2026-12-21T13:59:50.4Z" }, note: "Nothing was written after 13:59:50, so you get the same data." });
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
});

describe("the wizard", () => {
  const moment = { targetTime: "2026-12-21T10:00:00+01:00", chainId: "a" };
  it("a moment and a backup replace each other", () => {
    const s = wizard({ step: "backup", backupId: "b1" }, { type: "pickMoment", moment });
    expect(s).toMatchObject({ step: "target", moment, backupId: undefined });
    expect(wizard(s, { type: "pickBackup", id: "b2" })).toMatchObject({ backupId: "b2", moment: undefined });
  });
});
