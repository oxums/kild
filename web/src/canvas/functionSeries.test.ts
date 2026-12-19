import { describe, expect, it } from "vitest";
import { MetricWindow } from "@/live/stores";
import { cardSeries, functionSeries, functionStatsSeries } from "./functionSeries";

describe("function card series", () => {
  it("draws requests and invocations for functions, RAM and CPU only with stats", () => {
    expect(cardSeries("service", true)).toBeUndefined();
    expect(cardSeries("function", false)).toBe(functionSeries);
    expect(functionSeries.map((s) => [s.key, s.color])).toEqual([
      ["req", "ui.color.requests"],
      ["inv", "ui.color.invocations"],
    ]);
    expect(cardSeries("function", true)).toBe(functionStatsSeries);
    expect(functionStatsSeries.map((s) => s.key)).toEqual(["req", "inv", "mem", "cpu"]);
  });

  it("keeps request and invocation columns and remembers that memory was reported", () => {
    const w = new MetricWindow(3);
    w.push(1, 0, 0, 0, 0, 2, 5);
    expect(w.stats).toBe(false);
    w.push(2, 0, 0, 1024, 0.1, 3, 4);
    w.push(3, 0, 0, 0, 0, 1, 1);
    expect(w.stats).toBe(true);
    const i = w.latest();
    expect([w.req[i], w.inv[i]]).toEqual([1, 1]);
  });
});
