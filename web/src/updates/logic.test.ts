import { describe, expect, it } from "vitest";
import { riskyApply } from "./logic";
import type { UpdateState } from "./types";

const u = (o: Partial<UpdateState>): UpdateState => ({ environmentId: "e", resourceId: "r", projectId: "p", name: "web", image: "app:1", mode: "notify", status: "up-to-date", skipped: [], history: [], ...o });

describe("updates logic", () => {
  it("flags major versions and databases", () => {
    expect(riskyApply(u({ track: "major", current: "17", latest: "18" }))).toBeTruthy();
    expect(riskyApply(u({ track: "minor", current: "1.2", latest: "1.3" }))).toBe(false);
    expect(riskyApply(u({ kind: "database", track: "patch", current: "17.1", latest: "17.2" }))).toBeTruthy();
  });
});
