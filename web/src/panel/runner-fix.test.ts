import { describe, expect, it } from "vitest";
import { runnerFixOf } from "./runner-fix";

describe("runnerFixOf", () => {
  it("reads the runner and its kind from a missing-runtime failure", () => {
    const msg =
      'The runner cmp_01ma0 refused the function: deno was not found (looked for "deno" on PATH). Install it (…): curl -fsSL https://deno.land/install.sh | sh -s -- -y (other systems: https://docs.deno.com/). Then restart this runner, or set its binary path in Settings → Components → f/deno';
    expect(runnerFixOf(msg)).toEqual({ instance: "cmp_01ma0", kind: "f/deno" });
  });
  it("reads f/wasm's, which says what its program is, also while the runner is down", () => {
    const why =
      "f-wasm, the program that runs WebAssembly functions, was not found (looked next to kild, on PATH and in /var/lib/kild/helpers/f-wasm). Download it for this system from https://example.com and put it next to kild. If it is somewhere else, set its path in Settings → Components → f/wasm (binary)";
    expect(runnerFixOf(`The runner cmp_9 refused the function: ${why}`)).toEqual({ instance: "cmp_9", kind: "f/wasm" });
    expect(runnerFixOf(`The runner cmp_9 refused the function: the function runner does not run: ${why}`)).toEqual({ instance: "cmp_9", kind: "f/wasm" });
    // A wrong path in its settings: installing puts it elsewhere, so there is no button.
    expect(runnerFixOf("The runner cmp_9 refused the function: the runner binary /opt/f-wasm was not found (no such file): correct the path in Settings → Components → f/wasm (binary), or set it back to f-wasm")).toBeNull();
  });
  it("ignores other failures", () => {
    expect(runnerFixOf("The runner cmp_1 is not reachable (eof). Check it in Settings → Components, then redeploy")).toBeNull();
    expect(runnerFixOf(undefined)).toBeNull();
  });
});
