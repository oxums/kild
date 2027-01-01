import { describe, expect, it, vi } from "vitest";
import { between, boxAt, LABEL, MAX_W, MIN_W, overlap, picture, pictureHeight, TILE } from "./mesh-logic";

vi.mock("@/app/router", () => ({ router: { navigate: vi.fn() } }));

describe("the picture", () => {
  // 2 to 8 is what ui.nodes.mesh.picture_max allows.
  it.each([2, 3, 4, 5, 6, 7, 8])("of %i machines covers nothing, at every width", (n) => {
    const p = picture(n);
    expect(p.at).toHaveLength(n);
    expect(p.h).toBe(pictureHeight(n));
    const pairs = p.at.flatMap((_, a) => p.at.slice(a + 1).map((_s, i) => [a, a + 1 + i] as const));
    for (let w = MIN_W; w <= MAX_W; w += 20) {
      const tiles = p.at.map((s) => boxAt(s, w, TILE));
      const labels = pairs.map(([a, b]) => boxAt(between(p.at[a]!, p.at[b]!, p.label(a, b)), w, LABEL));
      const all = [...tiles, ...labels];
      expect(all.flatMap((x, i) => all.slice(i + 1).filter((y) => overlap(x, y)))).toEqual([]);
      for (const [x, y] of tiles) {
        expect(x - TILE.w / 2).toBeGreaterThanOrEqual(0);
        expect(x + TILE.w / 2).toBeLessThanOrEqual(w);
        expect(y - TILE.h / 2).toBeGreaterThanOrEqual(0);
        expect(y + TILE.h / 2).toBeLessThanOrEqual(p.h);
      }
      // A line behind a third machine would look like a line to it.
      for (const [a, b] of pairs)
        for (let q = 0; q <= 1; q += 0.01) expect(tiles.some((t, i) => i !== a && i !== b && overlap(boxAt(between(p.at[a]!, p.at[b]!, q), w), t))).toBe(false);
    }
  });
});
