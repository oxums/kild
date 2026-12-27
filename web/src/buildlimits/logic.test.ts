import { describe, expect, it } from "vitest";
import { amount, elsewhere, nextMemory, outOfMemory, parseAmount, raisedSince, stopOf, stops } from "./logic";

const GB = 1024 ** 3;

describe("stops", () => {
  it("goes up to the machine, then to no limit", () => {
    expect(stops("cpu", 8)).toEqual([0.25, 0.5, 1, 2, 3, 4, 6, 8, 0]);
    expect(stops("memory", 8 * GB).map((v) => v / GB)).toEqual([0.5, 1, 1.5, 2, 3, 4, 6, 8, 0]);
  });
  it("has no twin just below what a 16 GB machine really has", () => {
    const list = stops("memory", 15.61 * GB);
    expect(list.at(-2)).toBe(15.61 * GB);
    expect(list.at(-3)).toBe(12 * GB);
  });
  it("works for a tiny machine and an unknown one", () => {
    expect(stops("memory", 0.4 * GB)).toEqual([0.5 * GB, 0]);
    expect(stops("cpu", undefined).at(-2)).toBe(32);
  });
});

it("puts any value on the nearest stop, and none at the end", () => {
  const list = stops("memory", 16 * GB);
  expect(list[stopOf(list, 4 * GB)]).toBe(4 * GB);
  expect(list[stopOf(list, 4.2 * GB)]).toBe(4 * GB);
  expect(list[stopOf(list, 64 * GB)]).toBe(16 * GB);
  expect(stopOf(list, 0)).toBe(list.length - 1);
});

it("reads what people type", () => {
  expect(parseAmount("memory", "4")).toBe(4 * GB);
  expect(parseAmount("memory", "4 GB")).toBe(4 * GB);
  expect(parseAmount("memory", "100 MB")).toBe(0.5 * GB); // BuildKit's least
  expect(parseAmount("memory", "1,5 GB")).toBe(1.5 * GB);
  expect(parseAmount("memory", "none")).toBe(0);
  expect(parseAmount("memory", "No limit")).toBe(0);
  expect(parseAmount("memory", "lots")).toBeUndefined();
  expect(parseAmount("cpu", "1,5")).toBe(1.5);
  expect(parseAmount("cpu", "2 vCPUs")).toBe(2);
  expect(parseAmount("cpu", "0.01")).toBe(0.25);
  expect(parseAmount("cpu", "")).toBeUndefined();
  expect(amount("cpu", 1)).toBe("1 vCPU");
});

// The texts are core/build's: OutOfMemory (limits.go) and vmSigns.explain (isolation.go).
describe("outOfMemory", () => {
  const project =
    'process "/bin/sh -c npm run build" did not complete successfully: exit code: 137. The build ran out of memory, and the kernel ended one of its processes. It may have 1 GiB (builder.limits.memory, set for the project prj_a). Raise it, for example to 2 GiB with kild config set builder.limits.memory 2147483648 --scope project --id prj_a, or make the build use less, such as with fewer parallel jobs';
  it("finds the setting and where it is set", () => {
    expect(outOfMemory(project)).toEqual({ setting: "builder.limits.memory", had: GB, at: { scope: "project", id: "prj_a" } });
    expect(outOfMemory(project.replace(", set for the project prj_a", ""))).toEqual({ setting: "builder.limits.memory", had: GB, at: undefined });
    expect(outOfMemory("The build's microVM ran out of memory, and its kernel ended a process to free some. It has 4 GiB (builder.microvm.memory). Raise it")).toEqual({ setting: "builder.microvm.memory", had: 4 * GB, at: undefined });
  });
  it("leaves a workload's own alone", () => {
    expect(outOfMemory("it was killed by the kernel for using too much memory (OOMKilled)")).toBeNull();
    expect(outOfMemory(undefined)).toBeNull();
  });
});

it("proposes twice as much, up to the server's bound and the machine", () => {
  expect(nextMemory({ value: 2 * GB, machine: 16 * GB })).toBe(4 * GB);
  expect(nextMemory({ value: 2 * GB, most: 3 * GB, machine: 16 * GB })).toBe(3 * GB);
  expect(nextMemory({ value: 3 * GB, most: 3 * GB, machine: 16 * GB })).toBeNull();
  expect(nextMemory({ value: 16 * GB, machine: 16 * GB })).toBeNull();
  expect(nextMemory({ value: 0 })).toBeNull();
});

it("sees that the limit is another one by now", () => {
  expect(raisedSince({ value: 1.51 * GB }, 1.5 * GB)).toBe(false); // the message rounds
  expect(raisedSince({ value: 2 * GB }, GB)).toBe(true);
  expect(raisedSince({ value: 0 }, GB)).toBe(true);
  expect(raisedSince({ value: GB }, 2 * GB)).toBe(false);
});

it("knows whose machines a builder uses", () => {
  expect(elsewhere("gitlab")).toBe("GitLab CI");
  expect(elsewhere("railpack")).toBeUndefined();
});
