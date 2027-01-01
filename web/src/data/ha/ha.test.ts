import { describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { MockServer } from "@/mock/server";
import type { Node } from "@/nodes/api";
import {
  answerOf,
  bestOf,
  cannotArrange,
  cannotPromote,
  cannotRevert,
  cannotSwitch,
  lossText,
  type HaMember,
  type HaOp,
  type HaState
} from "./ha-logic";
import { createMockHa } from "./ha-mock";
import { groupDeletion } from "./parts";

const NOW = Date.parse("2026-12-23T12:00:00Z");
const MB = 2 ** 20;

const member = (n: number, p: Partial<HaMember> = {}): HaMember => ({
  id: `m${n}`, name: `main-db-${n}`, node: `n${n}`, nodeName: `rack-${n}`, nodeGone: false, role: "replica", state: "streaming", lagBytes: 0, sync: false, volume: `v${n}`, waits: false, ...p,
});
const lead = (n: number) => member(n, { role: "primary", state: "running", lagBytes: null });
const op = (p: Partial<HaOp> = {}): HaOp => ({
  kind: "convert", title: "Making it highly available", startedAt: new Date(NOW).toISOString(), doneAt: null, undoing: false, error: null,
  steps: [{ name: "backup", title: "Back up", state: "done" }, { name: "check", title: "Check", state: "running" }, { name: "voters", title: "Start voters", state: "pending" }], ...p,
});
const group = (p: Partial<HaState> = {}): HaState => ({
  enabled: true, group: true, offer: null, level: "automatic", health: "ok", headline: "Healthy", detail: "Fails over by itself.", primary: "m1", synchronous: false,
  members: [lead(1), member(2)], voters: [], needed: 2, watchdog: false, failsafe: false, maxLagBytes: MB, failover: null, op: null, last: null, certificates: null,
  revert: { allowed: true, until: "2026-12-30T12:00:00Z", volumes: ["main-db-2"] }, at: new Date(NOW).toISOString(), ...p,
});
const single = (p: Partial<HaState> = {}): HaState =>
  group({ group: false, level: "", health: "", primary: undefined, members: [], revert: null, offer: { level: "automatic", machines: 3, replicas: 1, most: 2, synchronous: false, why: "" }, ...p });
const down = (p: Partial<HaState> = {}) => group({ health: "down", primary: undefined, members: [member(1, { state: "silent", nodeGone: true, lagBytes: null }), member(2, { lagBytes: 12 * MB })], ...p });

describe("what is shown", () => {
  it("says what a promotion loses", () => {
    expect(lossText(member(2, { lagBytes: 12 * MB }))).toContain("main-db-2 lacked 12 MB of the log");
    expect(lossText(member(2, { lagBytes: null }))).toContain("Nobody knows how much");
    expect(lossText(undefined)).toContain("is lost");
  });
});

describe("which action is offered", () => {
  const all = (s: HaState | undefined) => [cannotArrange, cannotSwitch, cannotPromote, cannotRevert].map((f) => f(s) === false);
  it("per state: arrange, switch over, promote, revert", () => {
    expect(all(undefined)).toEqual([false, false, false, false]);
    expect(all(single())).toEqual([true, false, false, false]);
    expect(all(single({ enabled: false }))).toEqual([false, false, false, false]);
    expect(all(group())).toEqual([true, true, false, true]);
    expect(all(group({ op: op() }))).toEqual([false, false, false, false]);
    expect(all(down())).toEqual([false, false, true, false]);
    expect(all(down({ health: "moving" }))).toEqual([false, false, false, false]); // it chooses by itself first
    expect(all(group({ revert: { allowed: false, until: null, volumes: [] } }))[3]).toBe(false);
  });
  it("picks the one commits wait for, then the one that lacks least", () => {
    expect(bestOf(group({ members: [lead(1), member(2, { lagBytes: 9 }), member(3, { lagBytes: 1 })] }))?.id).toBe("m3");
    expect(bestOf(group({ members: [lead(1), member(2, { lagBytes: 9, sync: true }), member(3, { lagBytes: 1 })] }))?.id).toBe("m2");
    expect(bestOf(group({ members: [lead(1), member(2, { nodeGone: true })] }))).toBeUndefined();
  });
});

describe("the answer to a call without the name", () => {
  it("is the consequence, and the name the server knows", () => {
    expect(answerOf(new ApiError(428, "Type the database's name to confirm", 'main-db-2 becomes the primary. It lacked 12.0 MiB. Fix: Send confirm: "Main DB" (CLI: --yes after reading the prompt).', "confirm_mismatch"))).toEqual({ kind: "ready", says: "main-db-2 becomes the primary. It lacked 12.0 MiB.", name: "Main DB" });
  });
  it("tells a machine that may run from a primary that answers", () => {
    expect(answerOf(new ApiError(409, "Is rack-1 really off?", "Kild can't reach it. Fix: Switch it off.", "still_on"))).toMatchObject({ kind: "still_on", machine: "rack-1", many: false });
    expect(answerOf(new ApiError(409, "Are rack-1, rack-2 and rack-3 really off?", "Kild can't reach them. Fix: Switch each off.", "still_on"))).toMatchObject({ kind: "still_on", machine: "rack-1, rack-2 and rack-3", many: true });
    expect(answerOf(new ApiError(409, "main-db-1 is the primary and answers", "Two would be made. Fix: Switch over.", "primary_answers"))).toMatchObject({ kind: "primary_answers" });
    expect(answerOf(new Error("offline")).kind).toBe("no");
  });
});

describe("the parts of a group among the resources", () => {
  type R = Pick<Resource, "id" | "name" | "ha" | "volumes">;
  const vol = (id: string, name: string) => ({ id, name, mountPath: "/d", usedBytes: 0, sizeBytes: 1 });
  const res = (id: string, name: string, part?: NonNullable<Resource["ha"]>["part"], volumes: R["volumes"] = []): R => ({ id, name, volumes, ...(part && { ha: { of: "db", part } }) });
  const web = res("web", "Web");
  const rs = [web, res("db", "Main DB", "database", [vol("v1", "pgdata")]), res("m2", "Main DB 2", "member", [vol("v2", "Main DB 2 data")]), res("w1", "Main DB voter 1", "voter", [vol("v3", "Main DB voter 1 data")]), res("p", "Main DB address", "proxy")];

  it("lists what goes with the database, and the volume that stays", () => {
    expect(groupDeletion(rs, ["db", "web"])).toEqual([{ name: "Main DB", members: ["Main DB 2"], voters: ["Main DB voter 1"], volumes: ["Main DB 2 data", "Main DB voter 1 data"], keeps: "pgdata" }]);
    expect(groupDeletion(rs, ["web"])).toEqual([]);
  });
});

describe("the mock server", () => {
  const nodes = (n: number) => () => ["server", "ampere-1", "rack-1"].slice(0, n).map((name, i) => ({ id: `node_${i}`, name, server: i === 0, usable: true }) as Node);
  const start = (machines: number) => {
    sessionStorage.clear(); // it keeps its state there
    const server = new MockServer();
    return { server, api: createMockHa(server, nodes(machines), { latency: 1, step: 4, quiet: 60 }) };
  };
  const until = (api: ReturnType<typeof createMockHa>, check: (s: HaState) => boolean) => vi.waitFor(async () => {
    const s = await api.state("res_pg");
    expect(check(s)).toBe(true);
    return s;
  }, { timeout: 5000, interval: 4 });
  const yes = { confirm: "Postgres" };
  const parts = (server: MockServer) => server.state.resources.env_staging!.filter((r) => r.ha).map((r) => r.ha!.part).sort();

  it("puts everything back when a step does not work", async () => {
    const { server, api } = start(3);
    server.headResource("res_pg")!.source = { image: "postgres:17-broken" };
    await api.act("res_pg", { action: "convert", ...yes });
    expect(await until(api, (s) => !!s.last)).toMatchObject({ group: false, offer: { machines: 3 }, last: { error: { code: "not_started" } } });
    expect(parts(server)).toEqual([]);
  });
});
