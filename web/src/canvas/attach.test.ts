import { describe, expect, it } from "vitest";

describe("volume sizes", () => {
  it("parses the setting, offers only growth and keeps the current pick", async () => {
    const { sizeChoices } = await import("./volume-sizes");
    const G = 2 ** 30;
    expect(sizeChoices("1, 5,10 x", 0)).toEqual([G, 5 * G, 10 * G]);
    expect(sizeChoices("1, 5, 10", 5 * G)).toEqual([10 * G]);
    expect(sizeChoices("1, 5", 0, 3 * G)).toEqual([G, 3 * G, 5 * G]);
  });
});
