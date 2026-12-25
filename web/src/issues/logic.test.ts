import { describe, expect, it } from "vitest";
import { asText, barsOf, cameBack, foldFrames, hold, ignoredFor, marksOf, mergeInto, noLogs, noMerge, nothingNew, parseSearch, patched, queryOf, stillIn, undoOf } from "./logic";
import type { IssueDeployment, IssueFrame, IssueView } from "./types";

const dep = (id: string, createdAt = "2026-12-20T10:00:00Z"): IssueDeployment => ({ id, title: `Deploy ${id}`, commitSha: `${id}000000000`, state: "active", createdAt, count: 0 });
const issue = (p: Partial<IssueView> = {}): IssueView => ({
  id: "iss_1",
  serviceId: "res_web",
  environmentId: "env_1",
  type: "TypeError",
  message: "x is undefined",
  function: "pay",
  file: "src/pay.ts",
  line: 7,
  status: "open",
  firstSeen: "2026-12-20T10:00:00Z",
  lastSeen: "2026-12-22T10:00:00Z",
  count: 3,
  rules: 1,
  serviceName: "Web",
  environmentName: "production",
  day: [],
  canEdit: true,
  ...p,
});
const frame = (app: boolean, file: string): IssueFrame => ({ app, file, function: "f", text: `at f (${file})` });

describe("the address", () => {
  it("keeps what it knows and drops the rest", () => {
    expect(parseSearch({ status: "resolved", sort: "count", q: 502, env: "env_1", issue: "iss_1", service: 4, other: "x" })).toEqual({ status: "resolved", sort: "count", q: "502", env: "env_1", issue: "iss_1", service: undefined, deployment: undefined });
    expect(parseSearch({ status: "open", sort: "last", q: "" })).toEqual({});
    expect(parseSearch({ q: "a".repeat(500) }).q).toHaveLength(200);
  });
  it("asks for open ones, last seen first, by default", () => {
    expect(queryOf({ issue: "iss_1" })).toEqual({ status: "open", sort: "last" });
  });
});

describe("folding a stack trace", () => {
  it("keeps the app's lines and makes one row of each run of library lines", () => {
    const rows = foldFrames([frame(true, "src/a.ts"), frame(false, "node_modules/express/a.js"), frame(false, "node_modules/koa/b.js"), frame(true, "src/b.ts"), frame(false, "node:internal/x")]);
    expect(rows.map((r) => (r.kind === "lib" ? r.label : r.frame.file))).toEqual(["src/a.ts", "2 lines in node_modules", "src/b.ts", "1 line in the runtime"]);
    expect(rows.map((r) => r.at)).toEqual([0, 1, 3, 4]);
  });
  it("says libraries when they are in several places", () => {
    expect(foldFrames([frame(false, "HikariPool.java"), frame(false, "/usr/lib/x")])).toMatchObject([{ label: "2 lines in libraries" }]);
    expect(foldFrames([])).toEqual([]);
  });
});

describe("what a status says", () => {
  it("still in: a resolved one that occurred after it was resolved", () => {
    const old = dep("a1b2c3d");
    expect(stillIn(issue({ status: "resolved", resolvedAt: "2026-12-22T09:00:00Z", lastIn: old }))).toBe(old);
    expect(stillIn(issue({ status: "resolved", resolvedAt: "2026-12-22T11:00:00Z", lastIn: old }))).toBeUndefined();
    expect(stillIn(issue({ lastIn: old }))).toBeUndefined();
  });
  it("came back only while it is open", () => {
    expect(cameBack(issue({ returnedAt: "2026-12-22T09:00:00Z" }))).toBe(true);
    expect(cameBack(issue({ returnedAt: "2026-12-22T09:00:00Z", status: "ignored" }))).toBe(false);
  });
  it("says how long it is ignored", () => {
    const now = Date.parse("2026-12-22T10:00:00Z");
    expect(ignoredFor(issue({ status: "ignored" }), now)).toBe("for ever");
    expect(ignoredFor(issue({ status: "ignored", ignoreLeft: 87 }), now)).toBe("until 87 more");
    expect(ignoredFor(issue({ status: "ignored", ignoreUntil: "2026-12-22T13:00:00Z" }), now)).toBe("for 3 hours more");
  });
});

it("says of a deployment without new errors only what is true of it", () => {
  const say = (s: Parameters<typeof nothingNew>[0], live: boolean) => nothingNew(s, live, "2 hours").text;
  expect(say("building", false)).toBe("Nothing of it runs yet.");
  expect(say("deploying", false)).toContain("still starting");
  expect(say("active", true)).toBe("No new errors since this went live 2 hours ago.");
  expect(say("crashed", false)).toContain("crashed while starting");
  expect(say("crashed", true)).toBe("No new errors before it crashed.");
  expect(say("failed", false)).toContain("before it went live");
});

describe("changing and changing back", () => {
  it("puts back the status with what belonged to it, and only what was changed", () => {
    expect(undoOf(issue(), { status: "resolved", resolvedIn: "running" })).toEqual({ status: "open" });
    expect(undoOf(issue({ status: "ignored", ignoreLeft: 5 }), { status: "open" })).toEqual({ status: "ignored", ignoreCount: 5 });
    expect(undoOf(issue({ status: "ignored", ignoreUntil: "2027-01-01T00:00:00Z" }), { status: "resolved" })).toEqual({ status: "ignored", ignoreUntil: "2027-01-01T00:00:00Z" });
    expect(undoOf(issue({ status: "resolved", resolvedIn: dep("dep_1") }), { status: "open" })).toEqual({ status: "resolved", resolvedIn: "dep_1" });
    expect(undoOf(issue({ assignee: { id: "u1", name: "Ada" } }), { assignee: "u2" })).toEqual({ assignee: "u1" });
    expect(undoOf(issue(), { assignee: "u2" })).toEqual({ assignee: "" });
  });
  it("shows the change before the answer", () => {
    const x = patched(issue({ returnedAt: "2026-12-22T09:00:00Z", ignoreLeft: 3 }), { status: "resolved" }, undefined, 0);
    expect(x).toMatchObject({ status: "resolved", resolvedAt: new Date(0).toISOString(), ignoreLeft: undefined });
    // The server keeps it for an undo; it shows only while open.
    expect(x.returnedAt).toBeTruthy();
    expect(cameBack(x)).toBe(false);
  });
  it("merges only errors of one service, into the most frequent", () => {
    const a = issue();
    const b = issue({ id: "iss_2", count: 9 });
    expect(noMerge([a, b])).toBe(false);
    expect(mergeInto([a, b])).toBe(b);
    expect(noMerge([a])).toBeTruthy();
    expect(noMerge([a, issue({ serviceId: "res_api" })])).toContain("one service");
    expect(noMerge([a, issue({ other: true })])).toBeTruthy();
    expect(noMerge([a, issue({ canEdit: false })])).toContain("editor role");
  });
});

describe("the list while someone reads", () => {
  it("shows what the server says at the top", () => {
    expect(hold(["a", "b"], ["n", "b", "a"], true)).toEqual({ ids: ["n", "b", "a"], fresh: 0 });
  });
  it("keeps its order further down, counts new ones, and lets the next page in", () => {
    expect(hold(["a", "b", "c"], ["n", "c", "a", "b", "d", "e"], false)).toEqual({ ids: ["a", "b", "c", "d", "e"], fresh: 1 });
    expect(hold(["a", "b"], ["b"], false)).toEqual({ ids: ["b"], fresh: 0 });
    expect(hold(["a"], ["x", "y"], false)).toEqual({ ids: ["x", "y"], fresh: 0 });
  });
});

describe("the chart", () => {
  it("adds hours up to bars, whole ones at the new end", () => {
    const c = { from: "2026-12-20T00:00:00Z", stepMs: 3600_000, counts: [1, 2, 3, 4, 5] };
    expect(barsOf(c, 3).map((b) => b.count)).toEqual([1, 5, 9]);
    expect(barsOf(c, 9)).toHaveLength(5);
    expect(barsOf(c, 3).at(-1)!.until).toBe(Date.parse(c.from) + 5 * 3600_000);
  });
  it("puts deployments where they were made, and leaves out older ones", () => {
    const from = Date.parse("2026-12-20T00:00:00Z");
    expect(marksOf([dep("b", "2026-12-20T18:00:00Z"), dep("a", "2026-12-20T12:00:00Z"), dep("old", "2026-12-01T00:00:00Z")], from, from + 24 * 3600_000).map((m) => [m.d.id, m.at])).toEqual([["a", 0.5], ["b", 0.75]]);
  });
});

it("copies as text: what, where, how often, the link and what was printed", () => {
  expect(asText(issue({ firstIn: dep("a1b2c3d") }), "https://kild/x", "TypeError: x\n  at pay")).toBe(
    "TypeError: x is undefined\nat pay (src/pay.ts:7)\nWeb in production, 3 times, first seen 2026-12-20T10:00:00.000Z in a1b2c3d, last seen 2026-12-22T10:00:00.000Z\nhttps://kild/x\n\nTypeError: x\n  at pay",
  );
});

it("says why the logs have nothing to show", () => {
  expect(noLogs({ deployment: dep("a"), stream: "stderr" })).toBe(false);
  expect(noLogs({ deployment: dep("a"), stream: "otlp" })).toContain("OpenTelemetry");
  expect(noLogs({})).toContain("gone");
});
