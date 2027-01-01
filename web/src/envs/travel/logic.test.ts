import { describe, expect, it } from "vitest";
import type { HistoryEntry } from "../life/api";
import type { Ability, Deployed, Point, Row, Run, State } from "./api";
import {
  beforeOf, canStop, canUndo, deniedOf, happened, lastOfThose, lost, noticesOf, openRun, picksOf, undoFirst,
  type Reach
} from "./logic";

const S = 1000;
const MIN = 60 * S;
const H = 60 * MIN;
const D = 24 * H;
const T = Date.parse("2026-12-20T12:00:00Z");
const iso = (t: number) => new Date(t).toISOString();

const state = (abilities: Ability[], o: Partial<State> = {}) => ({ abilities, points: [], read: T, ...o }) as unknown as State;
const point = (at: number, o: Partial<Point> = {}) => ({ id: `p${at}`, at: iso(at), reason: "schedule", name: "", state: "done", missed: [], wide: false, parts: [], ...o }) as unknown as Point;
const row = (name: string, o: Partial<Row> = {}): Row => ({ resourceId: name.toLowerCase(), name, kind: "service", engine: "", does: "settings", inCopy: "settings", notes: [], volumes: [], ...o }) as Row;
const run = (o: Partial<Run> = {}): Run =>
  ({ id: "r1", environmentId: "e1", intoEnvironmentId: "e1", intoName: "staging", mode: "back", what: "everything", at: iso(T - H), auto: true, state: "preparing", createdAt: iso(T), updatedAt: iso(T), items: [], services: [], notes: [], error: null, readyAt: null, readyUntil: null, downFrom: null, downTo: null, doneAt: null, undoUntil: null, keptUntil: null, ...o }) as Run;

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

describe("the plan", () => {
  const rows = [row("Web"), row("Postgres", { does: "returns", at: iso(T - H) }), row("Redis", { does: "returns", at: iso(T - H) }), row("Mongo", { does: "returns", at: iso(T) }), row("Old", { does: "removed" }), row("Files", { does: "blocked" }), row("API", { runs: "missing" }), row("Media", { does: "stays" }), row("Queue", { does: "stays", why: "It had no data yet by then." })];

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
});
