import { describe, expect, it } from "vitest";
import { alike, axisOf, barsOf, brief, left, mainAction, noAct, parseSearch, roundUp, says, scaleOf, showsRuns, span, statusesFor } from "./logic";
import type { WorkflowRun, WorkflowRunView, WorkflowStep } from "./types";

const T = Date.parse("2027-01-01T10:00:00Z");
const DAY = 86_400_000;
const iso = (ms: number) => new Date(T + ms).toISOString();
const step = (p: Partial<WorkflowStep>): WorkflowStep => ({ position: 1, name: "a", kind: "run", state: "done", attempt: 0, retries: 5, size: 0, askedAt: iso(0), tries: [], ...p });
const run = (p: Partial<WorkflowRunView>): WorkflowRunView => ({ id: "run_1", workflow: "signup", environmentId: "env", serviceId: "s", serviceName: "api", event: "start", status: "done", steps: 1, stepsDone: 1, createdAt: iso(0), startedAt: iso(0), updatedAt: iso(0), attempt: 0, busy: false, bytes: 0, canAct: true, input: null, inputSize: 4, repeats: [], resultSize: 0, timeline: [], ...p });

describe("the time axis", () => {
  it("is to scale without long pauses", () => {
    const s = scaleOf(0, 100, [[0, 50], [60, 100]], 0.12);
    expect(s.cuts).toEqual([]);
    expect(s.at(50)).toBeCloseTo(0.5);
    expect(s.at(-5)).toBe(0);
    expect(s.at(500)).toBe(1);
  });

  it("shortens a week of sleep to its share, and keeps what worked in proportion", () => {
    const s = scaleOf(0, 7 * DAY + 300, [[0, 100], [7 * DAY + 100, 7 * DAY + 300]], 0.12);
    expect(s.cuts).toHaveLength(1);
    expect(s.cuts[0]!.to - s.cuts[0]!.from).toBeCloseTo(0.12, 3);
    const first = s.at(100) - s.at(0);
    const second = s.at(7 * DAY + 300) - s.at(7 * DAY + 100);
    expect(second / first).toBeCloseTo(2, 3);
  });

  it("leaves work room among many pauses, and never goes back", () => {
    const work = Array.from({ length: 200 }, (_, i) => [i * DAY, i * DAY + 10] as const);
    const s = scaleOf(0, 200 * DAY, work, 0.12);
    const idle = s.cuts.reduce((n, c) => n + c.to - c.from, 0);
    expect(idle).toBeLessThan(0.61);
    let before = -1;
    for (let t = 0; t <= 200 * DAY; t += DAY / 7) {
      expect(s.at(t)).toBeGreaterThanOrEqual(before);
      before = s.at(t);
    }
  });

  it("is to scale when nothing but sleep is in it, when the setting says so, and for a run of no length", () => {
    expect(scaleOf(0, DAY, [], 0.12).at(DAY / 2)).toBeCloseTo(0.5);
    expect(scaleOf(0, DAY, [[0, 1]], 1).cuts).toEqual([]);
    expect(scaleOf(5, 5, [[5, 5]], 0.12).at(5)).toBe(0);
  });

  it("changes only now and then while a step works", () => {
    const r = run({ status: "running", timeline: [step({ state: "open", busy: true, startedAt: iso(0) })] });
    const at = (ms: number) => axisOf(r, T + ms, 0.12).at(T + 1000);
    expect(at(6000)).toBe(at(9900));
    expect(at(10_100)).toBeLessThan(at(9900));
    expect([roundUp(900), roundUp(1001), roundUp(7200_001)]).toEqual([1000, 2000, 10_800_000]);
  });

  it("reaches to the end of a sleep that is still to come", () => {
    const sleep = step({ kind: "sleep", state: "open", dueAt: iso(DAY) });
    const r = run({ status: "waiting", timeline: [step({ startedAt: iso(0), endedAt: iso(50) }), { ...sleep, position: 2, askedAt: iso(50) }] });
    const scale = axisOf(r, T + 1000, 0.12);
    expect(scale.at(T + DAY)).toBe(1);
    const bars = barsOf({ ...sleep, askedAt: iso(50) }, scale, T + 1000, false);
    expect(bars.map((b) => b.tone)).toEqual(["idle", "plan"]);
    expect(bars[1]!.to).toBe(1);
  });
});

describe("the bars of a step", () => {
  const flat = { at: (t: number) => (t - T) / 1000, cuts: [] };
  it("shows each failed try, the rest between them and what comes next", () => {
    const s = step({ state: "open", attempt: 2, startedAt: iso(100), dueAt: iso(900), tries: [{ at: iso(100), ms: 50, error: { message: "x" } }, { at: iso(300), ms: 20, error: { message: "x" } }] });
    expect(barsOf(s, flat, T + 500, false)).toEqual([
      { tone: "queue", from: 0, to: 0.1 },
      { tone: "rest", from: 0.1, to: 0.5 },
      { tone: "failed", from: 0.1, to: 0.15 },
      { tone: "failed", from: 0.3, to: 0.32 },
      { tone: "plan", from: 0.5, to: 0.9 },
    ]);
  });
  it("has one for what finished after its run", () => {
    const s = step({ state: "skipped", late: true, startedAt: iso(100), endedAt: iso(500) });
    expect(barsOf(s, flat, T + 9999, true).at(-1)).toMatchObject({ tone: "done", from: 0.1, to: 0.5 });
  });
  it("grows no further once the run is over", () => {
    expect(barsOf(step({ kind: "wait", state: "skipped" }), flat, T + 9999, true)).toEqual([{ tone: "idle", from: 0, to: 0 }]);
  });
});

describe("what fits a run", () => {
  it("offers what helps now", () => {
    const v = (id: string) => ({ id, state: "active", title: "", createdAt: iso(0) });
    expect(mainAction(run({ status: "failed" }))).toBe("retry");
    expect(mainAction(run({ status: "paused" }))).toBe("resume");
    expect(mainAction(run({ status: "stopped", version: v("a"), current: v("a") }))).toBe("resume");
    expect(mainAction(run({ status: "stopped", version: v("a"), current: v("b") }))).toBe("move");
    expect(mainAction(run({ status: "stopped", current: v("b") }))).toBe("move");
    expect(mainAction(run({ status: "stopped" }))).toBe("resume");
    expect(mainAction(run({ status: "waiting" }))).toBe("pause");
    expect(mainAction(run({ status: "done" }))).toBe("rerun");
  });
  it("says why not, as the server would", () => {
    expect(noAct({ status: "done" }, "cancel")).toBe("It is over");
    expect(noAct({ status: "stopped" }, "pause")).toBe("It is not running");
    expect(noAct({ status: "cancelled" }, "rerun")).toBe(false);
  });
  it("keeps what is done with all to the tab that is open", () => {
    expect(statusesFor("cancel", "hold")).toEqual(["paused", "stopped"]);
    expect(statusesFor("retry", undefined)).toEqual(["failed"]);
    expect(statusesFor("retry", "done")).toEqual([]);
  });
});

it("writes times as people say them", () => {
  expect([span(0), span(85), span(1234), span(59_970), span(125_000), span(3 * DAY + 4 * 3_600_000)]).toEqual(["0 ms", "85 ms", "1.2 s", "1m 00s", "2m 05s", "3d 4h"]);
  expect([left(-5), left(44_600), left(DAY * 2)]).toEqual(["0s", "45s", "2d 0h"]);
});

it("says in a line what a run does", () => {
  const r = (p: Partial<WorkflowRun>) => says(run(p as Partial<WorkflowRunView>), T);
  expect(r({ status: "waiting", nextAt: iso(65_000), now: "tomorrow" })).toBe("Goes on in 1m 05s");
  expect(r({ status: "waiting", now: "approval" })).toBe("Waits");
  expect(r({ status: "running", now: "charge" })).toBe("");
  expect(r({ status: "running" })).toBe("Starts");
  expect(r({ status: "paused", reason: "by Ada" })).toBe("Paused by Ada");
  expect(r({ status: "failed", error: { name: "TypeError", message: "no\n  card" } })).toBe("TypeError: no card");
});

it("opens the runs for an address about runs, and drops what it does not know", () => {
  expect(showsRuns(parseSearch({ env: "e", service: "s" }))).toBe(false);
  expect(showsRuns(parseSearch({ workflow: "signup" }))).toBe(true);
  expect(parseSearch({ status: "toString", q: 42, view: "x" })).toEqual(expect.objectContaining({ status: undefined, q: "42", view: undefined }));
});

it("names a pause in as few letters as possible", () => {
  expect([5_000, 80_000, 5 * 60_000, 27 * 3_600_000, 7 * DAY].map(brief)).toEqual(["5s", "80s", "5m", "27h", "7d"]);
});

it("shows an error once that several tries in a row had", () => {
  const t = (message: string, k: number) => ({ at: iso(k), ms: 1, error: { message } });
  expect(alike([t("a", 0), t("a", 1), t("b", 2), t("a", 3)]).map((x) => [x.from, x.tries.length])).toEqual([[0, 2], [2, 1], [3, 1]]);
  expect(alike([])).toEqual([]);
});
