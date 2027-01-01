import { describe, expect, it } from "vitest";
import type { InsightSuggestion } from "./api";
import { changeText } from "./logic";

const MiB = 1 << 20;
const sg = (p: Partial<InsightSuggestion>): InsightSuggestion =>
  ({
    id: "env~res~memory",
    environmentId: "env",
    resourceId: "res",
    name: "api",
    kind: "service",
    dimension: "memory",
    direction: "lower",
    current: 1024 * MiB,
    suggested: 512 * MiB,
    config: "memoryLimit",
    confidence: "high",
    summary: "api: memory limit 1 GiB to 512 MiB, peak 310 MiB in 7 days",
    why: ["Peak 310 MiB."],
    evidence: { peak: 310 * MiB, percentile: 300 * MiB, pctOf: 99, coverage: 1, days: 7 },
    ...p,
  }) as InsightSuggestion;

describe("right-sizing text", () => {
  it("reads a change, with new when there was no limit", () => {
    expect(changeText(sg({}))).toEqual({ from: "1.0gb", to: "512mb" });
    expect(changeText(sg({ direction: "new", current: 0 }))).toEqual({ from: "none", to: "512mb", tag: "new" });
    expect(changeText(sg({ dimension: "replicas", current: 3, suggested: 2 }))).toEqual({ from: "3", to: "2" });
  });
});
