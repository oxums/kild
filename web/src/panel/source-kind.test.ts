import { describe, expect, it } from "vitest";
import { switchKind } from "./source-kind";

describe("source switch", () => {
  it("clears the other sources when switching", () => {
    const v = { repo: "github.com/a/b", branch: "main", image: "x", dockerfileInline: "FROM alpine", builder: "auto" };
    expect(switchKind(v, "image")).toMatchObject({ sourceKind: "image", image: "x", repo: undefined, branch: undefined, dockerfileInline: "" });
    expect(switchKind(v, "git")).toMatchObject({ repo: "github.com/a/b", image: undefined, dockerfileInline: "FROM alpine" });
    expect(switchKind(v, "inline")).toMatchObject({ repo: undefined, image: undefined, dockerfileInline: "FROM alpine", builder: "dockerfile" });
    expect(switchKind(v, "upload")).toMatchObject({ repo: undefined, image: undefined, dockerfileInline: "" });
  });
});
