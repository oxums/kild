import { describe, expect, it } from "vitest";
import { settingDefs } from "./defs.gen";
import { getSetting, loadResolved, putResolved, settingSource, subscribeSetting } from "./store";

describe("settings store", () => {
  it("falls back to the generated default before the server answers", () => {
    const def = settingDefs.find((d) => d.key === "ui.feedback.spinner_delay")!;
    expect(def.default).toBe(300);
    expect(getSetting("ui.feedback.spinner_delay")).toBe(300);
    expect(settingSource("ui.feedback.spinner_delay")).toBe("default");
  });

  it("uses resolved values and reports where they came from", () => {
    loadResolved([
      { key: "ui.canvas.grid_gap", value: 32, source: "override", ref: { scope: "user", id: "usr_1" } },
      { key: "ui.canvas.minimap", value: true, source: "override", ref: { scope: "instance" } },
      { key: "ui.canvas.snap", value: true, source: "env", locked: "KILD_UI_CANVAS_SNAP" },
    ]);
    expect(getSetting("ui.canvas.grid_gap")).toBe(32);
    expect(settingSource("ui.canvas.grid_gap")).toBe("you");
    expect(settingSource("ui.canvas.minimap")).toBe("instance");
    expect(settingSource("ui.canvas.snap")).toBe("instance");
  });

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
