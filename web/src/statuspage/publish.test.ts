import { describe, expect, it } from "vitest";
import { copyAge } from "./Publish";

describe("the static copy's age", () => {
  const now = Date.parse("2026-12-20T12:00:00Z");
  const state = (lastSuccess?: string) => ({ lastSuccess, failures: 0, files: 5, bytes: 1, running: false });
  it("says when it was published and whether it is old", () => {
    expect(copyAge({ state: state(), staleAfterSeconds: 3600 }, now)).toEqual({ text: "Not published yet", old: false });
    expect(copyAge({ state: state("2026-12-20T11:50:00Z"), staleAfterSeconds: 3600 }, now)).toEqual({ text: "Published 10m ago", old: false });
    expect(copyAge({ state: state("2026-12-20T10:00:00Z"), staleAfterSeconds: 3600 }, now).old).toBe(true);
  });
});
