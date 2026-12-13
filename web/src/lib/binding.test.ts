import { describe, expect, it } from "vitest";
import { parseBinding } from "./binding";

describe("parseBinding", () => {
  it("splits and lowercases", () => expect(parseBinding("Mod+Shift+Z")).toEqual(["mod", "shift", "z"]));
  it("treats empty as unbound", () => {
    expect(parseBinding("")).toBeUndefined();
    expect(parseBinding("  ")).toBeUndefined();
  });
  it("keeps the plus key", () => expect(parseBinding("mod++")).toEqual(["mod", "+"]));
});
