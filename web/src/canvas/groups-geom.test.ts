import { describe, expect, it } from "vitest";
import { carried, evenBoxes } from "./groups-geom";

const g = (id: string, x: number, y: number, w: number, h: number) => ({ id, x, y, w, h });
const card = (id: string, x: number, y: number) => ({ id, rect: { x, y, w: 200, h: 100 } });

describe("evenBoxes", () => {
  const even = (groups: ReturnType<typeof g>[], cards: ReturnType<typeof card>[], reach = 100) =>
    evenBoxes(groups, cards, 20, 28, reach).map(({ x, y, w, h, contents }) => [x, y, w, h, contents.count]);
  it("reaches around a card however far that sticks out, so a drop at the edge never hangs out", () =>
    expect(even([g("a", -20, -48, 240, 168)], [card("1", 0, 0), card("2", 110, 60)])).toEqual([[-20, -48, 350, 228, 2]]));
  it("keeps who belongs to whom, and finds nothing to do the second time", () => {
    const groups = [g("o", -80, -140, 420, 350), g("i", -32, -72, 280, 260), g("e", 600, 0, 200, 150)];
    const cards = [card("1", 0, 0), card("2", 900, 40)];
    const once = evenBoxes(groups, cards, 20, 28, 100);
    for (const [k, b] of once.entries()) expect(carried(b, cards, once)).toEqual(carried(groups[k]!, cards, groups));
    expect(evenBoxes(once, cards, 20, 28, 100)).toEqual(once);
  });
});
