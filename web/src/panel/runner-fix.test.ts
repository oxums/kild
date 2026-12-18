import { describe, expect, it } from "vitest";
import { runnerFixOf } from "./runner-fix";

describe("runnerFixOf", () => {
  it("reads the runner and its kind from a missing-runtime failure", () => {
    const msg =
      'The runner cmp_01ma0 refused the function: deno was not found (looked for "deno" on PATH). Install it (…): curl -fsSL https://deno.land/install.sh | sh -s -- -y (other systems: https://docs.deno.com/). Then restart this runner, or set its binary path in Settings → Components → f/deno';
    expect(runnerFixOf(msg)).toEqual({ instance: "cmp_01ma0", kind: "f/deno" });
  });
  it("ignores other failures", () => {
    expect(runnerFixOf("The runner cmp_1 is not reachable (eof). Check it in Settings → Components, then redeploy")).toBeNull();
    expect(runnerFixOf(undefined)).toBeNull();
  });
});
