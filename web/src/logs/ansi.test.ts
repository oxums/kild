import { describe, expect, it } from "vitest";
import { parseAnsi } from "./ansi";

describe("parseAnsi", () => {
  it("leaves plain text alone", () => {
    expect(parseAnsi("hello")).toEqual({ text: "hello", spans: [] });
  });

  it("strips codes and colours what they cover", () => {
    const { text, spans } = parseAnsi("\x1b[0;39m\x1b[32mok\x1b[39m done \x1b[1;31mERR\x1b[0m");
    expect(text).toBe("ok done ERR");
    expect(spans).toEqual([
      [0, 2, "text-live"],
      [8, 11, "text-crashed font-medium"],
    ]);
  });

  it("drops non-colour escapes and stray ESC", () => {
    expect(parseAnsi("\x1b]0;title\x07a\x1b[2Kb\x1bc").text).toBe("abc");
  });

  it("maps 256-colour codes below 16, ignores truecolour", () => {
    expect(parseAnsi("\x1b[38;5;9mx\x1b[38;2;1;2;3my").spans).toEqual([[0, 1, "text-crashed"]]);
  });
});
