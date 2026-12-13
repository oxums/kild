import { describe, expect, it } from "vitest";
import type { WireRef } from "@/api/types";
import { ago, applyTraffic, dropShown, nextShown, setVarWire, wireReason } from "./wireset";

const vars: WireRef = { a: "a", b: "b", sources: ["vars"], refs: [{ from: "a", key: "REDIS_URL" }] };
const both: WireRef = { a: "a", b: "c", sources: ["vars", "traffic"], lastSeen: "2026-12-13T10:00:00Z" };
const traffic: WireRef = { a: "b", b: "c", sources: ["traffic"], lastSeen: "2026-12-13T10:00:00Z" };

describe("applyTraffic", () => {
  it("replaces the traffic side, keeps variable wires, drops expired traffic-only wires", () => {
    const out = applyTraffic([vars, both, traffic], [{ a: "d", b: "a", lastSeen: "2026-12-13T11:00:00Z" }]);
    expect(out).toEqual([
      vars,
      { a: "a", b: "c", sources: ["vars"], lastSeen: undefined },
      { a: "a", b: "d", sources: ["traffic"], lastSeen: "2026-12-13T11:00:00Z" },
    ]);
  });
  it("adds traffic to a variable wire as a second source", () => {
    expect(applyTraffic([vars], [{ a: "a", b: "b", lastSeen: "x" }])[0]).toEqual({ ...vars, sources: ["vars", "traffic"], lastSeen: "x" });
  });
});

describe("setVarWire", () => {
  it("removing a reference keeps a wire that still has traffic", () => {
    expect(setVarWire([both], "c", "a", false)).toEqual([{ ...both, sources: ["traffic"], refs: undefined }]);
    expect(setVarWire([vars], "b", "a", false)).toEqual([]);
  });
  it("adds a variable wire in a < b order", () => {
    expect(setVarWire([], "z", "m", true)).toEqual([{ a: "m", b: "z", sources: ["vars"], refs: undefined }]);
    expect(setVarWire([traffic], "c", "b", true)[0]!.sources).toEqual(["vars", "traffic"]);
  });
});

describe("nextShown", () => {
  const k = (key: string) => ({ key });
  it("marks new items fresh only after the first draw, and keeps leavers until dropped", () => {
    const first = nextShown([], [k("x"), k("y")], true);
    expect(first.map((s) => [s.item.key, s.fresh, s.leaving])).toEqual([
      ["x", false, false],
      ["y", false, false],
    ]);
    const second = nextShown(first, [k("y"), k("z")], false);
    expect(second.map((s) => [s.item.key, s.fresh, s.leaving])).toEqual([
      ["y", false, false],
      ["z", true, false],
      ["x", false, true],
    ]);
    // Coming back while fading: stays, no longer leaving.
    const third = nextShown(second, [k("x"), k("y"), k("z")], false);
    expect(third.filter((s) => s.leaving)).toEqual([]);
    expect(dropShown(second, "x").map((s) => s.item.key)).toEqual(["y", "z"]);
    expect(dropShown(second, "y")).toHaveLength(3); // only leavers are dropped
  });
});

describe("wireReason", () => {
  const now = Date.parse("2026-12-13T10:02:00Z");
  it("says why the wire exists", () => {
    expect(wireReason(vars, now)).toBe("References REDIS_URL");
    expect(wireReason(traffic, now)).toBe("Traffic, last 2 min ago");
    expect(wireReason({ ...both, refs: [{ from: "a", key: "A" }, { from: "a", key: "B" }, { from: "c", key: "C" }] }, now)).toBe("References A, B +1 · Traffic, last 2 min ago");
  });
  it("formats ages compactly", () => {
    expect(ago("2026-12-13T10:01:40Z", now)).toBe("just now");
    expect(ago("2026-12-13T07:02:00Z", now)).toBe("3 h ago");
  });
});
