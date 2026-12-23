import { describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import type { Resource, WireRef } from "@/api/types";
import { MockServer } from "@/mock/server";
import type { Node } from "@/nodes/api";
import {
  answerOf,
  bestOf,
  cannotArrange,
  cannotPromote,
  cannotRevert,
  cannotSwitch,
  cannotSwitchTo,
  choices,
  failoverText,
  inOrder,
  lagText,
  levelWith,
  lossText,
  detailOf,
  mainAction,
  memberTone,
  opText,
  retryOf,
  revertText,
  size,
  stateText,
  type HaMember,
  type HaOp,
  type HaState,
} from "./ha-logic";
import { createMockHa } from "./ha-mock";
import { foldWires, groupDeletion, heldByGroup, onCanvas, setStandsFor, standsFor, whole } from "./parts";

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
  it("keeps members by number, whoever the primary is", () => {
    const names = (ms: HaMember[]) => inOrder(ms).map((m) => m.name);
    expect(names([member(10), member(2), lead(1)])).toEqual(["main-db-1", "main-db-2", "main-db-10"]);
    expect(names([lead(2), member(1), member(10)])).toEqual(["main-db-1", "main-db-2", "main-db-10"]);
  });
  it("tells what the server says about single members from how the group is", () => {
    expect(detailOf(group({ detail: "Not ready to take over: main-db-2. main-db-2 led on its own. Turn it on: kild config set pgha.fresh_copy true." }))).toEqual(["Not ready to take over: main-db-2.", "main-db-2 led on its own. Turn it on: kild config set pgha.fresh_copy true."]);
    expect(detailOf(group())).toEqual(["Fails over by itself.", ""]);
  });
  it("says how far a copy is behind", () => {
    expect([0, 512, MB, 1.5 * MB].map(size)).toEqual(["0 B", "512 B", "1 MB", "1.5 MB"]);
    expect(lagText(member(2))).toBe("0 B behind");
    expect(lagText(member(2, { lagBytes: null }))).toBe("lag unknown");
    expect(lagText(lead(1))).toBe("");
  });
  it("says what a member does, and its machine first", () => {
    expect(stateText(lead(1))).toBe("Takes the writes");
    expect(stateText(member(2))).toBe("Follows the primary");
    expect(stateText(member(2, { nodeGone: true }))).toBe("Its machine does not answer");
    expect(stateText(member(2, { state: "some new state" }))).toBe("Some new state");
    expect([lead(1), member(2), member(2, { state: "creating replica" }), member(2, { state: "start failed" }), member(2, { nodeGone: true })].map((m) => memberTone(m))).toEqual(["live", "live", "building", "crashed", "crashed"]);
    expect(["stuck", "stays out", "waits"].map((state) => [stateText(member(2, { state })), memberTone(member(2, { state }))])).toEqual([["Gets nothing from the primary", "crashed"], ["Stays out: it led on its own", "crashed"], ["Waits for another copy to finish", "building"]]);
    // Without a primary nobody can follow, and the copy is as fit to take over as it was.
    const alone = member(2, { state: "running" });
    expect([stateText(alone, group()), memberTone(alone, group())]).toEqual(["Runs, but does not follow yet", "building"]);
    expect([stateText(alone, down()), memberTone(alone, down())]).toEqual(["Runs, and waits for a primary", "paused"]);
  });
  it("is honest about the level", () => {
    expect([1, 2, 3, 7].map(levelWith)).toEqual(["process", "manual", "automatic", "automatic"]);
    expect(choices("automatic", MB).keep.text).toContain("up to 1 MB, plus what was written since the last look");
    expect(choices("automatic", null).keep.text).toContain("pgha.max_lag_on_failover");
    expect(choices("manual", MB).keep.text).toContain("You press Promote");
    expect(choices("process", MB).keep.text).toContain("nothing takes over");
  });
  it("says what was, and until when there is a way back", () => {
    expect(failoverText({ at: new Date(NOW - 5 * 60_000).toISOString(), from: "main-db-1", to: "main-db-2" }, NOW)).toBe("main-db-2 took over 5 minutes ago");
    expect(revertText(group(), NOW)).toBe("Go back to a single Postgres until 30 December");
    expect(revertText(group({ revert: { allowed: false, until: "2026-12-20T12:00:00Z", volumes: [] } }), NOW)).toContain("is over");
    expect(revertText(group({ revert: { allowed: true, until: null, volumes: [] } }), NOW)).toContain("at any time");
    expect(opText(op())).toBe("Check, step 2 of 3");
    expect(opText(null)).toBe("");
  });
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
  it("has one main button", () => {
    expect(mainAction(group())).toBe("switchover");
    expect(mainAction(down())).toBe("promote");
  });
  it("only switches to a member that follows", () => {
    expect(cannotSwitchTo(group(), member(2))).toBe(false);
    expect(cannotSwitchTo(group(), lead(1))).toBe("It is the primary already");
    expect(cannotSwitchTo(group(), member(2, { state: "creating replica", lagBytes: null }))).toContain("catch up first");
    expect(cannotSwitch(group({ members: [lead(1), member(2, { state: "silent", lagBytes: null })] }))).toContain("No other member follows");
  });
  it("picks the one commits wait for, then the one that lacks least", () => {
    expect(bestOf(group({ members: [lead(1), member(2, { lagBytes: 9 }), member(3, { lagBytes: 1 })] }))?.id).toBe("m3");
    expect(bestOf(group({ members: [lead(1), member(2, { lagBytes: 9, sync: true }), member(3, { lagBytes: 1 })] }))?.id).toBe("m2");
    expect(bestOf(group({ members: [lead(1), member(2, { nodeGone: true })] }))).toBeUndefined();
  });
  it("tries again what failed", () => {
    expect((["convert", "arrange", "switchover", "promote", "revert", "delete"] as const).map((kind) => retryOf(op({ kind })))).toEqual(["wizard", "wizard", "switchover", "promote", "revert", null]);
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

  it("shows the database alone, unless asked, and never loses a part without one", () => {
    expect(whole(rs).map((r) => r.id)).toEqual(["web", "db"]);
    expect(onCanvas(rs, true)).toBe(rs);
    expect(whole([web, rs[2]!]).map((r) => r.id)).toEqual(["web", "m2"]);
    const plain = [web];
    expect(whole(plain)).toBe(plain);
  });
  it("puts the wires of hidden parts on the database", () => {
    const wires = [
      { a: "web", b: "db", sources: ["variables"] },
      { a: "web", b: "p", sources: ["traffic"], lastSeen: "2026-12-23T11:00:00Z" },
      { a: "p", b: "m2", sources: ["traffic"] },
    ] as WireRef[];
    expect(foldWires(wires, rs)).toEqual([{ a: "web", b: "db", sources: ["variables", "traffic"], refs: undefined, lastSeen: "2026-12-23T11:00:00Z" }]);
    expect(foldWires(wires.slice(0, 1), [web])).toEqual(wires.slice(0, 1));
    setStandsFor(rs, false);
    expect(standsFor("db")).toEqual(["db", "m2", "w1", "p"]);
    setStandsFor(rs, true);
    expect(standsFor("db")).toEqual(["db"]);
  });
  it("lists what goes with the database, and the volume that stays", () => {
    expect(groupDeletion(rs, ["db", "web"])).toEqual([{ name: "Main DB", members: ["Main DB 2"], voters: ["Main DB voter 1"], volumes: ["Main DB 2 data", "Main DB voter 1 data"], keeps: "pgdata" }]);
    expect(groupDeletion(rs, ["web"])).toEqual([]);
  });
  it("says why a part can't be changed by itself", () => {
    expect(heldByGroup(web)).toBe(false);
    expect(heldByGroup(rs[2], rs)).toBe("Part of Main DB's group, which changes as a whole");
    expect(heldByGroup(rs[1], rs)).toContain("go back to a single Postgres first");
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

  it("converts, fails over by itself, and goes back", async () => {
    const { server, api } = start(3);
    expect(await api.state("res_pg")).toMatchObject({ group: false, offer: { level: "automatic", machines: 3, most: 2 } });
    expect((await api.act("res_pg", { action: "plan", replicas: 1 })).plan).toMatchObject({ level: "automatic", findings: [], restarts: true });
    await expect(api.act("res_pg", { action: "convert" })).rejects.toMatchObject({ status: 428, code: "confirm_mismatch" });
    await expect(api.act("res_pg", { action: "convert", replicas: 5, ...yes })).rejects.toMatchObject({ code: "not_enough_machines" });
    expect((await api.act("res_pg", { action: "convert", replicas: 1, ...yes })).state).toMatchObject({ health: "moving", op: { kind: "convert" } });
    await expect(api.act("res_pg", { action: "switchover", ...yes })).rejects.toMatchObject({ code: "ha_busy" });
    const up = await until(api, (s) => s.health === "ok");
    expect(up).toMatchObject({ group: true, offer: null, primary: "res_pg", needed: 2 });
    expect([up.members.length, up.voters.length]).toEqual([2, 3]);
    expect(parts(server)).toEqual(["database", "member", "proxy", "reader", "volume", "volume", "volume", "volume", "volume", "voter", "voter", "voter"]);
    const over = await until(api, (s) => !!s.failover);
    expect(over.primary).not.toBe("res_pg");
    expect(over.health).toBe("unprotected"); // the only other member is the one that is gone
    await until(api, (s) => s.health === "ok");
    await api.act("res_pg", { action: "revert", ...yes });
    await until(api, (s) => !s.group);
    expect(parts(server)).toEqual([]);
  });

  it("waits for Promote with two machines, and asks whether the machine is off", async () => {
    const { api } = start(2);
    await api.act("res_pg", { action: "convert", ...yes });
    await until(api, (s) => s.health === "ok");
    await expect(api.act("res_pg", { action: "promote", ...yes })).rejects.toMatchObject({ code: "primary_answers" });
    const s = await until(api, (x) => x.health === "down");
    expect(cannotPromote(s)).toBe(false);
    const asked = await api.act("res_pg", { action: "promote", ...yes }).catch((e: unknown) => answerOf(e, s));
    expect(asked).toMatchObject({ kind: "still_on", machine: "ampere-1" });
    await api.act("res_pg", { action: "promote", machineIsOff: true, ...yes });
    const after = await until(api, (x) => x.health === "ok");
    expect(after.primary).not.toBe("res_pg");
  });

  it("puts everything back when a step does not work", async () => {
    const { server, api } = start(3);
    server.headResource("res_pg")!.source = { image: "postgres:17-broken" };
    await api.act("res_pg", { action: "convert", ...yes });
    expect(await until(api, (s) => !!s.last)).toMatchObject({ group: false, offer: { machines: 3 }, last: { error: { code: "not_started" } } });
    expect(parts(server)).toEqual([]);
  });

  it("knows a group again after a reload, and deletes it with its database but for the database's volume", async () => {
    const { server, api } = start(3);
    await api.act("res_pg", { action: "convert", ...yes });
    const was = await until(api, (s) => s.health === "ok");
    const again = await createMockHa(server, nodes(3), { latency: 1 }).state("res_pg");
    expect([again.health, again.members.map((m) => m.id), again.voters.length]).toEqual(["ok", was.members.map((m) => m.id), 3]);
    server.stage("env_staging", { resourceId: "res_pg", resourceName: "Postgres", op: "delete", path: "", summary: "" });
    server.apply("env_staging", undefined, false);
    const left = server.state.resources.env_staging!;
    expect(left.some((r) => r.ha)).toBe(false);
    expect(left.some((r) => r.id === "vol_pg")).toBe(true);
  });
});
