import { describe, expect, test } from "vitest";
import { cannotApply, capPct, hitTone, mirrorHitRate, prunePct, shortDigest, sortUsage } from "./logic";
import type { UpdateState } from "./types";

describe("cache logic", () => {
  test("prune percent goes by bytes, by images without sizes, and holds 99 until done", () => {
    expect(prunePct({ done: 1, total: 4, doneBytes: 300, totalBytes: 1000 })).toBe(30);
    expect(prunePct({ done: 1, total: 4, doneBytes: 0, totalBytes: 0 })).toBe(25);
    expect(prunePct({ done: 4, total: 4, doneBytes: 1000, totalBytes: 1000 })).toBe(99);
    expect(prunePct({ done: 0, total: 0, doneBytes: 0, totalBytes: 0 })).toBe(0);
  });
  test("hit tone thresholds", () => {
    expect(hitTone(0.9, 3, 60)).toBe("good");
    expect(hitTone(0.3, 3, 60)).toBe("fair");
    expect(hitTone(0.1, 3, 60)).toBe("poor");
    expect(hitTone(0.9, 0, 60)).toBe("none");
  });
  test("mirror hit rate counts revalidations and stale serves as hits", () => {
    expect(mirrorHitRate({ hits: 2, revalidations: 1, stale: 1, misses: 4, errors: 0, bytesServed: 0, bytesFetched: 0 })).toBe(0.5);
    expect(mirrorHitRate({ hits: 0, revalidations: 0, stale: 0, misses: 0, errors: 0, bytesServed: 0, bytesFetched: 0 })).toBe(0);
  });
  test("short digest", () => expect(shortDigest("sha256:0123456789abcdef")).toBe("0123456789ab"));
  test("apply reasons", () => {
    const u = { status: "available", current: "sha256:a", latest: "sha256:b" } as UpdateState;
    expect(cannotApply(u)).toBe(false);
    expect(cannotApply({ ...u, latest: "sha256:a" })).toMatch(/newest/);
    expect(cannotApply({ ...u, status: "soaking" })).toMatch(/rolling out/);
    expect(cannotApply({ ...u, latest: undefined })).toMatch(/check/);
  });
  test("sorts largest first and caps", () => {
    const s = sortUsage([
      { id: "a", name: "a", bytes: 1, entries: 0, hitRate: 0, builds: 0, maxBytes: 0, services: null },
      { id: "b", name: "b", bytes: 5, entries: 0, hitRate: 0, builds: 0, maxBytes: 4, services: [] },
    ]);
    expect(s.map((p) => p.id)).toEqual(["b", "a"]);
    expect(capPct(s[0]!)).toBe(100);
    expect(capPct(s[1]!)).toBe(0);
  });
});
