import { describe, expect, it } from "vitest";
import { hold, undoOf } from "./logic";
import type { IssueDeployment, IssueView } from "./types";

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

describe("changing and changing back", () => {
  it("puts back the status with what belonged to it, and only what was changed", () => {
    expect(undoOf(issue(), { status: "resolved", resolvedIn: "running" })).toEqual({ status: "open" });
    expect(undoOf(issue({ status: "ignored", ignoreLeft: 5 }), { status: "open" })).toEqual({ status: "ignored", ignoreCount: 5 });
    expect(undoOf(issue({ status: "ignored", ignoreUntil: "2027-01-01T00:00:00Z" }), { status: "resolved" })).toEqual({ status: "ignored", ignoreUntil: "2027-01-01T00:00:00Z" });
    expect(undoOf(issue({ status: "resolved", resolvedIn: dep("dep_1") }), { status: "open" })).toEqual({ status: "resolved", resolvedIn: "dep_1" });
    expect(undoOf(issue({ assignee: { id: "u1", name: "Ada" } }), { assignee: "u2" })).toEqual({ assignee: "u1" });
    expect(undoOf(issue(), { assignee: "u2" })).toEqual({ assignee: "" });
  });
});

describe("the list while someone reads", () => {
  it("keeps its order further down, counts new ones, and lets the next page in", () => {
    expect(hold(["a", "b", "c"], ["n", "c", "a", "b", "d", "e"], false)).toEqual({ ids: ["a", "b", "c", "d", "e"], fresh: 1 });
    expect(hold(["a", "b"], ["b"], false)).toEqual({ ids: ["b"], fresh: 0 });
    expect(hold(["a"], ["x", "y"], false)).toEqual({ ids: ["x", "y"], fresh: 0 });
  });
});
