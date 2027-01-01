import { describe, expect, it } from "vitest";
import { goneOf, PAD, typedInto, wanted } from "./logic";

describe("typing", () => {
  it("reads what a phone's keyboard did to the field", () => {
    expect(typedInto(PAD, `${PAD}a`)).toEqual({ back: 0, text: "a" });
    expect(typedInto(PAD, PAD.slice(1))).toEqual({ back: 1, text: "" });
    expect(typedInto(`${PAD}teh`, `${PAD}the `)).toEqual({ back: 2, text: "he " }); // autocorrect
  });
});

describe("the end of a connection", () => {
  const closed = (reason?: string) => goneOf({ why: "closed", code: 4000, reason });
  it("connects again, unless somebody decided it", () => {
    for (const why of [undefined, "", "closed", "restarting", "unknown", "too_slow", "failed"]) expect(closed(why)).toEqual({ kind: "again" });
    expect(closed("taken_over")).toEqual({ kind: "moved", by: undefined });
    expect(closed("taken_over:Ada: the first")).toEqual({ kind: "moved", by: "Ada: the first" });
    for (const why of ["no_access", "terminal_off", "time_up", "bad_channel"]) expect(closed(why).kind).toBe("failed");
    expect(JSON.stringify(goneOf({ why: "too_large", width: 40_000, height: 30_000 }))).toContain("40000 × 30000");
  });
});

// What the machine offers beside its screen is never opened: sound, microphone, USB, folders, a second screen.
it("takes only the picture, the keys and the pointer from a machine's list", () => {
  const list = (n: number, ...pairs: [number, number][]) => {
    const v = new DataView(new ArrayBuffer(4 + 2 * pairs.length));
    v.setUint32(0, n, true);
    pairs.forEach(([type, id], i) => (v.setUint8(4 + 2 * i, type), v.setUint8(5 + 2 * i, id)));
    return v.buffer;
  };
  const read = (b: ArrayBuffer) => [new DataView(b).getUint32(0, true), ...new Uint8Array(b, 4)];
  expect(read(wanted(list(8, [1, 0], [2, 0], [2, 1], [3, 0], [4, 0], [5, 0], [9, 0], [11, 0])))).toEqual([3, 2, 0, 3, 0, 4, 0]);
  expect(read(wanted(list(4_000_000_000, [2, 0], [2, 0])))).toEqual([1, 2, 0]); // a count that lies
});
