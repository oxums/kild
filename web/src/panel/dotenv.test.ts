import { describe, expect, it } from "vitest";
import { diffVars, nameProblem, parseDotenv, stagedValue, toDotenv } from "./dotenv";

describe("dotenv", () => {
  it("parses comments, exports, quotes and inline comments", () => {
    const { vars, errors } = parseDotenv(
      ['# db', "export PORT=3000", 'GREETING="hello\\nworld"', "LITERAL='a $b \\n'", "URL=http://x # note", 'MULTI="one', 'two"', ""].join("\n"),
    );
    expect(errors).toEqual([]);
    expect(vars).toEqual({ PORT: "3000", GREETING: "hello\nworld", LITERAL: "a $b \\n", URL: "http://x", MULTI: "one\ntwo" });
  });

  it("reports bad lines with their numbers", () => {
    const { errors } = parseDotenv(["OK=1", "nope", "1BAD=2", "KILD_X=3", "OK=4", 'Q="open'].join("\n"));
    expect(errors.map((e) => e.line)).toEqual([2, 3, 4, 5, 6]);
    expect(errors[3]!.message).toMatch(/line 1/);
  });

  it("round-trips through toDotenv", () => {
    const vars = { A: "plain", B: "has space", C: 'q"uote', D: "new\nline", E: "" };
    expect(parseDotenv(toDotenv(vars)).vars).toEqual(vars);
  });

  it("diffs into a staged patch", () => {
    expect(diffVars({ A: "1", B: "2" }, { A: "1", B: "3", C: "4" })).toEqual({ B: "3", C: "4" });
    expect(diffVars({ A: "1" }, {})).toEqual({ A: null });
  });

  it("validates names", () => {
    expect(nameProblem("DATABASE_URL")).toBeNull();
    expect(nameProblem("kild_thing")).toMatch(/reserved/);
    expect(nameProblem("A", new Set(["A"]))).toMatch(/exists/);
  });
});

describe("stagedValue", () => {
  it("reads plain values and never exposes a sealed one's ciphertext", () => {
    expect(stagedValue("x")).toEqual({ value: "x", sealed: false });
    expect(stagedValue({ value: "y", sealed: null })).toEqual({ value: "y", sealed: false });
    expect(stagedValue({ value: "kild:v1:abc", sealed: true })).toEqual({ sealed: true });
    expect(stagedValue(undefined)).toEqual({ value: "", sealed: false });
  });
});
