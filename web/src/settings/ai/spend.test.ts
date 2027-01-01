import { describe, expect, it } from "vitest";
import { overridesOf, parseUsd, type AIPrice, type PriceDraft } from "./spend";

const usd = (n: number) => Math.round(n * 1e6);

describe("parsers", () => {
  it("reads dollars", () => {
    expect(parseUsd("")).toBe(0);
    expect(parseUsd("5")).toBe(5_000_000);
    expect(parseUsd("$12.50")).toBe(12_500_000);
    expect(parseUsd("1,000")).toBe(1_000_000_000);
    expect(parseUsd(".5")).toBe(500_000);
    expect(parseUsd("five")).toBeUndefined();
    expect(parseUsd("-1")).toBeUndefined();
  });
});

describe("prices", () => {
  const def: AIPrice = { input: usd(3), output: usd(15), cacheWrite: usd(3.75), cacheRead: usd(0.3) };
  const draft = (model: string, fields: Partial<PriceDraft["fields"]>, d?: AIPrice): PriceDraft => ({
    model,
    default: d,
    source: d ? "models.dev" : "none",
    fields: { input: "", output: "", cacheWrite: "", cacheRead: "", ...fields },
  });
  it("overridesOf keeps only rows that differ from their default or have none", () => {
    const o = overridesOf([
      draft("same", { input: "3", output: "15", cacheWrite: "3.75", cacheRead: "0.3" }, def),
      draft("cheaper", { input: "2", output: "15", cacheWrite: "3.75", cacheRead: "0.3" }, def),
      draft("custom", { input: "0.1", output: "0.2" }),
      draft("unpriced", {}),
    ]);
    expect(Object.keys(o).sort()).toEqual(["cheaper", "custom"]);
    expect(o.custom).toEqual({ input: usd(0.1), output: usd(0.2), cacheWrite: 0, cacheRead: 0 });
  });
});
