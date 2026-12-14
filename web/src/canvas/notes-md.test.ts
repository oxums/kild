import { describe, expect, it } from "vitest";
import { parseInline, parseNote, toggleCheck } from "./notes-md";

describe("note markdown", () => {
  it("parses headings, lists, checklists, code and paragraphs", () => {
    const b = parseNote("# Title\n\nSome **bold** and _it_ text\ncontinued\n- one\n  - nested\n1. first\n- [ ] todo\n- [x] done\n```\nnpm i\n```\n---");
    expect(b.map((x) => x.type)).toEqual(["h", "p", "li", "li", "li", "li", "li", "code", "hr"]);
    expect(b[1]).toMatchObject({ type: "p", inlines: [{ t: "text", text: "Some " }, { t: "b", text: "bold" }, { t: "text", text: " and " }, { t: "i", text: "it" }, { t: "text", text: " text continued" }] });
    expect(b[3]).toMatchObject({ depth: 1 });
    expect(b[4]).toMatchObject({ ordered: 1, checked: null });
    expect(b[5]).toMatchObject({ checked: false, line: 7 });
    expect(b[6]).toMatchObject({ checked: true });
    expect(b[7]).toEqual({ type: "code", text: "npm i" });
  });

  it("keeps only safe links", () => {
    expect(parseInline("[ok](https://kild.dev) [bad](javascript:alert(1))")).toEqual([
      { t: "a", text: "ok", href: "https://kild.dev" },
      { t: "text", text: " " },
      { t: "text", text: "[bad](javascript:alert(1)" },
      { t: "text", text: ")" },
    ]);
  });

  it("does not treat snake_case as italic, and parses code and strike", () => {
    expect(parseInline("REDIS_URL and `a_b` ~~old~~")).toEqual([
      { t: "text", text: "REDIS_URL and " },
      { t: "code", text: "a_b" },
      { t: "text", text: " " },
      { t: "s", text: "old" },
    ]);
  });

  it("toggles one checkbox line", () => {
    expect(toggleCheck("- [ ] a\n- [x] b", 0)).toBe("- [x] a\n- [x] b");
    expect(toggleCheck("- [ ] a\n- [x] b", 1)).toBe("- [ ] a\n- [ ] b");
    expect(toggleCheck("x", 5)).toBe("x");
  });
});
