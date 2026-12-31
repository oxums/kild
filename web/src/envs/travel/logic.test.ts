import { describe, expect, it } from "vitest";
import type { HistoryEntry } from "../life/api";
import type { Ability, Deployed, Plan, Point, Row, Run, State } from "./api";
import {
  backupTimes, beforeOf, canStop, canUndo, copyName, dataText, deniedOf, downFor, groups, happened, holds, keyMove, lacks, lag, lastDown, lastOfThose, lost, names, noticesOf, notStarted, obstacles, openRun, picksOf, removesText, restAt, rowDetail, rowText, runLine, scheduleText, sortRows, spansOf, stepsOf, undoFirst,
  type Reach,
} from "./logic";

const S = 1000;
const MIN = 60 * S;
const H = 60 * MIN;
const D = 24 * H;
const T = Date.parse("2026-12-20T12:00:00Z");
const iso = (t: number) => new Date(t).toISOString();

const ability = (name: string, windows: [from: number, to: number, live?: boolean][] = [], o: Partial<Ability> = {}): Ability =>
  ({ resourceId: name.toLowerCase(), name, kind: "database", engine: "", way: windows.length ? "moment" : "points", stays: false, points: true, windows: windows.map(([from, to, live = false], i) => ({ chainId: `c${i}`, from: iso(from), to: iso(to), live })), gaps: [], backups: [], ...o }) as Ability;
const state = (abilities: Ability[], o: Partial<State> = {}) => ({ abilities, points: [], read: T, ...o }) as unknown as State;
const point = (at: number, o: Partial<Point> = {}) => ({ id: `p${at}`, at: iso(at), reason: "schedule", name: "", state: "done", missed: [], wide: false, parts: [], ...o }) as unknown as Point;
const row = (name: string, o: Partial<Row> = {}): Row => ({ resourceId: name.toLowerCase(), name, kind: "service", engine: "", does: "settings", inCopy: "settings", notes: [], volumes: [], ...o }) as Row;
const run = (o: Partial<Run> = {}): Run =>
  ({ id: "r1", environmentId: "e1", intoEnvironmentId: "e1", intoName: "staging", mode: "back", what: "everything", at: iso(T - H), auto: true, state: "preparing", createdAt: iso(T), updatedAt: iso(T), items: [], services: [], notes: [], error: null, readyAt: null, readyUntil: null, downFrom: null, downTo: null, doneAt: null, undoUntil: null, keptUntil: null, ...o }) as Run;

describe("the stretches in which every second can be reached", () => {
  it("say whose data is exact, and where all of it is", () => {
    const s = state([ability("Postgres", [[T - 10 * H, T - 2 * H]]), ability("Mongo", [[T - 6 * H, T - H]])]);
    expect(spansOf(s, null, T).map((x) => [x.from - T, x.to - T, x.who, x.all])).toEqual([
      [-10 * H, -6 * H, ["Postgres"], false],
      [-6 * H, -2 * H, ["Postgres", "Mongo"], true],
      [-2 * H, -H, ["Mongo"], false],
    ]);
  });

  it("keep the gaps, and join what only an archive's change of chain divides", () => {
    const s = state([ability("Postgres", [[T - 9 * H, T - 7 * H], [T - 7 * H, T - 5 * H], [T - 3 * H, T - H]])]);
    expect(spansOf(s, null, T).map((x) => [x.from - T, x.to - T])).toEqual([[-9 * H, -5 * H], [-3 * H, -H]]);
  });

  it("grow with the clock while an archive goes on, and only then", () => {
    const s = state([ability("Postgres", [[T - H, T - 5 * S, true]])]);
    expect(spansOf(s, null, T + 30 * S)[0]!.to).toBe(T + 25 * S);
    expect(spansOf(s, null, T - 30 * S)[0]!.to).toBe(T - 5 * S); // never less than the server said
    expect(spansOf(state([ability("Postgres", [[T - H, T - 5 * S]])]), null, T + 30 * S)[0]!.to).toBe(T - 5 * S);
  });

  it("do not count what stays as it is", () => {
    const s = state([ability("Postgres", [[T - H, T]]), ability("Media", [], { stays: true })]);
    expect(spansOf(s, null, T)).toMatchObject([{ who: ["Postgres"], all: true }]);
  });

  it("are all of the time where nothing has data, once it is known since when", () => {
    expect(spansOf(state([]), T - D, T)).toEqual([{ from: T - D, to: T, who: [], all: true }]);
    expect(spansOf(state([]), null, T)).toEqual([]);
    expect(spansOf(undefined, T - D, T)).toEqual([]);
  });
});

it("goes to a backup only where that is all there is", () => {
  const days = [iso(T - D), iso(T - 2 * D)];
  const only = (name: string, o: Partial<Ability> = {}) => ability(name, [], { way: "backup", backups: days, ...o });
  expect(backupTimes(state([only("Postgres"), only("MySQL", { backups: [iso(T - 2 * D)] }), only("Files", { stays: true, backups: [iso(T)] }), ability("Redis")]))).toEqual([T - 2 * D, T - D]);
  expect(backupTimes(undefined)).toEqual([]);
});

describe("the playhead", () => {
  const r: Reach = { spans: [{ from: T - 3 * H, to: T - 2 * H, who: ["Postgres"], all: true }], points: [T - 9 * H, T - 150 * MIN, T - H] };

  it("comes to rest where something can be gone back to", () => {
    expect(restAt(T - 149 * MIN, r, 2 * MIN)).toBe(T - 150 * MIN); // a point that is close, inside of a span too
    expect(restAt(T - 140 * MIN, r, 2 * MIN)).toBe(T - 140 * MIN); // any second of a span
    expect(restAt(T - 8 * H, r, 2 * MIN)).toBe(T - 9 * H); // else the nearest point
    expect(restAt(T - 115 * MIN, r, 2 * MIN)).toBe(T - 2 * H); // or the end of a span
    expect(restAt(T, { spans: [], points: [] }, 2 * MIN)).toBeNull();
  });

  it("follows the pointer while it is dragged, and stays anywhere with the key", () => {
    expect(restAt(T - 8 * H, r, 2 * MIN, { dragging: true })).toBe(T - 8 * H);
    expect(restAt(T - 9 * H + MIN, r, 2 * MIN, { dragging: true })).toBe(T - 9 * H);
    expect(restAt(T - 9 * H + MIN, r, 2 * MIN, { free: true })).toBe(T - 9 * H + MIN);
  });

  it("goes from point to point with the arrows, and in time with Shift and Page", () => {
    expect(keyMove("ArrowRight", false, T - 9 * H, r)).toBe(T - 150 * MIN);
    expect(keyMove("ArrowLeft", false, T - H, r)).toBe(T - 150 * MIN);
    expect(keyMove("ArrowRight", false, T - H, r)).toBe(T - H);
    expect(keyMove("ArrowLeft", true, T - H, r)).toBe(T - H - MIN);
    expect(keyMove("PageUp", false, T - 4 * H, r)).toBe(T - 3 * H);
    expect(keyMove("PageDown", false, T - 9 * H, r)).toBe(T - 9 * H);
    expect([keyMove("Home", false, T, r), keyMove("End", false, T, r), keyMove("a", false, T, r)]).toEqual([T - 9 * H, T - H, null]);
    expect(keyMove("ArrowRight", false, T - 170 * MIN, { ...r, points: [] })).toBe(T - 170 * MIN + S);
    expect(keyMove("ArrowRight", false, T, { spans: [], points: [] })).toBeNull();
  });
});

it("puts what is too close together in one group", () => {
  expect(groups([9, 1, 2, 5, 6], (x) => x, 2)).toEqual([[1, 2], [5, 6], [9]]);
  expect(groups([], (x: number) => x, 2)).toEqual([]);
});

describe("what happened", () => {
  const change = (number: number, at: number, message = ""): HistoryEntry => ({ number, message, author: "Ada", createdAt: iso(at) });
  const deploy = (id: string, at: number, o: Partial<Deployed> = {}): Deployed => ({ id, resourceId: id, revision: 1, state: "active", createdAt: iso(at), title: "", ...o });
  const name = (id: string) => ({ api: "API", worker: "Worker" })[id];

  it("is one thing for one click on Deploy, and right before it is its own point", () => {
    const past = happened([change(1, T - D), change(2, T - 2 * S, "Two copies")], [deploy("api", T, { revision: 2 }), deploy("worker", T + 2 * S, { revision: 2 })], [point(T + 4 * S, { deploymentId: "worker" }), point(T + 3 * S, { deploymentId: "another" }), point(T + S)], name);
    expect(past).toEqual([{ key: "api", at: T, kind: "deploy", text: "Deployed API and Worker", revision: 2, before: T + 4 * S, own: true }]);
    expect(beforeOf(past, T - 2 * S)).toBe(T + 4 * S);
  });

  it("is a second before the settings it deployed where it has no point of its own", () => {
    const past = happened([change(2, T - 2 * S)], [deploy("api", T, { title: "Faster search" }), deploy("worker", T + D)], [point(T + D + S, { deploymentId: "worker" }), point(T + S, { state: "taking", deploymentId: "api" })], name);
    expect(past.map((h) => [h.text, h.before - T])).toEqual([["Deployed API: Faster search", -3 * S], ["Deployed Worker", D + S]]);
  });

  it("counts what was written while it waited or was built", () => {
    const past = happened([change(2, T - S)], [deploy("api", T, { revision: 2, deployStartedAt: iso(T + 5 * MIN + 300) }), deploy("worker", T, { revision: 2, deployStartedAt: iso(T + 9 * MIN) })], [], name);
    expect(past.map((h) => h.before - T)).toEqual([5 * MIN - S]);
    expect(beforeOf(past, T - S)).toBe(T - 2 * S); // its settings were there from the start
  });

  it("is before the change itself where that deleted something: it stopped at once, and the point of a deployment is without it", () => {
    const api = deploy("api", T, { revision: 2, deployStartedAt: iso(T + 5 * MIN), deleted: ["Mail"] });
    const past = happened([change(2, T - S)], [api, { ...api, id: "worker", resourceId: "worker" }], [point(T + 5 * MIN, { deploymentId: "api" })], name);
    expect(past).toMatchObject([{ text: "Deployed API and Worker, deleted Mail", before: T - 2 * S, own: false }]);
    expect(beforeOf(past, T - S)).toBe(T - 2 * S);
  });

  it("is before another change of the same moment, too: that may have deleted something, but not when it was applied at once", () => {
    const right = (message?: string) => happened([change(2, T - 3 * S, message), change(3, T - S)], [deploy("api", T, { revision: 3, deployStartedAt: iso(T + 5 * MIN) })], [point(T + 5 * MIN, { deploymentId: "api" })], name);
    expect(right("Delete Mail")).toMatchObject([{ before: T - 4 * S, own: false }]);
    expect(right("Applied at once: Mail stays as it is")).toMatchObject([{ before: T + 5 * MIN, own: true }]);
  });

  it("leaves out what never ran, and the first revision", () => {
    const gone = (id: string, state: string, step?: string) => deploy(id, T - 2 * H, { state, step });
    const past = happened([change(1, T - D), change(2, T - H, "More memory"), change(3, T)], [gone("api", "cancelled", "build"), gone("api", "cancelled"), gone("api", "failed", "gate"), gone("worker", "queued"), gone("worker", "skipped")], [], name);
    expect(past.map((h) => [h.kind, h.text, h.before - T])).toEqual([["change", "More memory", -H - S], ["change", "Revision 3", -S]]);
    expect(beforeOf([], T + 300)).toBe(T - S);
  });

  it("says when one was only tried", () => {
    const [failed, ran] = [deploy("api", T, { state: "failed", step: "start" }), deploy("worker", T)];
    expect(happened([], [failed], [], name)[0]!.text).toBe("Tried to deploy API");
    expect(happened([], [failed, ran], [], name)[0]!.text).toBe("Deployed API and Worker");
  });

  it("ends the time of settings right before others", () => {
    const past = happened([change(2, T - H), change(3, T)], [deploy("api", T - H + S, { revision: 2 })], [], name);
    expect(lastOfThose(past, 2, T - H, T)).toBe(T - S); // not its own deployment
    expect(lastOfThose(past, 3, T)).toBeNull(); // it is still so
    expect(lastOfThose([], 2, T + 300, T + 2 * S)).toBe(T + S); // two changes in one breath
    expect(lastOfThose([], 2, T + 300, T + 700)).toBe(T + 301); // never before those settings
  });

  it("does not end it with a deployment of the same settings, but with one of older ones", () => {
    const end = (d: Deployed) => lastOfThose(happened([change(1, T - D), change(2, T - 2 * H), change(3, T)], [d], [], name), 2, T - 2 * H, T)! - T;
    expect(end(deploy("api", T - H, { revision: 2 }))).toBe(-S); // by hand, or once more
    expect(end(deploy("api", T - 3 * S, { revision: 2 }))).toBe(-S);
    expect(end(deploy("api", T - H, { revision: 1, deployStartedAt: iso(T - 50 * MIN) }))).toBe(-50 * MIN - S); // an older version came back
    expect(end(deploy("api", T + S, { revision: 3, deployStartedAt: iso(T + 5 * MIN) }))).toBe(-S); // what the next deleted is gone while that is built
    expect(end(deploy("api", T - H, { revision: 1, deployStartedAt: iso(T + 5 * MIN) }))).toBe(-S); // an older one that waited until after the next
  });

  it("offers the nearest moment that can be reached, and says when that really is", () => {
    const r: Reach = { spans: [{ from: T - 2 * H, to: T, who: [], all: true }], points: [T - 30 * H, T - 5 * H] };
    const past = happened([], [deploy("api", T - 10 * MIN)], [], name);
    expect(picksOf("deploy, 1h, 6h, 1d, 2d, 0m, soon", r, past, T).map((p) => [p.label, p.t && p.t - T, p.why])).toEqual([
      ["Before the last deployment", -10 * MIN - S, undefined],
      ["An hour ago", -H, undefined],
      ["5 h ago", -5 * H, undefined],
      ["30 h ago", -30 * H, undefined], // and not once more for two days
    ]);
    expect(picksOf("5h, 1d", { spans: [], points: [T - 26 * H, T - 5 * H] }, past, T).map((p) => p.label)).toEqual(["5 hours ago", "A day ago"]);
    expect(picksOf("1h", { spans: [], points: [] }, past, T)).toEqual([{ label: "An hour ago", t: null, why: "There is no point yet." }]);
    expect(picksOf("deploy", r, [], T)[0]).toMatchObject({ t: null, why: "Nothing was deployed yet." });
    expect(picksOf("deploy", r, [], T, "Loading")[0]).toMatchObject({ t: null, why: "Loading" }); // nobody knows that yet
    expect(picksOf("deploy", { spans: [], points: [T] }, past, T)[0]).toMatchObject({ t: null, why: "There is no point from before it." });
  });
});

describe("the page's words", () => {
  it("name a few, and count the rest", () => {
    expect([names([]), names(["A"]), names(["A", "B"]), names(["A", "B", "C"]), names(["A", "B", "C", "D"])]).toEqual(["", "A", "A and B", "A, B and C", "A, B and 2 more"]);
  });

  it("say how long, and how often", () => {
    expect([40 * S, 32 * MIN, 3 * H, 3 * H + 5 * MIN, 49 * H].map(lag)).toEqual(["40 s", "32 min", "3 h", "3 h 5 min", "2 days"]);
    expect(["", "hourly", "nonsense"].map(scheduleText)).toEqual(["By hand", "Every hour", "nonsense"]);
    expect(scheduleText("0 3 * * *")).not.toMatch(/UTC|\*/);
  });

  it("say of which moment the data really is", () => {
    const at = iso(T);
    expect(dataText({ at, source: "moment" }, at, "UTC", T)).toBe("exactly then");
    expect(dataText({ at: iso(T - 32 * MIN), source: "point" }, at, "UTC", T)).toMatch(/11:28:00.* · 32 min earlier$/);
    expect(dataText({ at: iso(T - 32 * MIN), source: "backup" }, at, "UTC", T)).toMatch(/^backup of .*11:28:00.* · 32 min earlier$/);
    expect(dataText({ at: undefined, source: undefined }, at, "UTC", T)).toBe("");
  });

  it("say what becomes of each", () => {
    const say = (r: Row) => rowText(r, iso(T), "UTC", T);
    expect(say(row("Postgres", { does: "returns", source: "backup", at: iso(T - H) }))).toMatchObject({ tone: "warn", text: expect.stringContaining("1 h earlier") });
    expect(say(row("A", { does: "empty" }))).toEqual({ tone: "warn", text: "starts without data" });
    expect(say(row("A", { does: "blocked" }))).toEqual({ tone: "danger", text: "can't go back" });
    expect(say(row("A", { runs: "then" })).text).toBe("as it was then");
    expect([row("A", { does: "removed" }), row("A", { does: "removed", volumes: ["files"] }), row("A", { does: "removed", kind: "kv" })].map((r) => [say(r).text, holds(r)])).toEqual([["goes away", false], ["goes away, with its data", true], ["goes away, with its data", true]]);
    expect(rowDetail(row("A", { runs: "missing", commitSha: "3f9a1c27be", starts: "paused" }))).toBe("its version of then is gone (3f9a1c2), stays paused");
    // Nothing is said twice.
    const paused = row("A", { runs: "then", starts: "paused", notes: ["It was paused by then, so it is not started. Resume it to run it."] });
    expect([rowDetail(paused), rowDetail({ ...paused, commitSha: "3f9a1c27be" })]).toEqual(["", "runs the version of then (3f9a1c2)"]);
    expect([notStarted(paused), notStarted(row("A", { starts: "paused" }))]).toEqual([true, false]); // that one is paused today, too
    expect(say(row("A", { does: "left_out", why: "It was deleted since." })).text).toBe("stays out");
    expect(rowDetail(row("A", { runs: "same", starts: "running" }))).toBe("");
  });

  it("say what goes away, and whether data goes with it", () => {
    const of = (...data: boolean[]) => removesText(data.map((d, i) => ({ name: "ABC"[i]!, data: d })));
    expect([of(), of(false), of(true), of(false, true)]).toEqual(["", "Removes A", "Removes A, with its data", "Removes A and B, with their data"]);
  });

  it("say what a point lacks", () => {
    expect(lacks(point(T))).toBe("");
    expect(lacks(point(T, { missed: [{ resourceId: "a", name: "API", why: "Its machine does not answer." }] }))).toBe("Without API: Its machine does not answer.");
    expect(lacks(point(T, { wide: true, spreadMs: 40 * S }))).toBe("Its data is from 40 s, not from one moment.");
  });
});

describe("the plan", () => {
  const rows = [row("Web"), row("Postgres", { does: "returns", at: iso(T - H) }), row("Redis", { does: "returns", at: iso(T - H) }), row("Mongo", { does: "returns", at: iso(T) }), row("Old", { does: "removed" }), row("Files", { does: "blocked" }), row("API", { runs: "missing" }), row("Media", { does: "stays" }), row("Queue", { does: "stays", why: "It had no data yet by then." })];

  it("puts what needs a person first, and apart what only follows", () => {
    const { data, stays, rest } = sortRows(rows);
    expect(data.map((r) => r.name)).toEqual(["Files", "Old", "Mongo", "Postgres", "Redis", "Queue", "API"]);
    expect([stays, rest].map((l) => l.map((r) => r.name))).toEqual([["Media"], ["Web"]]);
  });

  it("names each obstacle once, with the way it is in", () => {
    const o = (code: string) => ({ code, why: code, fix: "" });
    const p = { rows: [], back: { ok: false, problems: [o("both"), o("back")] }, copy: { ok: false, problems: [o("copy"), o("both")] } } as unknown as Plan;
    expect(obstacles(p).map((x) => [x.code, x.way])).toEqual([["both", undefined], ["back", "back"], ["copy", "copy"]]);
  });

  it("puts what several have in the way for the same reason in one, unless they have other moments to go to", () => {
    const rows = ["A", "B", "C"].map((n) => row(n, { does: "blocked", after: n === "C" ? iso(T) : undefined }));
    const no = { ok: false, problems: rows.map((r) => ({ code: "x", resourceId: r.resourceId, name: r.name, why: "No snapshots.", fix: "Mark it." })) };
    expect(obstacles({ rows, back: no, copy: no } as unknown as Plan).map((o) => [o.who, o.near, o.rows.length])).toEqual([[["A", "B"], [], 2], [["C"], [iso(T)], 1]]);
  });

  it("says what is lost, by when", () => {
    const lose = (l: Parameters<typeof lost>[0]) => lost(l, iso(T), "UTC", T);
    expect(lose(rows.filter((r) => r.does === "returns"))).toMatch(/^Postgres and Redis after .*11:00:00.*, Mongo after .*12:00:00/);
    expect(lose([{ name: "API", at: null }])).toBe(""); // it had no data then
    const part = (name: string, at: number, pointId?: string) => ({ name, at: iso(at), pointId });
    // Two of one point are a moment apart, and a third is of another one.
    expect(lose([part("A", T + 20, "p1"), part("B", T - 20, "p1"), part("C", T)])).toMatch(/^A and B after .*11:59:59, C after .*12:00:00$/);
    expect(lose([part("A", T + 20, "p1"), part("B", T + 60, "p1")])).toBe("A and B"); // the title says when
    // The archive of one has the second in which the point of the other was taken.
    expect(lose([part("A", T), part("B", T + 200, "p1")])).toBe("A and B");
    expect(lose([part("A", T - H), part("B", T - H + 200, "p1"), part("C", T)])).toMatch(/^A and B after .*11:00:00, C after .*12:00:00$/);
  });
});

describe("a run", () => {
  it("can be stopped until it switches, and undone while there is time", () => {
    const l = (["preparing", "ready", "switching", "undoing", "done", "failed", "aborted", "undone"] as const).map((s) => run({ state: s }));
    expect(l.map(openRun)).toEqual([true, true, true, true, false, false, false, false]);
    expect(l.map(canStop)).toEqual([true, true, false, false, false, false, false, false]);
    expect(canUndo(run({ state: "done", undoUntil: iso(T + S) }), T)).toBe(true);
    expect(canUndo(run({ state: "done", undoUntil: iso(T) }), T)).toBe(false);
    expect(canUndo(run({ state: "done", undoUntil: null }), T)).toBe(false);
    expect(canUndo(run({ state: "done", mode: "copy", undoUntil: iso(T + S) }), T)).toBe(false);
    expect(canUndo(run({ state: "undoing", undoUntil: iso(T + S) }), T)).toBe(false);
  });

  it("can be undone only after those that came later", () => {
    const [old, newer] = [run({ state: "done", createdAt: iso(T - H) }), run({ id: "r2", state: "done" })];
    const first = (...later: Partial<Run>[]) => undoFirst([...later.map((o) => ({ ...newer, ...o })), old], old)?.id;
    expect([first({}), first({ state: "undone" }), first({ mode: "copy" }), first(), undoFirst([newer, old], newer)]).toEqual(["r2", undefined, undefined, undefined, undefined]);
  });

  it("is told about while it goes on, and after it while somebody may want it", () => {
    const told = (runs: Run[] | undefined, now = T, news = D, hidden: string[] = []) => noticesOf(runs, now, news, hidden).map((r) => r.id);
    const done = run({ id: "done", state: "done", undoUntil: iso(T + D) });
    const failed = run({ id: "failed", state: "failed", doneAt: iso(T) });
    const copy = run({ id: "copy", mode: "copy", state: "done", doneAt: iso(T), updatedAt: iso(T + D) });
    expect(told([done, run({ id: "open", state: "switching" })])).toEqual(["open"]);
    expect(told([run({ id: "open" })], T, D, ["open"])).toEqual(["open"]); // what goes on can't be hidden
    expect([told([done]), told([done], T, D, ["done"]), told([done], T + 2 * D, 3 * D)]).toEqual([["done"], [], []]);
    expect([told([failed, done]), told([copy, done]), told([copy, failed, done])]).toEqual([["failed", "done"], ["copy", "done"], ["copy", "done"]]); // the undo stays beside what came after it
    expect([told([copy, done], T, D, ["copy"]), told([copy, done], T, D, ["done"])]).toEqual([["done"], ["copy"]]);
    expect([told([failed], T + 2 * D, 3 * D), told([failed], T + 2 * D), told([copy], T + D + S)]).toEqual([["failed"], [], []]); // from its end, whatever wrote it since
    expect([told([run({ state: "aborted" }), done]), told([done, failed]), told(undefined)]).toEqual([["done"], ["done"], []]);
    // An older way back can only be undone after the newer one.
    expect(told([run({ id: "newer", state: "done", undoUntil: iso(T - S) }), done])).toEqual([]);
  });

  it("offers only what this person may do, and says why not", () => {
    const may = { enabled: true, canEdit: true, canGoBack: true, canCopy: true };
    const no = (o: object, guarded = false) => deniedOf(state([], { ...may, ...o }), guarded);
    const [on, off] = [{ edit: false, take: false, undo: false, back: false, copy: false }, "Time travel is off (timetravel.enabled)"];
    expect([no({}), deniedOf(undefined)]).toEqual([on, on]);
    expect(no({ enabled: false })).toEqual({ ...on, take: off, back: off, copy: off }); // what was begun can still be undone
    expect(no({ canEdit: false })).toMatchObject({ edit: "You need edit rights on this environment", take: "You need edit rights on this environment", undo: false });
    expect(no({ canGoBack: false })).toMatchObject({ take: false, undo: "You need edit and deploy rights on this environment", back: "You need edit and deploy rights on this environment" });
    expect(no({ canGoBack: false }, true).back).toMatch(/^It is protected/);
    expect(no({ canCopy: false })).toEqual({ ...on, copy: "You need the right to add environments to this project" });
  });

  it("says in one line how far it is", () => {
    const item = (s: Run["items"][number]["state"]) => ({ resourceId: s, name: s, state: s }) as Run["items"][number];
    expect(runLine(run({ items: [item("ready"), item("copying")] }), "UTC", T)).toMatch(/^Going back to 11:00:00.* · 1 of 2 ready$/);
    expect(runLine(run({ state: "switching", step: "apply" }), "UTC", T)).toMatch(/ · switches$/);
    expect(runLine(run({ state: "done", mode: "copy", intoName: "staging 20 Dec" }), "UTC", T)).toBe("staging 20 Dec is ready");
    expect(runLine(run({ state: "failed" }), "UTC", T)).toMatch(/did not work$/);
    expect(runLine(run({ state: "failed", mode: "copy" }), "UTC", T)).toMatch(/^The copy of 11:00:00.* was not made$/);
  });

  it("shows the services only once their turn came, and leaves nothing running that ended", () => {
    const items = [{ resourceId: "pg", name: "Postgres", source: "point", at: iso(T - H), state: "copying" }] as unknown as Run["items"];
    const services = [{ resourceId: "pg", name: "Postgres", state: "stopped", message: "before" }] as unknown as Run["services"];
    expect(stepsOf(run({ items, services }), "UTC", T).map((s) => [s.name, s.state, s.message])).toEqual([["i:pg", "running", "Copying"], ["s:pg", "pending", ""]]);
    expect(stepsOf(run({ items, services, state: "failed" }), "UTC", T).map((s) => [s.state, s.message])).toEqual([["skipped", "Not finished"], ["pending", ""]]);
    const error = { code: "copy_failed", what: "The copy of Postgres could not be made", why: "The archive is damaged.", fix: "Pick a point." } as Run["error"];
    expect(stepsOf(run({ items: [{ ...items[0]!, state: "failed", message: error!.why }], state: "failed", error }), "UTC", T)).toMatchObject([{ state: "failed", message: "" }]); // the card says it
    expect(stepsOf(run({ items, services, state: "switching" }), "UTC", T)[1]).toMatchObject({ state: "running", message: "before" });
  });

  it("says what runs as before after a way back, and whose logs say why one does not", () => {
    const services = [{ resourceId: "pg", name: "Postgres", state: "running" }, { resourceId: "w", name: "Worker", state: "failed", message: "It crashed.", deploymentId: "d1" }] as Run["services"];
    const say = (state: Run["state"]) => stepsOf(run({ services, state, downFrom: iso(T) }), "UTC", T).map((s) => [s.message, s.failed?.deploymentId]);
    expect([say("done"), say("failed")]).toEqual([[["", undefined], ["It crashed.", "d1"]], [["As before", undefined], ["It crashed.", "d1"]]]);
  });

  it("never says that something goes on once it is over", () => {
    const services = ["stopped", "waiting"].map((state) => ({ resourceId: state, name: state, state })).concat({ resourceId: "w", name: "Worker", state: "waiting", message: "It waits for Postgres." } as never) as Run["services"];
    const items = [{ resourceId: "pg", name: "Postgres", source: "point", at: iso(T - 2 * H), state: "ready" }] as unknown as Run["items"];
    const say = (o: Partial<Run>) => stepsOf(run({ services, items, downFrom: iso(T), ...o }), "UTC", T).map((s) => [s.state, s.message]);
    expect(say({ state: "done" }).slice(1)).toEqual([["skipped", "Not started"], ["skipped", "Not started"], ["pending", "It waits for Postgres."]]);
    expect(say({ state: "undone" }).slice(0, 2)).toEqual([["done", "As before"], ["skipped", "As before"]]);
    expect(say({ state: "failed", downFrom: null })[0]).toEqual(["done", expect.stringContaining("1 h earlier")]); // nothing was switched: the copy was of then
  });

  it("measures how long the services were down", () => {
    const was = run({ downFrom: iso(T - 60 * S), downTo: iso(T - 19 * S) });
    expect(downFor(run(), T)).toBeNull();
    expect(downFor(run({ downFrom: iso(T - 12 * S) }), T)).toBe(12 * S);
    expect(downFor(was, T)).toBe(41 * S);
    expect(lastDown([run({ mode: "copy", downFrom: iso(T), downTo: iso(T) }), run({ downFrom: iso(T) }), was])).toBe(41 * S);
    expect(lastDown([])).toBeNull();
  });
});

it("names a copy as the server does: short enough, and never twice", () => {
  expect(copyName("staging", T, "UTC")).toBe("staging 20 Dec 12:00");
  expect(copyName("staging", T, "UTC", ["staging 20 Dec 12:00", "staging 20 Dec 12:00 2"])).toBe("staging 20 Dec 12:00 3");
  expect(copyName("a".repeat(80), T, "UTC")).toHaveLength(60);
});
