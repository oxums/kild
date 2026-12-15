import { describe, expect, it } from "vitest";
import { compareVersions, holds, interpolate } from "./cond";

// The same cases as core/templates dynamic_test.go TestConditions: the two evaluators must agree.
describe("conditions", () => {
  const v = { TYPE: "PAPER", ON: "true", OFF: "false", N: "8", V: "1.20.4", S: "a b" };
  it.each([
    ["", true],
    ["${ON}", true],
    ["${OFF}", false],
    ["!${OFF}", true],
    ["${TYPE} == PAPER", true],
    ["TYPE == PAPER", true],
    ["TYPE != PAPER", false],
    ["${N} > 10", false],
    ["${N} >= 8 && ${ON}", true],
    ["${V} >= 1.20", true],
    ["${V} < 1.9", false],
    ['${S} == "a b"', true],
    ["${OFF} || (${ON} && TYPE == PAPER)", true],
    ["${MISSING}", false],
    ["${ON} ==", true], // can't be parsed: holds (the server refuses such templates)
  ])("%s → %s", (expr, want) => {
    expect(holds(expr, v)).toBe(want);
  });
  it("expands ${COND ? a : b} and Compose defaults", () => {
    const at = (s: string) => interpolate(s, (n) => (v as Record<string, string>)[n]);
    expect(at("${ON ? TRUE : FALSE}")).toBe("TRUE");
    expect(at("${OFF ? TRUE : FALSE}")).toBe("FALSE");
    expect(at("${TYPE == PAPER ? 'paper mc' : vanilla}")).toBe("paper mc");
    expect(at("${OFF ? x}")).toBe("");
    expect(at("${NOPE:-fallback}-${N}")).toBe("fallback-8");
    expect(at("${{ db.URL }}")).toBe("${{ db.URL }}");
  });
  it("orders versions", () => {
    expect(compareVersions("1.9", "1.20")).toBe(-1);
    expect(compareVersions("26.4-rc-1", "26.4")).toBe(-1);
    expect(compareVersions("v2.0", "2.0")).toBe(0);
    expect(compareVersions("1.20.1", "1.20")).toBe(1);
  });
});
