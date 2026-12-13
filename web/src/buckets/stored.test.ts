import { beforeEach, describe, expect, it } from "vitest";
import { MetricWindow } from "@/live/stores";
import { record, resetStored, resized, storedWindow } from "./stored";

const sample = (w: MetricWindow, t: number, disk: number) => {
  w.push(t, 1, 2, 0, 0);
  w.diskUsed = disk;
};
const stored = (w: MetricWindow) => Array.from({ length: w.count }, (_, k) => w.mem[w.at(k)]);

describe("stored-bytes ring", () => {
  beforeEach(resetStored);

  it("takes each new sample once, in order", () => {
    const live = new MetricWindow(10);
    const ring = new MetricWindow(3);
    record(ring, live);
    expect(ring.count).toBe(0);
    sample(live, 1000, 5);
    record(ring, live);
    record(ring, live); // same sample again (a backfill notification): ignored
    sample(live, 2000, 7);
    record(ring, live);
    expect(stored(ring)).toEqual([5, 7]);
  });

  it("keeps the newest samples when full or resized", () => {
    const live = new MetricWindow(10);
    const ring = new MetricWindow(2);
    for (let i = 1; i <= 3; i++) {
      sample(live, i * 1000, i);
      record(ring, live);
    }
    expect(stored(ring)).toEqual([2, 3]);
    expect(stored(resized(ring, 1))).toEqual([3]);
    expect(stored(resized(ring, 5))).toEqual([2, 3]);
  });

  it("records from the store's updates once used", () => {
    const live = new MetricWindow(10);
    let notify = () => {};
    const store = { capacity: 4, get: () => live, subscribe: (_id: string, f: () => void) => ((notify = f), () => {}) };
    sample(live, 1000, 10);
    const ring = storedWindow("b1", store);
    expect(stored(ring)).toEqual([10]);
    sample(live, 2000, 12);
    notify();
    expect(stored(storedWindow("b1", store))).toEqual([10, 12]);
    store.capacity = 1;
    expect(stored(storedWindow("b1", store))).toEqual([12]);
  });
});
