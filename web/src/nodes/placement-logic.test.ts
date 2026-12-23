import { describe, expect, it } from "vitest";
import type { Look, Move, MovePlan, PlacementOptions, ReplicaPlace, VolumePlace } from "./placement-api";
import { about, canCancel, cardDots, cardNote, clean, copied, countdown, days, dotsText, firstSentence, firstTarget, guessEnd, helps, lostSummary, modeOf, moveEnd, moveSteps, moveTime, moveView, nodeRows, nodesText, regionRows, regionsText, regionSum, seedRegions, stepLimits, targetRows, toggleNode } from "./placement-logic";

const NOW = Date.UTC(2026, 11, 22, 15, 0);
const ago = (s: number) => new Date(NOW - s * 1000).toISOString();
const O: PlacementOptions = {
  on: true,
  strategy: "spread",
  nodes: [
    { id: "server", name: "server", region: "eu", arch: "amd64", usable: true },
    { id: "node_a", name: "ampere", region: "us", arch: "arm64", usable: true },
    { id: "node_b", name: "attic", region: "asia", arch: "amd64", usable: false, reason: "It does not answer" },
  ],
  regions: [{ name: "asia", nodes: 1, usable: 0 }, { name: "eu", nodes: 1, usable: 1 }, { name: "us", nodes: 1, usable: 1 }],
};
const at = (replica: number, node: string | undefined, p: Partial<ReplicaPlace> = {}): ReplicaPlace => ({ replica, node, nodeName: node && O.nodes.find((n) => n.id === node)?.name, state: node ? "placed" : "waiting", reason: "", looked: [], ...p });
const vol = (p: Partial<VolumePlace> = {}): VolumePlace => ({ id: "vol", name: "data", node: "node_b", nodeName: "attic", state: "ready", kept: [], ...p });
const plan = (p: Partial<MovePlan> = {}): MovePlan => ({
  volumeId: "vol", volumes: [{ id: "vol", name: "data", bytes: 6e9, files: 9, sent: 0 }], service: "db", serviceId: "res", from: "node_b", fromName: "attic", lost: false, running: true, bytes: 6e9, copySeconds: 100, downSeconds: 14, keepSeconds: 604_800,
  targets: [{ node: "node_b", name: "attic", fits: false, why: "It is there already" }, { node: "node_a", name: "ampere", fits: false, why: "Not enough free disk" }, { node: "server", name: "server", fits: true }], ...p,
});
const move = (p: Partial<Move> = {}): Move => ({
  id: "mov", environmentId: "env", projectId: "prj", volumeId: "vol", volumes: [{ id: "vol", name: "data", bytes: 1000, files: 9, sent: 250 }], service: "db", serviceId: "res", from: "node_b", fromName: "attic", to: "server", toName: "server", data: "copy", state: "copying", message: "Copying", tries: 1, startedAt: ago(60), ...p,
});

describe("where a service runs", () => {
  it("leaves no trace of Anywhere, and counts regions instead of replicas", () => {
    expect(clean({ regions: { eu: 0 }, nodes: [], spread: "" })).toBeUndefined();
    expect(clean({ regions: { eu: 2, us: 0 }, spread: "pack" })).toEqual({ regions: { eu: 2 }, spread: "pack" });
    expect([regionSum(undefined), regionSum({}), regionSum({ regions: { eu: 2, us: 1 } })]).toEqual([undefined, undefined, 3]);
    expect([modeOf({}), modeOf({ regions: { eu: 1 } }), modeOf({ nodes: ["node_a"] })]).toEqual(["anywhere", "regions", "nodes"]);
    expect(regionsText({ regions: { eu: 2, us: 1 } })).toBe("2 in eu and 1 in us");
  });
  it("choosing regions keeps the number of replicas, and skips regions that take nothing", () => {
    expect(seedRegions(3, O)).toEqual({ eu: 2, us: 1 });
    expect(seedRegions(0, O)).toEqual({ eu: 1 });
  });
  it("lists every region, says which takes nothing, and keeps one no node is in", () => {
    const rows = regionRows({ regions: { asia: 1, mars: 2 } }, O);
    expect(rows.map((r) => [r.name, r.count, r.gone, r.problem])).toEqual([
      ["asia", 1, false, "Its node takes nothing new now"],
      ["eu", 0, false, undefined],
      ["us", 0, false, undefined],
      ["mars", 2, true, "No node is in this region"],
    ]);
  });
  it("keeps between one and the most replicas over all regions", () => {
    expect(stepLimits({ regions: { eu: 2, us: 7 } }, "eu", 10)).toEqual({ min: 0, max: 3 });
    expect(stepLimits({ regions: { eu: 2 } }, "eu", 10)).toEqual({ min: 1, max: 10 });
  });
  it("chooses nodes by id, however they were written", () => {
    expect(nodeRows({ nodes: ["ampere", "gone"] }, O).map((n) => [n.name, n.on, n.gone])).toEqual([["server", false, false], ["ampere", true, false], ["attic", false, false], ["gone", true, true]]);
    expect(toggleNode({ nodes: ["ampere"] }, { id: "node_a", name: "ampere" }, false).nodes).toEqual([]);
    expect(toggleNode({ nodes: ["server"] }, { id: "node_a", name: "ampere" }, true).nodes).toEqual(["server", "node_a"]);
  });
});

describe("what a card says", () => {
  it("shows dots only when they say something", () => {
    expect(cardDots([])).toEqual([]);
    expect(cardDots([at(0, "server"), at(1, "server")])).toEqual([]);
    expect(cardDots([at(1, "node_a"), at(0, "server")]).map((d) => d.replica)).toEqual([0, 1]);
    expect(cardDots([at(0, undefined)])).toHaveLength(1);
    expect(cardDots([at(0, "node_b", { state: "unreachable" })])).toHaveLength(1);
  });
  it("names the machines", () => {
    const all = [at(0, "server"), at(1, "node_a"), at(2, "node_a"), at(3, undefined), at(4, "node_b", { state: "unreachable" })];
    expect(dotsText(all)).toBe("1 on server; 2 on ampere; 1 waiting for a node; 1 on attic, which does not answer");
    expect(nodesText(all.slice(0, 3))).toBe("server and ampere");
  });
  it("notes a move or a lost node, and nothing else", () => {
    expect(cardNote([vol()])).toBeUndefined();
    expect(cardNote([vol({ state: "unreachable" })])).toMatchObject({ kind: "waits", label: "Waits for attic", status: "Unknown" });
    expect(cardNote([vol({ state: "moving", move: move() })])).toMatchObject({ kind: "moving", label: "Moving to server" });
    // "Running" is not said of what nobody can see, or what a move has stopped.
    const status = (m: Partial<Move>) => cardNote([vol({ move: move(m) })])!.status;
    expect([status({}), status({ stoppedAt: ago(4) }), status({ stoppedAt: ago(9), servingAt: ago(2) })]).toEqual([undefined, "Stopped", undefined]);
    const silent = at(0, "node_b", { state: "unreachable" });
    expect(cardNote([], [silent])).toMatchObject({ kind: "waits", label: "attic does not answer", status: "Unknown" });
    expect(cardNote([], [silent, at(1, "server")])).toBeUndefined();
  });
  it("counts down without ever going below zero", () => {
    expect(countdown(ago(-252), NOW)).toBe("4:12");
    expect(countdown(ago(-3725), NOW)).toBe("1:02:05");
    expect([countdown(ago(0), NOW), countdown(ago(5), NOW), countdown(undefined, NOW)]).toEqual(["", "", ""]);
  });
  it("says what would help a waiting replica", () => {
    const l = (reason: string): Look => ({ node: "n", name: "n", ok: false, reason });
    expect(helps([l("Not enough memory: 380 MB free, and it needs 512 MB"), l("No arm64 image: the service is built for amd64")])).toHaveLength(2);
    // As the server says them (core/nodes stateWord, core/deploy placeRequest).
    const help = (reason: string) => helps([l(reason)])[0];
    expect([help("It is closed for new work"), help("It is draining")]).toEqual(["Allow new work on a node again", "Allow new work on a node again"]);
    expect(help("Services are kept off the server's own machine (placement.use_server)")).toMatch(/^Turn on Run services on the server/);
    expect(help("It is not ready: containerd is not installed")).toMatch(/^Open the node that is not ready/);
    expect(help("It is waiting for an update")).toMatch(/^Update the node/);
    expect([help("It is unreachable: nothing was heard from it since 14:02"), help("Its connection just ended")]).toEqual(["Bring the silent node back", "Bring the silent node back"]);
    expect(helps([])).toEqual(["Add a node, or wait until one can take it"]);
    expect(firstSentence("No node can take it now. ampere: not enough memory")).toBe("No node can take it now.");
  });
  it("sums up what a lost node did", () => {
    const replicas = [at(0, "server", { movedFrom: "attic" }), at(1, "node_b", { state: "unreachable", goneSince: ago(120), replacedAt: ago(-60) })];
    expect(lostSummary(replicas, [], NOW)).toMatchObject({ node: "attic", since: ago(120), soon: 1, left: "1:00", data: false, lines: ["1 replica that ran there runs on server now."] });
    expect(lostSummary([], [vol({ state: "unreachable", since: ago(600) })], NOW)).toMatchObject({ since: ago(600), soon: 0, left: "", data: true, lines: [expect.stringMatching(/^data is there, so nothing is started elsewhere by itself/)] });
    expect(lostSummary([at(0, "server")], [vol()], NOW)).toBeUndefined();
  });
});

describe("moving a volume", () => {
  it("shows what the plan asks for", () => {
    expect(moveView(plan(), null)).toBe("pick");
    expect(moveView(plan({ move: move() }), null)).toBe("progress");
    expect(moveView(plan({ lost: true }), null)).toBe("lost");
    expect(moveView(plan({ cannotCopy: "It is a block device" }), null)).toBe("cannot");
    expect(moveView(plan({ cannotCopy: "x", shared: true }), null)).toBe("pick");
    expect(moveView(plan(), move({ state: "done" }))).toBe("ended");
  });
  it("puts what fits first, never where it is, and picks the first that fits", () => {
    const rows = targetRows(plan(), O);
    expect(rows.map((r) => [r.name, r.why])).toEqual([["server", undefined], ["ampere", "Not enough free disk"]]);
    expect(rows[0]!.detail).toBe("eu · amd64");
    expect([firstTarget(rows), firstTarget(rows, "node_a"), firstTarget(rows, "server")]).toEqual(["server", "server", "server"]);
    expect(firstTarget(targetRows(plan({ targets: [] }), O))).toBeUndefined();
  });
  it("says how long it takes, rounded", () => {
    expect([about(2), about(14), about(100), about(5400)]).toEqual(["a few seconds", "about 15 s", "about 2 min", "about 1.5 h"]);
    expect([days(604_800), days(86_400), days(7200)]).toEqual(["7 days", "a day", "2 h"]);
    expect(moveTime(plan())).toBe("Copying takes about 2 min while db keeps running. Then it is stopped for about 15 s.");
    expect(moveTime(plan({ shared: true }))).toBe("Nothing is copied, because every node reaches its storage. db is stopped for about 15 s.");
    expect(moveTime(plan({ running: false, service: undefined }))).toMatch(/Nothing runs with it now, so nothing is stopped\.$/);
  });
  it("always has the same steps while it runs", () => {
    const states = (p: Partial<Move>) => moveSteps(move(p), NOW).map((s) => s.state);
    expect(states({})).toEqual(["running", "waiting", "waiting", "waiting"]);
    expect(moveSteps(move(), NOW)[0]!.detail).toBe("250b of about 1000b");
    expect(states({ state: "finishing", stoppedAt: ago(4) })).toEqual(["done", "running", "waiting", "waiting"]);
    expect(moveSteps(move({ state: "finishing", stoppedAt: ago(4) }), NOW)[1]!.detail).toBe("Stopped for 4s");
    expect(states({ state: "done", stoppedAt: ago(9), servingAt: ago(2) })).toEqual(["done", "done", "done", "done"]);
    expect(states({ data: "there", state: "stopping" })).toEqual(["running", "waiting", "waiting"]);
    expect(moveSteps(move({ state: "undoing", cancelled: true }), NOW).map((s) => [s.title, s.state])).toEqual([["Copy while it runs", "failed"], ["Leave it on attic", "running"]]);
  });
  it("is never finished copying before it says so", () => {
    expect(copied(move())).toBe(0.25);
    expect(copied(move({ volumes: [{ id: "v", name: "v", bytes: 100, files: 1, sent: 180 }] }))).toBe(0.99);
    expect(copied(move({ state: "stopping" }))).toBe(1);
    expect(copied(move({ state: "undoing" }))).toBe(0.25); // cancelled halfway: not a full bar
  });
  it("can be cancelled until it runs there", () => {
    expect([canCancel(move()), canCancel(move({ state: "starting" })), canCancel(move({ state: "opening" })), canCancel(move({ cancelled: true })), canCancel(move({ state: "done" }))]).toEqual([true, true, false, false, false]);
  });
  it("tells how it ended, also when the last event was missed", () => {
    expect(moveEnd(move({ state: "done", stoppedAt: ago(20), servingAt: ago(6) }), NOW)).toMatchObject({ ok: true, title: "db is on server", text: "It was stopped for 14s." });
    expect(moveEnd(move({ state: "failed", error: "server ran out of disk." }), NOW)).toEqual({ ok: false, title: "Nothing was moved", text: "server ran out of disk. db is on attic as before, with its data." });
    expect(moveEnd(move({ state: "failed", cancelled: true, error: "cancelled" }), NOW)).toMatchObject({ title: "The move was cancelled", text: "db is on attic as before, with its data." });
    expect(guessEnd(move(), plan({ from: "server" })).state).toBe("done");
    expect(guessEnd(move(), plan()).state).toBe("failed");
  });
});
