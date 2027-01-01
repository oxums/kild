import { describe, expect, it } from "vitest";
import { settingDefs } from "./defs.gen";
import { getSetting, putResolved, subscribeSetting } from "./store";

describe("settings store", () => {
  it("notifies only subscribers of the changed key", () => {
    let a = 0;
    let b = 0;
    const offA = subscribeSetting("ui.motion.speed", () => a++);
    const offB = subscribeSetting("ui.canvas.wire.width", () => b++);
    putResolved({ key: "ui.motion.speed", value: 2, source: "override", ref: { scope: "user" } });
    expect(getSetting("ui.motion.speed")).toBe(2);
    expect([a, b]).toEqual([1, 0]);
    offA();
    offB();
  });

  it("every generated def is a client setting, ui.* or of the Instances page, with a valid default", () => {
    for (const d of settingDefs) {
      expect(d.key).toMatch(/^(ui|peers)\./);
      expect(d.client).toBe(true);
      if (d.kind === "enum") expect(d.options).toContain(d.default);
      if (d.min !== undefined) expect(d.default as number).toBeGreaterThanOrEqual(d.min);
      if (d.max !== undefined) expect(d.default as number).toBeLessThanOrEqual(d.max);
    }
  });
});
