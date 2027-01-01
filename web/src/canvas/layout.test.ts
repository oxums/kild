import { describe, expect, it } from "vitest";
import { layered } from "./layout";

const n = (id: string, refs: string[] = [], y = 0) => ({ id, refs, x: 0, y, h: 100 });

describe("layered", () => {
  it("survives cycles and self references", () => {
    const p = layered([n("a", ["b", "a"]), n("b", ["a"])], 200, 100, 50);
    expect(Object.keys(p).sort()).toEqual(["a", "b"]);
    for (const v of Object.values(p)) expect(Number.isFinite(v.x) && Number.isFinite(v.y)).toBe(true);
  });
});
