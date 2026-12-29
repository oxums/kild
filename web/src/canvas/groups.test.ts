import { describe, expect, it, vi } from "vitest";
import { queryClient } from "@/app/queryClient";
import { boxesStep, flushGroupMoves, gk, groupsOf, moveGroups } from "./groups";
import type { Group } from "./groups-api";

const move = vi.hoisted(() => vi.fn<(env: string, rects: unknown) => Promise<void>>());
vi.mock("./groups-api", () => ({ groupsApi: { move } }));

const E = "env_t";
const rect = (x: number) => ({ x, y: 0, w: 300, h: 200 });
const put = (...x: number[]) => queryClient.setQueryData<Group[]>(gk(E), x.map((v, i) => ({ id: `g${i}`, title: "", projectId: "p", ...rect(v) }) as Group));

describe("boxesStep", () => {
  it("writes every box as it is drawn, and takes back the stored ones", () => {
    put(0, 500, 900);
    const drawn = [{ id: "g0", ...rect(10) }, { id: "g1", ...rect(520) }, { id: "g2", ...rect(900) }];
    expect(boxesStep(E, { g0: rect(70) }, drawn)).toEqual({ before: { g0: rect(0), g1: rect(500) }, after: { g0: rect(70), g1: rect(520) } });
  });
  it("leaves out a group that is gone", () => {
    put(0);
    expect(boxesStep(E, { gone: rect(5) }, [])).toEqual({ before: {}, after: {} });
  });
});

describe("moveGroups", () => {
  it("still sends a change that was made while the one before was on its way", async () => {
    put(0);
    let answer = () => {};
    move.mockImplementation(() => new Promise<void>((r) => (answer = r)));
    moveGroups(E, { g0: rect(100) });
    flushGroupMoves();
    moveGroups(E, { g0: rect(0) }); // undone before the answer
    answer();
    await Promise.resolve();
    flushGroupMoves();
    expect(move).toHaveBeenLastCalledWith(E, { g0: rect(0) });
    expect(groupsOf(E)[0]!.x).toBe(0);
    answer();
    await Promise.resolve();
  });
});
