import { describe, expect, it } from "vitest";
import { importItems, LOCAL_OFFERED, LOCAL_SAVED, localChips, takeOffer } from "./saved";

const store = (init: Record<string, string> = {}) => {
  const m = new Map(Object.entries(init));
  return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v) };
};

describe("TestImportDedupe", () => {
  it("drops chips already saved, repeats within the batch, and empty or broken entries", () => {
    const local = [
      { title: "Errors", query: "logs{level>=error}" },
      { title: "Errors again", query: "  logs{level>=error}  " },
      { title: "Slow", query: "http rollup histogram(total_duration) | p95" },
      { title: "", query: "logs{service=api}" },
      { title: "blank", query: "   " },
      null,
      { title: "no query" },
    ];
    const saved = [{ query: "http  rollup histogram(total_duration) | p95" }];
    expect(importItems(local, saved)).toEqual([
      { title: "Errors", query: "logs{level>=error}" },
      { title: "logs{service=api}", query: "logs{service=api}" },
    ]);
  });

  it("imports nothing twice: a rerun after the import finds every chip saved", () => {
    const local = [{ title: "A", query: "logs{a}" }];
    const first = importItems(local, []);
    expect(importItems(local, first)).toEqual([]);
  });

  it("offers the browser's chips once, and never when there are none", () => {
    expect(takeOffer(store())).toBe(false);
    const s = store({ [LOCAL_SAVED]: JSON.stringify([{ title: "A", query: "logs{a}" }]) });
    expect(takeOffer(s)).toBe(true);
    expect(s.getItem(LOCAL_OFFERED)).toBeTruthy();
    expect(takeOffer(s)).toBe(false);
    expect(localChips(store({ [LOCAL_SAVED]: "{broken" }))).toEqual([]);
  });
});
