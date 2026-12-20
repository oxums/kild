import { describe, expect, it } from "vitest";
import { currentOverrides, formatUsd, gaugeOf, limitText, overridesOf, parseTokens, parseUsd, priceOf, resetText, toneOf, type AIPrice, type PriceDraft } from "./spend";

const amount = (tokens: number, costMicros: number, unpricedTokens = 0) => ({ tokens, costMicros, unpricedTokens });
const usd = (n: number) => Math.round(n * 1e6);

describe("formatUsd", () => {
  it("formats micro-dollars", () => {
    expect(formatUsd(0)).toBe("$0");
    expect(formatUsd(4_020_000)).toBe("$4.02");
    expect(formatUsd(3_100)).toBe("$0.0031");
    expect(formatUsd(1)).toBe("$0.000001");
    expect(formatUsd(10_000)).toBe("$0.01");
    expect(formatUsd(999_994_999)).toBe("$999.99");
    expect(formatUsd(usd(1_234))).toBe("$1.2K");
    expect(formatUsd(usd(123_456))).toBe("$123K");
    expect(formatUsd(usd(3_400_000))).toBe("$3.4M");
  });
});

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
  it("reads tokens", () => {
    expect(parseTokens("")).toBe(0);
    expect(parseTokens("2M")).toBe(2_000_000);
    expect(parseTokens("500k")).toBe(500_000);
    expect(parseTokens("lots")).toBeUndefined();
  });
});

describe("toneOf", () => {
  it("warns from notifyPercent and turns danger at the limit", () => {
    expect(toneOf(0.5, 80)).toBe("accent");
    expect(toneOf(0.8, 80)).toBe("warning");
    expect(toneOf(1, 80)).toBe("danger");
    expect(toneOf(0.99, 0)).toBe("accent");
  });
});

describe("gaugeOf", () => {
  it("tokens only", () => {
    const g = gaugeOf({ used: amount(1_500_000, 0, 1_500_000), limit: { tokens: 2_000_000, usdMicros: 0 } }, 80);
    expect(g).toMatchObject({ usd: false, hasLimit: true, tone: "accent", used: "1.5M tokens", of: "of 2M tokens" });
    expect(g.frac).toBeCloseTo(0.75);
  });
  it("dollars only", () => {
    const g = gaugeOf({ used: amount(10, usd(4.5)), limit: { tokens: 0, usdMicros: usd(5) } }, 80);
    expect(g).toMatchObject({ usd: true, tone: "warning", used: "$4.50", of: "of $5.00" });
  });
  it("both: the larger share wins", () => {
    const tokensFirst = gaugeOf({ used: amount(900, usd(1)), limit: { tokens: 1_000, usdMicros: usd(10) } }, 80);
    expect(tokensFirst).toMatchObject({ usd: false, tone: "warning", of: "of 1k tokens" });
    const dollarsFirst = gaugeOf({ used: amount(100, usd(10)), limit: { tokens: 1_000, usdMicros: usd(10) } }, 80);
    expect(dollarsFirst).toMatchObject({ usd: true, tone: "danger", bar: 1 });
  });
  it("over the limit keeps the share but caps the bar", () => {
    const g = gaugeOf({ used: amount(0, usd(6)), limit: { tokens: 0, usdMicros: usd(5) } }, 80);
    expect(g.frac).toBeCloseTo(1.2);
    expect(g.bar).toBe(1);
  });
  it("unpriced: a dollar limit doesn't count, tokens show", () => {
    const g = gaugeOf({ used: amount(5_000, 0, 5_000), limit: { tokens: 0, usdMicros: usd(5) } }, 80, false);
    expect(g).toMatchObject({ usd: false, hasLimit: false, frac: 0, of: "no limit", used: "5k tokens" });
  });
  it("no limit: dollars once something is priced, tokens when nothing is", () => {
    expect(gaugeOf({ used: amount(0, 0), limit: { tokens: 0, usdMicros: 0 } }, 80)).toMatchObject({ usd: true, used: "$0", of: "no limit", tone: "accent" });
    expect(gaugeOf({ used: amount(2_000, 0, 2_000), limit: { tokens: 0, usdMicros: 0 } }, 80).usd).toBe(false);
    expect(gaugeOf({ used: amount(2_000, 3_100, 1_000), limit: { tokens: 0, usdMicros: 0 } }, 80).used).toBe("$0.0031");
  });
});

describe("text", () => {
  it("limitText", () => {
    expect(limitText({ tokens: 0, usdMicros: 0 })).toBe("No limit");
    expect(limitText({ tokens: 2_000_000, usdMicros: usd(5) })).toBe("$5.00 · 2M tokens");
  });
  it("resetText", () => {
    expect(resetText("2027-01-01T00:00:00Z", "en-US")).toBe("Resets Jan 1 (UTC)");
    expect(resetText("nope")).toBe("");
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
  it("priceOf: empty fields take the default", () => {
    expect(priceOf(draft("a", {}, def))).toEqual(def);
    expect(priceOf(draft("a", {}))).toBeUndefined();
    expect(priceOf(draft("a", { input: "2" }, def))).toEqual({ ...def, input: usd(2) });
    expect(priceOf(draft("a", { input: "1" }))).toEqual({ input: usd(1), output: 0, cacheWrite: 0, cacheRead: 0 });
    expect(priceOf(draft("a", { input: "x" }, def))).toBeUndefined();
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
  it("currentOverrides", () => {
    expect(currentOverrides([{ model: "a", price: def, source: "override" }, { model: "b", price: def, default: def, source: "models.dev" }, { model: "c", source: "none" }])).toEqual({ a: def });
  });
});
