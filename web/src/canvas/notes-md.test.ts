import { describe, expect, it } from "vitest";
import { parseInline } from "./notes-md";

describe("note markdown", () => {
  it("keeps only safe links", () => {
    expect(parseInline("[ok](https://kild.dev) [bad](javascript:alert(1))")).toEqual([
      { t: "a", text: "ok", href: "https://kild.dev" },
      { t: "text", text: " " },
      { t: "text", text: "[bad](javascript:alert(1)" },
      { t: "text", text: ")" },
    ]);
  });
});
