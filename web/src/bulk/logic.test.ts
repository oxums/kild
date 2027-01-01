import { describe, expect, it } from "vitest";
import { confirmPhrase, isDangerous } from "./logic";

describe("bulk confirmation", () => {
  it("asks for a typed phrase only for stop and delete", () => {
    expect(["redeploy", "restart", "stop", "delete"].map((a) => isDangerous(a as never))).toEqual([false, false, true, true]);
    expect(confirmPhrase("stop", 3)).toBe("stop 3");
  });
});
