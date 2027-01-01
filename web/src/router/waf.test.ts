import { describe, expect, it } from "vitest";
import { pathLabel, scopePath } from "./waf";

describe("scopePath", () => {
  it("offers the path, its folder and everywhere", () => {
    expect(scopePath("/api/orders/7", "path")).toBe("/api/orders/7");
    expect(scopePath("/api/orders/7", "prefix")).toBe("/api/orders/*");
    expect(scopePath("/api/", "prefix")).toBe("/api/*");
    expect(scopePath("/search", "prefix")).toBe("");
    expect(scopePath("/search", "all")).toBe("");
    expect(pathLabel("")).toBe("every path");
    expect(pathLabel("/a")).toBe("/a");
  });
});
