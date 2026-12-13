import { describe, expect, it } from "vitest";
import { searchSetting } from "./screen-search";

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
});
