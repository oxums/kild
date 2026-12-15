import { describe, expect, it } from "vitest";
import { newPullSim, pullEvent, stepPull } from "./pull";

// A seeded generator, so a run is the same every time.
const seeded = (s: number) => () => ((s = (s * 16807) % 2147483647) - 1) / 2147483646;

describe("mock image pull", () => {
  it("downloads, extracts and finishes, with bytes only going up", () => {
    const rnd = seeded(987654321);
    const sim = newPullSim("d1", "r1", "gitlab/gitlab-ce:19.6.4-ce.0", false, rnd);
    const phases = new Set<string>();
    let last = 0;
    let sawUnknown = false;
    for (let i = 0; i < 2000 && sim.pull.phase !== "done"; i++) {
      const p = stepPull(sim, 400, rnd);
      phases.add(p.phase);
      expect(p.doneBytes).toBeGreaterThanOrEqual(last);
      expect(p.doneBytes).toBeLessThanOrEqual(p.totalBytes);
      last = p.doneBytes;
      if (p.layersUnknown > 0) {
        sawUnknown = true;
        expect(p.etaMs).toBe(-1);
      }
    }
    expect(sim.pull.phase).toBe("done");
    expect([...phases]).toEqual(expect.arrayContaining(["downloading", "extracting", "done"]));
    // Three download at once: more layers than that start with unknown sizes, like Docker's.
    expect(sawUnknown).toBe(sim.layers.filter((l) => l.status !== "exists").length > 3);
    expect(pullEvent(sim.pull).totalBytes).toBe(BigInt(sim.pull.totalBytes));
  });

  it("fails part way with what to do", () => {
    const rnd = seeded(3);
    const sim = newPullSim("d1", "r1", "redis:7", true, rnd);
    for (let i = 0; i < 2000 && sim.pull.phase !== "failed"; i++) stepPull(sim, 400, rnd);
    expect(sim.pull.phase).toBe("failed");
    expect(sim.pull.reason).toBe("network");
    expect(sim.pull.error).toContain("resolvectl status");
  });
});
