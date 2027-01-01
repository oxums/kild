import { describe, expect, it } from "vitest";
import { flatten, unflatten } from "./logic";
import { type Cond } from "./api";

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
});
