import { describe, expect, it } from "vitest";
import { RingBuffer } from "./ring";

describe("RingBuffer", () => {
  it("keeps the newest items in order across wraparound", () => {
    const r = new RingBuffer<number>(3);
    for (let i = 1; i <= 5; i++) r.push(i);
    expect(r.size).toBe(3);
    expect(r.toArray()).toEqual([3, 4, 5]);
    expect(r.at(0)).toBe(3);
    expect(r.at(-1)).toBe(5);
    expect(r.last()).toBe(5);
    expect(r.at(3)).toBeUndefined();
  });

  it("pushMany keeps only what fits", () => {
    const r = new RingBuffer<number>(4);
    r.push(0);
    r.pushMany([1, 2, 3, 4, 5, 6]);
    expect(r.toArray()).toEqual([3, 4, 5, 6]);
  });

  it("bumps version on every change", () => {
    const r = new RingBuffer<string>(2);
    const v0 = r.version;
    r.push("a");
    r.pushMany(["b"]);
    r.clear();
    expect(r.version).toBe(v0 + 3);
    expect(r.size).toBe(0);
    expect(r.toArray()).toEqual([]);
  });

  it("resizes keeping the newest", () => {
    const r = new RingBuffer<number>(5);
    r.pushMany([1, 2, 3, 4, 5, 6, 7]);
    r.resize(2);
    expect(r.toArray()).toEqual([6, 7]);
    r.resize(4);
    r.push(8);
    expect(r.toArray()).toEqual([6, 7, 8]);
    expect(r.capacity).toBe(4);
  });
});
