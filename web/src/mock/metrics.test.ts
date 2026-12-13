import { describe, expect, it } from "vitest";
import type { Resource } from "@/api/types";
import { newGen, ou, step } from "./metrics";

const web = { id: "res_web", name: "Web app", kind: "service", references: [], volumes: [] } as unknown as Resource;

describe("mock metrics", () => {
  it("OU stays bounded for huge steps", () => {
    let x = 0;
    for (let i = 0; i < 10_000; i++) x = ou(x, 0, 0.25, 0.25, 3600);
    expect(Math.abs(x)).toBeLessThan(5);
  });
  it("samples stay finite and plausible over a week of 10-minute steps", () => {
    const g = newGen(web);
    let t = Date.now() - 7 * 86400_000;
    for (let i = 0; i < 1008; i++, t += 600_000) {
      const s = step(g, web, t, 600, true, false);
      for (const v of [s.cpu, s.mem, s.rx, s.tx]) expect(Number.isFinite(v)).toBe(true);
      expect(s.rx).toBeLessThan(1e10);
      expect(s.mem).toBeGreaterThan(0);
    }
  });
});
