import { describe, expect, it } from "vitest";
import { stackSummary } from "./ToolChip";

describe("tool stack summary", () => {
  it("says the time, the count and the failures", () => {
    const t = (isError = false) => ({ id: String(Math.random()), name: "x", isError });
    expect(stackSummary([t(), t(), t(true)], 12_400)).toBe("12s · 3 tool calls · 1 failed");
    expect(stackSummary([t()])).toBe("1 tool call");
  });
});
