import { describe, expect, it } from "vitest";
import { atTimeoutWords, CPU, cpuLabel, MEMORY, memLabel, sizeItems, timeoutSeconds } from "./create-logic";

const no = () => undefined;

describe("sizes in New sandbox", () => {
  it("shows the default's real value once, in its place, and sends nothing for it", () => {
    const items = sizeItems(CPU, 1, "default", cpuLabel, no);
    expect(items.map((i) => i.label)).toEqual(["0.5 vCPU", "1 vCPU", "2 vCPU", "4 vCPU"]);
    expect(items[1]).toMatchObject({ value: "0", badge: "default" });
  });
  it("puts a default no preset has among them, and says Default while it is not known", () => {
    expect(sizeItems(MEMORY, 3 * 2 ** 30, "default", memLabel, no).map((i) => i.label)).toEqual(["512 MiB", "1 GiB", "2 GiB", "3 GiB", "4 GiB", "8 GiB"]);
    expect(sizeItems(CPU, undefined, "default", cpuLabel, no)[0]).toEqual({ value: "0", label: "Default", badge: undefined });
  });
  it("keeps what a snapshot cannot take, with the reason", () => {
    const items = sizeItems(MEMORY, 2 ** 30, "snapshot's", memLabel, (m) => (m < 2 ** 30 ? "below snapshot" : undefined));
    expect(items[0]).toMatchObject({ disabled: true, hint: "below snapshot" });
    expect(items[2]).toMatchObject({ disabled: false });
  });
});

it("reads the minutes typed", () => {
  expect(timeoutSeconds("60")).toBe(3600);
  expect(timeoutSeconds(" 0.5 ")).toBe(30);
  expect(timeoutSeconds("1,5")).toBe(90);
  for (const bad of ["", "0", "-5", "1h", "Infinity"]) expect(timeoutSeconds(bad)).toBeUndefined();
});

it("says what the timeout does", () => {
  expect([atTimeoutWords("default"), atTimeoutWords("default", "delete"), atTimeoutWords("delete"), atTimeoutWords("snapshot")]).toEqual(["paused", "deleted", "deleted", "saved and deleted"]);
});
