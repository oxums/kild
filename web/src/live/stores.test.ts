import { describe, expect, it } from "vitest";
import { metricsStore } from "./stores";

const sample = (id: string, cpu: number) => ({ resourceId: id, cpu, memoryBytes: 0, memoryLimitBytes: 0, netRxBps: 0, netTxBps: 0, diskUsedBytes: 0, diskLimitBytes: 0 });
const times = (id: string) => {
  const w = metricsStore.get(id);
  return Array.from({ length: w.count }, (_, k) => w.t[w.at(k)]!);
};

describe("metricsStore.fill", () => {
  it("backfills before the first live sample and into gaps, never over live samples", () => {
    const id = "fill-a";
    for (const t of [100_000, 101_000, 102_000, 120_000]) metricsStore.push(t, [sample(id, 1)]);
    const t = [90_000, 95_000, 100_500, 105_000, 110_000, 115_000, 119_500];
    metricsStore.fill(id, { t, netIn: t.map(() => 0), netOut: t.map(() => 0), mem: t.map(() => 0), cpu: t.map(() => 2) }, 2500);
    expect(times(id)).toEqual([90_000, 95_000, 100_000, 101_000, 102_000, 105_000, 110_000, 115_000, 120_000]);
  });

  it("drops a pushed sample older than what it already holds", () => {
    const id = "fill-b";
    metricsStore.push(5_000, [sample(id, 1)]);
    metricsStore.push(4_000, [sample(id, 1)]);
    metricsStore.push(6_000, [sample(id, 1)]);
    expect(times(id)).toEqual([5_000, 6_000]);
  });
});
