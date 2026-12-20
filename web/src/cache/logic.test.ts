import { describe, expect, test } from "vitest";
import { cannotApply, capPct, defaultShell, hitTone, mirrorHitRate, prunePct, quotaRecent, renderSetup, shellLine, shortDigest, sortUsage, toolHits } from "./logic";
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

  test("tool cache variables are quoted for each shell like kild cache env", () => {
    expect(shellLine("sh", "A", "it's")).toBe("export A='it'\\''s'");
    expect(shellLine("powershell", "A", "it's")).toBe("$env:A = 'it''s'");
    expect(shellLine("fish", "A", "it's")).toBe("set -gx A 'it\\'s'");
    expect(shellLine("cmd", "A", "x")).toBe('set "A=x"');
    expect(defaultShell("Win32")).toBe("powershell");
    expect(defaultShell("MacIntel")).toBe("sh");
  });
  test("a setup renders its variables sorted, then its files under their paths", () => {
    const tok = { read: ["user-1", "shared"], write: "user-1", expiresAt: "2026-12-21T10:00:00Z" };
    const turbo = renderSetup({ tool: "turbo", name: "Turborepo", url: "u", vars: { TURBO_TOKEN: "t", TURBO_API: "u" } }, tok, "sh", "p1");
    expect(turbo.split("\n").slice(1, 3)).toEqual(["export TURBO_API='u'", "export TURBO_TOKEN='t'"]);
    expect(turbo).toMatch(/^# Turborepo cache of project p1: reads user-1 then shared, writes user-1, until /);
    const bazel = renderSetup({ tool: "bazel", name: "Bazel", url: "u", files: [{ id: "kild_bazelrc", path: "/etc/bazel.bazelrc", content: "build --remote_cache=u\n" }] }, { ...tok, write: "" }, "cmd", "p1");
    expect(bazel).toContain("writes nothing");
    expect(bazel).toContain("REM goes in /etc/bazel.bazelrc\nbuild --remote_cache=u\n");
  });
  test("tool hits and the quota warning", () => {
    expect(toolHits({ name: "Nx", hits: 0, misses: 0, savesTime: false }).lookups).toBe(0);
    const t = toolHits({ name: "Turborepo", hits: 3, misses: 1, savesTime: true, savedMs: 600_000 });
    expect(t.lookups).toBe(4);
    expect(t.title).toBe("3 of 4 lookups came from the cache, saving about 10 min of task time");
    expect(quotaRecent({ quotaHitAt: 1000 }, 2000, 5000)).toBe(true);
    expect(quotaRecent({ quotaHitAt: 1000 }, 9000, 5000)).toBe(false);
    expect(quotaRecent({}, 9000, 5000)).toBe(false);
  });
});
