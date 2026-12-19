import { describe, expect, it } from "vitest";
import { tickLabels } from "./PanelChart";

describe("tickLabels", () => {
  const fmt = (unit: string) => (v: number) => `${v} ${unit}`;
  it("drops a long shared unit", () => expect(tickLabels([0, 0.5], fmt("requests/s"))).toEqual(["0", "0.5"]));
  it("keeps short units", () => expect(tickLabels([0, 5], fmt("ms"))).toEqual(["0 ms", "5 ms"]));
  it("keeps mixed units", () => expect(tickLabels([1, 2], (v) => (v > 1 ? "2 MiB/s" : "1 KiB/s"))).toEqual(["1 KiB/s", "2 MiB/s"]));
  it("keeps unitless numbers", () => expect(tickLabels([1, 2], String)).toEqual(["1", "2"]));
});
