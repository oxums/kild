import { describe, expect, it } from "vitest";
import type { JsonSchema } from "@/api/types";
import { isVisible } from "@/forms/validate";
import { deriveKind, switchKind, withSourceSwitch } from "./source-kind";

describe("source switch", () => {
  it("derives the tab from what is set", () => {
    expect(deriveKind({ image: "nginx:1.27" }, true)).toBe("image");
    expect(deriveKind({ repo: "github.com/a/b" }, false)).toBe("git");
    expect(deriveKind({ dockerfileInline: "FROM alpine" }, true)).toBe("inline");
    expect(deriveKind({}, true)).toBe("upload");
    expect(deriveKind({}, false)).toBe("git");
  });

  it("clears the other sources when switching", () => {
    const v = { repo: "github.com/a/b", branch: "main", image: "x", dockerfileInline: "FROM alpine", builder: "auto" };
    expect(switchKind(v, "image")).toMatchObject({ sourceKind: "image", image: "x", repo: undefined, branch: undefined, dockerfileInline: "" });
    expect(switchKind(v, "git")).toMatchObject({ repo: "github.com/a/b", image: undefined, dockerfileInline: "FROM alpine" });
    expect(switchKind(v, "inline")).toMatchObject({ repo: undefined, image: undefined, dockerfileInline: "FROM alpine", builder: "dockerfile" });
    expect(switchKind(v, "upload")).toMatchObject({ repo: undefined, image: undefined, dockerfileInline: "" });
  });

  it("shows each source's fields under its tab only", () => {
    const schema: JsonSchema = { type: "object", properties: { repo: { type: "string" }, image: { type: "string" }, dockerfileInline: { type: "string" } } };
    const s = withSourceSwitch(schema, "git").properties!;
    expect(isVisible(s.repo!, { sourceKind: "git" })).toBe(true);
    expect(isVisible(s.repo!, { sourceKind: "image" })).toBe(false);
    expect(isVisible(s.image!, { sourceKind: "image" })).toBe(true);
    expect(isVisible(s.dockerfileInline!, { sourceKind: "inline", builder: "dockerfile" })).toBe(true);
    expect(isVisible(s.dockerfileInline!, { sourceKind: "upload", builder: "dockerfile" })).toBe(false);
    expect(withSourceSwitch({ type: "object", properties: { cpu: { type: "number" } } }, "git").properties!.sourceKind).toBeUndefined();
  });
});
