import { describe, expect, it } from "vitest";
import { inSafeZone } from "./safe-triangle";

const sub = { left: 200, top: 100, right: 360, bottom: 300 };

describe("inSafeZone", () => {
  const exit = { x: 190, y: 120 };
  it("keeps the submenu while moving diagonally towards it", () => {
    expect(inSafeZone(exit, { x: 195, y: 140 }, sub)).toBe(true);
    expect(inSafeZone(exit, { x: 198, y: 250 }, sub)).toBe(true);
  });
});
