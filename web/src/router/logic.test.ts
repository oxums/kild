import { describe, expect, it } from "vitest";
import { errorsFor, flatten, move, newId, opsFor, ttlText, unflatten } from "./logic";
import { toMaintenance, type Cond, type MaintenanceView } from "./api";

describe("router logic", () => {
  it("flattens one level and round-trips", () => {
    const a: Cond = { field: "path", op: "prefix", value: "/a" };
    const b: Cond = { field: "method", op: "equals", value: "GET" };
    expect(flatten(undefined)).toEqual({ mode: "all", tests: [] });
    expect(flatten({ any: [a, b] })).toEqual({ mode: "any", tests: [a, b] });
    expect(unflatten({ mode: "any", tests: [a, b] })).toEqual({ any: [a, b] });
    expect(unflatten({ mode: "all", tests: [a] })).toEqual(a);
    expect(unflatten({ mode: "all", tests: [] })).toBeUndefined();
    // Nested or negated groups are left to the JSON view.
    expect(flatten({ all: [a, { any: [b] }] })).toBeNull();
    expect(flatten({ not: true, all: [a, b] })).toBeNull();
  });

  it("makes unique ids", () => {
    expect(newId([], "Block /admin!")).toBe("block-admin");
    expect(newId(["rule", "rule-2"])).toBe("rule-3");
  });

  it("moves without mutating and ignores bad indexes", () => {
    const l = [1, 2, 3];
    expect(move(l, 0, 2)).toEqual([2, 3, 1]);
    expect(l).toEqual([1, 2, 3]);
    expect(move(l, 0, 5)).toBe(l);
  });

  it("picks errors for one rule", () => {
    const es = [
      { path: "/1/then", message: "x" },
      { path: "/10", message: "y" },
      { path: "", message: "z" },
    ];
    expect(errorsFor(es, 1)).toEqual([es[0]]);
  });

  it("formats ttl and operators", () => {
    expect(ttlText(7200)).toBe("2 h");
    expect(ttlText(90)).toBe("90 s");
    expect(opsFor("ip")).toContain("cidr");
    expect(opsFor("method")).not.toContain("regex");
  });
});

describe("maintenance", () => {
  it("sends only the settable fields (the server refuses a view's extras)", () => {
    const v: MaintenanceView = { enabled: true, active: true, allowTeam: true, message: "db", teamBypass: true, teamDefault: false, teamDefaultFrom: "project" };
    expect(JSON.parse(JSON.stringify(toMaintenance(v)))).toEqual({ enabled: true, allowTeam: true, message: "db" });
  });
});
