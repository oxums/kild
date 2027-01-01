import { describe, expect, it } from "vitest";
import { deletedWhat } from "./logic";

describe("AI provider logic", () => {
  it("says whose own keys a delete takes with it", () => {
    expect(deletedWhat(3)).toContain("3 people's own keys");
    expect(deletedWhat(1)).toContain("1 person's own key for it");
    expect(deletedWhat(0)).toBe("Its configuration and stored key are deleted.");
    expect(deletedWhat(undefined)).toContain("Personal keys people stored for it are deleted too.");
  });
});
