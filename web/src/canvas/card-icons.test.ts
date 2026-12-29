import { describe, expect, it } from "vitest";
import { parseIds, withId } from "./card-icons";

describe("hidden card icons", () => {
  it("reads a list, spaces and all", () => expect(parseIds(" a, b ,,c")).toEqual(["a", "b", "c"]));
  it("adds once, takes out, and leaves the others", () => {
    expect(withId("", "a", true)).toBe("a");
    expect(withId("a,b", "a", true)).toBe("b,a");
    expect(withId("a,b,c", "b", false)).toBe("a,c");
    expect(withId("a", "a", false)).toBe("");
  });
});
