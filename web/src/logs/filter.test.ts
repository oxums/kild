import { describe, expect, it } from "vitest";
import fixture from "../../../core/api/testdata/log-levels.json";
import { compileQuery, detectLevel, matchRanges } from "./filter";

describe("detectLevel", () => {
  it("agrees with the server on the shared fixture", () => {
    for (const c of fixture as { stream: string; text: string; level: string }[]) {
      expect(detectLevel(c.stream, c.text, "error"), `${c.stream} ${c.text}`).toBe(c.level);
    }
  });
});

describe("search", () => {
  it("skips empty matches instead of looping", () => {
    expect(matchRanges("abc", compileQuery("x*", true, false).re!)).toEqual([]);
  });
});
