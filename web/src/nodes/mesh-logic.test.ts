import { describe, expect, it, vi } from "vitest";
import type { MeshMember, MeshOverview, MeshPath, Node } from "./api";
import { meshMenu, pathMenu } from "./menus";
import { addressesText, between, boxAt, changesText, exceptions, exceptionText, headline, LABEL, latencyText, lines, MAX_W, MIN_W, movesText, overlap, pathLabel, pathTitle, picture, pictureHeight, TILE } from "./mesh-logic";

vi.mock("@/app/router", () => ({ router: { navigate: vi.fn() } }));

const path = (a: string, b: string, p: Partial<MeshPath> = {}): MeshPath => ({ id: `${a}~${b}`, a, aName: a, b, bName: b, state: "direct", preferRelay: false, ...p });
const member = (id: string, p: Partial<MeshMember> = {}): MeshMember => ({ id, name: id, connected: true, endpoints: [`203.0.113.7:51871`], networks: 0, refused: 0, ...p });
/** Every path between the machines, direct unless said. */
const net = (ids: string[], not: Record<string, Partial<MeshPath>> = {}, o: Partial<MeshOverview> = {}): MeshOverview => {
  const paths = ids.flatMap((a, i) => ids.slice(i + 1).map((b) => path(a, b, not[`${a}~${b}`])));
  const of = (s: MeshPath["state"]) => paths.filter((p) => p.state === s).length;
  return { on: true, enabled: true, relay: "auto", members: ids.map((id) => member(id)), total: paths.length, direct: of("direct"), relayed: of("relayed"), carried: of("carried"), down: of("down"), paths, listed: true, moves: [], pool: { ranges: ["10.89.0.0/16"], total: 256, used: 12 }, ...o };
};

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
  it("puts the server on top, and with four machines in the middle", () => {
    const top = (n: number) => picture(n).at.every((s, i) => i === 0 || s.y > picture(n).at[0]!.y);
    expect([3, 5, 6, 7, 8].map(top)).toEqual([true, true, true, true, true]);
    expect(picture(4).at[0]!.x).toBe(0.5);
    expect(top(4)).toBe(false);
  });
  it("draws a line whatever order the server names its ends in, and none to a machine that is not listed yet", () => {
    const nodes = ["server", "z", "a"].map((id) => ({ id }) as Node);
    expect(lines(nodes, [path("a", "z"), path("server", "new")])).toEqual([{ p: path("a", "z"), a: 1, b: 2 }]);
  });
});

describe("one path", () => {
  it("rounds its latency to what one can compare", () => {
    expect([undefined, 0, 0.4, 1, 12.4, 999.4, 999.6, 1240].map(latencyText)).toEqual(["", "<1 ms", "<1 ms", "1 ms", "12 ms", "999 ms", "1.0 s", "1.2 s"]);
  });
  it("is read out with both machines, the state and the latency", () => {
    expect(pathLabel(path("server", "berlin", { state: "relayed", latencyMs: 38.2 }))).toBe("Server to berlin: relayed, 38 milliseconds");
    expect(pathLabel(path("berlin", "attic", { state: "down" }))).toBe("berlin to attic: down");
    expect(pathLabel(path("server", "home", { state: "carried", via: "http", latencyMs: 30 }))).toBe("Server to home: over HTTP, 30 milliseconds");
    expect(pathTitle(path("server", "home", { state: "carried", via: "tcp" }))).toBe("Over TCP");
    expect(pathTitle(path("server", "home", { state: "carried", via: "tailscale" }))).toBe("Over Tailscale");
    expect(pathTitle(path("server", "home"))).toBe("Direct");
  });
  it("copies the addresses of both", () => {
    const m = [member("server", { address: "10.89.255.1" }), member("berlin", { endpoints: ["203.0.113.21:51871", "[2001:db8::21]:51871"] })];
    expect(addressesText(path("server", "berlin"), m)).toBe("Server: 203.0.113.7:51871 10.89.255.1\nberlin: 203.0.113.21:51871 [2001:db8::21]:51871");
  });
});

describe("the sentence for all of it", () => {
  const is = (o: MeshOverview) => headline(o).text;
  const four = ["server", "a", "b", "c"];
  it("says the worst first", () => {
    expect(is(net(["server", "a"]))).toBe("The server and a talk directly.");
    expect(is(net(four))).toBe("All 6 paths are direct.");
    const bad = net(four, { "a~b": { state: "relayed" }, "a~c": { state: "down", fix: "Open it" } });
    expect(headline(bad)).toMatchObject({ status: "fail", text: "a and c cannot talk.", path: { id: "a~c" } });
    expect(is(net(four, { "a~b": { state: "down" }, "a~c": { state: "down" } }))).toBe("2 of 6 paths are down.");
    expect(is(net(four, { "a~b": { state: "relayed" } }))).toBe("All 6 paths work, 1 of them through the server.");
  });
  it("counts what goes over a node's own connection as working, and says so", () => {
    expect(headline(net(["server", "a"], { "server~a": { state: "carried" } }))).toEqual({ status: "ok", text: "The path works, over a node's own connection." });
    expect(is(net(four, { "server~a": { state: "carried" }, "server~b": { state: "carried" } }))).toBe("All 6 paths work, 2 of them over the nodes' own connections.");
    expect(is(net(four, { "server~a": { state: "carried" }, "a~b": { state: "relayed" } }))).toBe("All 6 paths work, 1 through the server and 1 over a node's own connection.");
  });
  it("names a machine that takes no part instead of its paths", () => {
    const o = net(["server", "a", "b"], { "server~a": { state: "down" }, "a~b": { state: "down" } });
    o.members[1]!.problem = "WireGuard's tools are missing on a, so it works alone";
    expect(headline(o)).toMatchObject({ status: "warn", text: "a takes no part in it." });
  });
  it("says who is away, that it is off, and that it could not be brought up to date", () => {
    const o = net(["server", "a", "b"], { "server~a": { state: "unknown" }, "a~b": { state: "unknown" } });
    o.members[1]!.connected = false;
    expect(is(o)).toBe("a is not connected, so its paths are unknown.");
    expect(is(net([], {}, { on: false, enabled: false }))).toContain("Turn on mesh.enabled.");
    expect(is(net([], {}, { on: false }))).toBe("The network between the machines is starting.");
    expect(headline(net(["server", "a"], {}, { problem: "no route" })).status).toBe("warn");
  });
  it("does not call the rule an exception", () => {
    expect(is(net(four, { "a~b": { state: "relayed" }, "a~c": { state: "relayed" }, "b~c": { state: "relayed" } }, { relay: "always" }))).toBe("All paths work. Between nodes they go through the server.");
  });
});

describe("what is not direct, with many machines", () => {
  const many = ["server", ...Array.from({ length: 30 }, (_, i) => `n${String(i).padStart(2, "0")}`)];
  const all = (id: string, p: Partial<MeshPath>) => Object.fromEntries(many.filter((x) => x !== id && x !== "server").map((x) => [[x, id].toSorted().join("~"), p]));
  it("is one line for a machine whose paths have the same trouble, the worst first", () => {
    const o = net(many, { ...all("n07", { state: "relayed" }), "n01~n02": { state: "down" } });
    const found = exceptions(o);
    expect(found.map((x) => [x.state, x.hub?.name, x.paths.length])).toEqual([["down", undefined, 1], ["relayed", "n07", 29]]);
    expect(exceptionText(found[1]!)).toBe("talks to 29 machines through the server");
  });
  it("names every path once", () => {
    const o = net(many, { ...all("n07", { state: "relayed" }), ...all("n11", { state: "relayed" }), "n01~n02": { state: "relayed" } });
    const ids = exceptions(o).flatMap((x) => x.paths.map((p) => p.id));
    expect(new Set(ids).size).toBe(ids.length);
    expect(ids).toHaveLength(o.relayed);
    expect(exceptions(o)).toHaveLength(3);
  });
  it("names paths over a node's own connection last", () => {
    const o = net(many, { "server~n01": { state: "carried" }, "server~n02": { state: "carried" }, "n01~n02": { state: "relayed" } });
    const found = exceptions(o);
    expect(found.map((x) => [x.state, x.hub?.name, x.paths.length])).toEqual([["relayed", undefined, 1], ["carried", "server", 2]]);
    expect(exceptionText(found[1]!)).toBe("talks to 2 machines over their own connections");
  });
  it("leaves relayed paths out while everything is relayed by rule", () => {
    expect(exceptions(net(many, all("n07", { state: "relayed" }), { relay: "always" }))).toEqual([]);
  });
});

describe("what is said aloud", () => {
  const was = net(["server", "a", "b", "c"]);
  it("is a change of state, never of latency", () => {
    expect(changesText(was, net(["server", "a", "b", "c"], { "a~b": { latencyMs: 90 } }))).toBe("");
    expect(changesText(was, net(["server", "a", "b", "c"], { "server~b": { state: "down" } }))).toBe("The server and b: down.");
    expect(changesText(was, net(["server", "a", "b", "c"], { "server~b": { state: "carried", via: "http" } }))).toBe("The server and b: over HTTP.");
  });
  it("is a number when much changed, and nothing for a machine that is new", () => {
    expect(changesText(was, net(["server", "a", "b", "c"], { "a~b": { state: "down" }, "a~c": { state: "down" }, "server~a": { state: "down" } }))).toBe("3 paths changed. 3 of 6 paths are down.");
    expect(changesText(was, net(["server", "a", "b", "c", "d"], { "a~d": { state: "starting" } }))).toBe("");
  });
  it("knows that a path that is not listed any more is direct", () => {
    const listed = (o: MeshOverview): MeshOverview => ({ ...o, listed: false, paths: o.paths.filter((p) => p.state !== "direct") });
    expect(changesText(listed(net(["server", "a", "b"], { "a~b": { state: "down" } })), listed(net(["server", "a", "b"])))).toBe("a and b: direct.");
  });
});

it("counts environments that move, not their machines", () => {
  const m = (node: string, environmentId: string) => ({ node, nodeName: node, environmentId });
  expect(movesText([m("a", "e1"), m("b", "e1")])).toBe("1 environment moves with its next deployment");
  expect(movesText([m("a", "e1"), m("b", "e2")])).toBe("2 environments move with their next deployment");
});

describe("the menus", () => {
  const o = net(["server", "a", "b"]);
  const off = (entries: ReturnType<typeof pathMenu>) => Object.fromEntries(entries.flatMap((e) => (e.kind === "item" && e.disabled ? [[e.label, e.disabled]] : [])));
  it("say why something cannot be done now", () => {
    expect(off(pathMenu(path("server", "a"), o))).toEqual({ "Copy firewall command": "Nothing to fix", "Prefer relay": "The server is the relay" });
    expect(off(pathMenu(path("a", "b"), o))).toEqual({ "Copy firewall command": "Nothing to fix" });
    expect(off(pathMenu(path("a", "b"), { ...o, relay: "never" }))["Prefer relay"]).toContain("mesh.relay is never");
    expect(off(pathMenu(path("a", "b", { state: "relayed" }), { ...o, relay: "always" }))["Prefer relay"]).toContain("mesh.relay is always");
    expect(off(pathMenu(path("a", "b", { state: "relayed", fix: "In your provider's firewall, allow it" }), o))["Copy firewall command"]).toBe("This fix isn't a command");
    expect(off(meshMenu(net([], {}, { on: false }), () => {}))).toMatchObject({ "Renumber addresses…": expect.stringContaining("no network") });
    expect(off(meshMenu(o, () => {}))).toEqual({ "Environments that move…": "None has to move" });
  });
  it("tick the relay, and call a command a firewall's only when it is", () => {
    const entries = pathMenu(path("a", "b", { state: "relayed", preferRelay: true }), o);
    expect(entries.find((e) => e.kind === "item" && e.label === "Prefer relay")).toMatchObject({ checked: true });
    const label = (command: string) => pathMenu(path("a", "b", { state: "down", fix: "Do it", command }), o).flatMap((e) => (e.kind === "item" && e.label.includes("command") ? [e.label] : []))[0];
    expect(label("sudo ufw allow 51871/udp")).toBe("Copy firewall command");
    expect(label("sudo modprobe wireguard")).toBe("Copy command");
  });
});
