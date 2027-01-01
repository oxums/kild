import { describe, expect, it } from "vitest";
import type { Resource } from "@/api/types";
import { newGen, step } from "./metrics";

const web = { id: "res_web", name: "Web app", kind: "service", references: [], volumes: [] } as unknown as Resource;

describe("mock metrics", () => {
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
