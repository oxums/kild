import { describe, expect, it } from "vitest";
import { bytes, rate } from "./format";

describe("bytes", () => {
  it("formats sub-byte chart ticks instead of printing undefined", () => {
    expect(bytes(0.5)).toBe("0.5b");
    expect(rate(0.5)).toBe("0.5b/s");
    expect(bytes(0)).toBe("0b");
    expect(bytes(1)).toBe("1b");
  });
});
