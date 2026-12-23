import { describe, expect, it } from "vitest";
import { exactHuman, formatHuman, humanUnit, parseHuman } from "./number-format";

describe("human numbers", () => {
  it("knows which units to abbreviate", () => {
    expect(humanUnit("tokens")).toBe("tokens");
    expect(humanUnit("B")).toBe("B");
    expect(humanUnit("bytes")).toBe("B");
    expect(humanUnit("ms")).toBeUndefined();
    expect(humanUnit(undefined)).toBeUndefined();
  });

  it("formats tokens as k / M / B", () => {
    expect(formatHuman(0, "tokens")).toBe("0");
    expect(formatHuman(999, "tokens")).toBe("999");
    expect(formatHuman(16_000, "tokens")).toBe("16k");
    expect(formatHuman(16_384, "tokens")).toBe("16.4k");
    expect(formatHuman(1_500_000, "tokens")).toBe("1.5M");
    expect(formatHuman(250_000_000, "tokens")).toBe("250M");
    expect(formatHuman(2_000_000_000, "tokens")).toBe("2B");
  });

  it("formats bytes in binary steps", () => {
    expect(formatHuman(512, "B")).toBe("512 B");
    expect(formatHuman(49_152, "B")).toBe("48 KB");
    expect(formatHuman(1.5 * 1024 * 1024, "B")).toBe("1.5 MB");
    expect(formatHuman(50 * 1024 ** 3, "B")).toBe("50 GB");
    expect(formatHuman(1024 ** 5, "B")).toBe("1 PB");
  });

  it("parses typed suffixes back", () => {
    expect(parseHuman("16k", "tokens")).toBe(16_000);
    expect(parseHuman("1.5M", "tokens")).toBe(1_500_000);
    expect(parseHuman("1,000,000", "tokens")).toBe(1_000_000);
    expect(parseHuman("100k tokens", "tokens")).toBe(100_000);
    expect(parseHuman("48kb", "B")).toBe(49_152);
    expect(parseHuman("2 MB", "B")).toBe(2 * 1024 * 1024);
    expect(parseHuman("512", "B")).toBe(512);
    expect(parseHuman("1.5 TB", "B")).toBe(1.5 * 1024 ** 4);
  });

  it("refuses what isn't a number", () => {
    expect(parseHuman("", "tokens")).toBeUndefined();
    expect(parseHuman("lots", "tokens")).toBeUndefined();
    expect(parseHuman("5 parsecs", "B")).toBeUndefined();
  });

  it("round-trips its own output", () => {
    for (const n of [999, 16_000, 1_500_000]) expect(parseHuman(formatHuman(n, "tokens"), "tokens")).toBe(n);
    for (const n of [512, 49_152, 1024 * 1024]) expect(parseHuman(formatHuman(n, "B"), "B")).toBe(n);
  });

  it("spells the exact value out", () => {
    expect(exactHuman(49_152, "B")).toBe("49,152 bytes");
    expect(exactHuman(16_000, "tokens")).toBe("16,000 tokens");
  });
});
