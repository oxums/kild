import { describe, expect, it } from "vitest";
import {
  appendSample,
  nextCursor,
  typedName,
  visibleSelection
} from "./logic";
import type { MessagePage, QueueMessage, QueueSample } from "./types";

const msg = (id: string, o: Partial<QueueMessage> = {}): QueueMessage => ({
  id,
  seq: 1,
  state: "ready",
  contentType: "application/json",
  size: 2,
  attempts: 0,
  maxAttempts: 5,
  visibleAt: "2026-01-01T00:00:00Z",
  createdAt: "2026-01-01T00:00:00Z",
  ...o,
});
const sample = (at: string, ready = 0): QueueSample => ({ at, ready, inflight: 0, dead: 0, delayed: 0, oldestAgeMs: 0, published: 0, acked: 0, failed: 0, sizeBytes: 0 });

describe("paging", () => {
  const p = (ids: string[], next?: number): MessagePage => ({ items: ids.map((id) => msg(id)), next });
  it("stops on the last page and on a cursor that does not advance", () => {
    expect(nextCursor(p(["a"], 5))).toBe(5);
    expect(nextCursor(p(["a"]))).toBeUndefined();
    expect(nextCursor(p([], 9))).toBeUndefined();
    expect(nextCursor(p(["b"], 5), p(["a"], 5))).toBeUndefined();
    expect(nextCursor(p(["b"], 8), p(["a"], 5))).toBe(8);
  });
  it("acts only on selected messages still shown", () => {
    expect(visibleSelection(new Set(["a", "gone"]), [msg("a"), msg("b")])).toEqual(["a"]);
  });
});

describe("purge and rotate confirmation", () => {
  it("needs the exact name", () => {
    expect(typedName("orders", "orders")).toBe(true);
    expect(typedName("  orders ", "orders")).toBe(true);
    expect(typedName("Orders", "orders")).toBe(false);
    expect(typedName("order", "orders")).toBe(false);
    expect(typedName("", "")).toBe(false);
  });
});

describe("metrics", () => {
  it("appends in order, drops repeats and caps the history", () => {
    const a = [sample("2026-01-01T00:00:00Z"), sample("2026-01-01T00:00:15Z")];
    expect(appendSample(a, sample("2026-01-01T00:00:15Z", 9), 10)).toBe(a);
    expect(appendSample(a, sample("2026-01-01T00:00:30Z"), 2).map((s) => s.at)).toEqual(["2026-01-01T00:00:15Z", "2026-01-01T00:00:30Z"]);
    expect(appendSample(undefined, sample("2026-01-01T00:00:00Z"), 3)).toHaveLength(1);
  });
});
