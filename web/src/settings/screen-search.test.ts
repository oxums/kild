import { describe, expect, it } from "vitest";
import { searchSetting, splitQuery } from "./screen-search";

const doc = { key: "ui.motion.speed", title: "Animation speed", description: "Multiplies every animation's speed.", group: "Motion" };

describe("searchSetting", () => {
  it("matches words anywhere and returns positions", () => {
    expect(searchSetting(doc, "speed")?.title).toEqual([10, 11, 12, 13, 14]);
    expect(searchSetting(doc, "motion")).not.toBeNull();
    expect(searchSetting(doc, "multiplies")?.description.length).toBe(10);
    expect(searchSetting(doc, "anim spd")).not.toBeNull();
  });
  it("needs every word", () => {
    expect(searchSetting(doc, "speed toast")).toBeNull();
  });
  it("ranks title starts above description hits", () => {
    expect(searchSetting(doc, "anim")!.score).toBeGreaterThan(searchSetting(doc, "every")!.score);
  });

  it("finds a setting by its key, whole, partial or by prefix", () => {
    const d = { key: "deploy.start.progress_interval", title: "Progress interval", description: "How often a slow start reports.", group: "Deploy" };
    expect(searchSetting(d, "deploy.start.progress_interval")?.exact).toBe(true);
    expect(searchSetting(d, "progress_interval")?.key.length).toBe(17);
    expect(searchSetting(d, "progress_interval")?.exact).toBeUndefined();
    expect(searchSetting(d, "deploy.start.")).not.toBeNull();
    expect(searchSetting(d, "router.maintenance.")).toBeNull();
  });
  it("ranks an exact key above any title hit", () => {
    const other = { key: "ui.motion.speed_limit", title: "Speed", description: "", group: "Motion" };
    expect(searchSetting(doc, "ui.motion.speed")!.score).toBeGreaterThan(searchSetting(other, "speed")!.score);
    expect(searchSetting(other, "ui.motion.speed")?.exact).toBeUndefined();
  });
  it("accepts pasted keys with @id:, quotes, backticks and punctuation", () => {
    expect(splitQuery("@id:ui.motion.speed")).toEqual(["ui.motion.speed"]);
    expect(splitQuery("`router.maintenance.max_bypass`.")).toEqual(["router.maintenance.max_bypass"]);
    expect(splitQuery("“ui.motion.speed”")).toEqual(["ui.motion.speed"]);
    expect(searchSetting(doc, "(ui.motion.speed)")?.exact).toBe(true);
  });
});
