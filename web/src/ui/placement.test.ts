import { describe, expect, it } from "vitest";
import { place } from "./placement";

describe("place", () => {
  it("opens down-right of the pointer with the origin at the pointer", () => {
    expect(place(200, 100, { kind: "point", x: 50, y: 60 }, 1000, 800)).toMatchObject({ x: 50, y: 60, originX: 0, originY: 0 });
  });
  it("flips left and up near the bottom-right corner", () => {
    const p = place(200, 100, { kind: "point", x: 950, y: 750 }, 1000, 800);
    expect(p).toMatchObject({ x: 750, y: 650, originX: 200, originY: 100 });
  });
  it("shifts instead of flipping when neither side fits", () => {
    const p = place(200, 700, { kind: "point", x: 20, y: 400 }, 1000, 800);
    expect(p.y).toBe(92);
  });
  it("places submenus to the right and flips to the left", () => {
    const rect = { left: 700, top: 100, right: 900, bottom: 126 };
    const p = place(200, 100, { kind: "rect", rect, side: "right", align: "start", gap: 0, alignOffset: -4 }, 1000, 800);
    expect(p).toMatchObject({ x: 500, y: 96, side: "left", originX: 200 });
  });
  it("aligns dropdowns to the trigger end and flips above", () => {
    const rect = { left: 400, top: 760, right: 480, bottom: 788 };
    const p = place(160, 120, { kind: "rect", rect, side: "bottom", align: "end", gap: 4 }, 1000, 800);
    expect(p).toMatchObject({ x: 320, y: 636, side: "top", originY: 120 });
  });
});
