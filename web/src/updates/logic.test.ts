import { describe, expect, it } from "vitest";
import { cannotApply, hasUpdate, riskyApply, showVersion, sortUpdates, summarize } from "./logic";
import type { UpdateState } from "./types";

const u = (o: Partial<UpdateState>): UpdateState => ({ environmentId: "e", resourceId: "r", projectId: "p", name: "web", image: "app:1", mode: "notify", status: "up-to-date", skipped: [], history: [], ...o });

describe("updates logic", () => {
  it("shows digests short and tags whole", () => {
    expect(showVersion("sha256:abcdef0123456789abcdef")).toBe("abcdef012345");
    expect(showVersion("1.27.3-alpine")).toBe("1.27.3-alpine");
  });
  it("knows when apply is possible", () => {
    expect(cannotApply(u({ latest: "2", current: "1" }))).toBe(false);
    expect(cannotApply(u({ latest: "1", current: "1" }))).toBeTruthy();
    expect(cannotApply(u({ latest: "2", current: "1", status: "soaking" }))).toBeTruthy();
    expect(hasUpdate(u({ latest: "2", current: "1" }))).toBe(true);
  });
  it("flags major versions and databases", () => {
    expect(riskyApply(u({ track: "major", current: "17", latest: "18" }))).toBeTruthy();
    expect(riskyApply(u({ track: "minor", current: "1.2", latest: "1.3" }))).toBe(false);
    expect(riskyApply(u({ kind: "database", track: "patch", current: "17.1", latest: "17.2" }))).toBeTruthy();
  });
  it("puts what needs a person first", () => {
    const list = sortUpdates([u({ name: "a" }), u({ name: "b", status: "failed" }), u({ name: "c", status: "staged" })]);
    expect(list.map((x) => x.name)).toEqual(["b", "c", "a"]);
    expect(summarize(list)).toEqual({ attention: 1, ready: 1, rolling: 0 });
  });
});
