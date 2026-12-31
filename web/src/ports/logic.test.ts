import { describe, expect, it } from "vitest";
import type { EnvironmentView, PublicDomain } from "@/api/types";
import type { PortServer, PortSwitch } from "./api";
import { choicesOf, openedOn, portsElsewhere, proxyNote, serverLabel, shortEnd, usable, viaOf, whyNot, withSwitch } from "./logic";

const s = (id: string, rest: Partial<PortServer> = {}): PortServer => ({ id, name: id, state: "reached", usable: true, current: false, runsHere: false, direct: true, ...rest });
const HERE = s("server", { state: "not_reached", usable: false, current: true, runsHere: true, reason: "The name leads to Cloudflare" });

it("says why a switch failed, not only where things are", () => {
  expect(shortEnd("game stays where it was, and TCP port 25565 opens where it did. It did not start on berlin: exit code 3. Its log has more.")).toBe("game stays where it was, and TCP port 25565 opens where it did. It did not start on berlin: exit code 3.");
  expect(shortEnd("game was deleted meanwhile.")).toBe("game was deleted meanwhile.");
});

describe("the servers to offer", () => {
  it("offers the best one, and says of the others why not", () => {
    const shut = s("shut", { state: "not_reached", usable: false, reason: "Nobody gets to it", fix: "Let the port in", command: "sudo ufw allow 25565/tcp", on: "shut" });
    const c = choicesOf({ items: [shut, s("berlin"), s("small", { cannotRun: "It only builds images" }), HERE], running: true }, "tcp", true);
    expect(c.proxy.map((x) => [x.s.id, x.why])).toEqual([["berlin", undefined], ["small", undefined], ["shut", "Nobody gets to it. Let the port in: sudo ufw allow 25565/tcp (on shut)"]]);
    expect(c.run.map((x) => [x.s.id, x.why])).toEqual([["berlin", undefined], ["shut", c.proxy[2]!.why], ["small", "It only builds images"]]);
    expect(c.runFirst).toBe(false);
  });

  it("does not offer where the port opens now, nor to run it where it runs", () => {
    const at = s("berlin", { current: true });
    expect(choicesOf({ items: [at, s("server", { runsHere: true })], running: true }, "tcp", false)).toMatchObject({ proxy: [{ s: { id: "server" } }], run: [{ s: { id: "berlin" } }] });
    // nobody gets to berlin: taking the service there helps nobody
    expect(choicesOf({ items: [at, s("server", { runsHere: true })], running: true }, "tcp", true).run).toEqual([]);
  });

  it("puts Switch first when UDP would go over a node's own connection", () => {
    const slow = s("rack", { direct: false });
    expect(choicesOf({ items: [slow, HERE], running: true }, "udp", true).runFirst).toBe(true);
    expect(choicesOf({ items: [slow, HERE], running: true }, "tcp", true).runFirst).toBe(false);
    expect(choicesOf({ items: [{ ...slow, cannotRun: "It is full" }, HERE], running: true }, "udp", true).runFirst).toBe(false);
    expect(proxyNote(slow, "udp")).toBe("Slow for UDP: there is no direct way");
  });

  it("has nothing to press when no server can take it", () => {
    const c = choicesOf({ items: [HERE, s("attic", { state: "offline", usable: false, reason: "attic is not connected to Kild now" })], running: true }, "tcp", true);
    expect([usable(c.proxy), usable(c.run), usable([])]).toEqual([false, false, false]);
    expect(whyNot({ reason: "", fix: undefined })).toBe("");
  });

  it("says what each costs in a few words", () => {
    expect(proxyNote(s("a", { delayMs: 6.1 }), "tcp")).toMatch(/^It keeps running where it is, \+6/);
    expect(proxyNote(s("a", { state: "not_checked" }), "tcp")).toBe("Nobody could try it from outside");
    expect(proxyNote(s("a", { runsHere: true }), "tcp")).toBe("It runs there already");
    expect(serverLabel(s("a", { region: "eu", delayMs: 6.1 }))).toMatch(/^a · eu · \+6/);
    expect(serverLabel(s("a", { usable: false, delayMs: 6.1 }))).toBe("a");
    expect(serverLabel(s("a", { state: "not_checked" }))).toBe("a · not tried");
  });
});

describe("the settings", () => {
  const list: PublicDomain[] = [{ kind: "tcp", host: "h", port: 1, publicPort: 25565 }, { kind: "udp", host: "h", port: 1, publicPort: 25565, via: "nd_1" }];
  it("opens exactly this port elsewhere, and back", () => {
    const there = openedOn(list, "tcp", 25565, "nd_2")!;
    expect(there).toEqual([{ ...list[0], via: "nd_2" }, list[1]]);
    expect(openedOn(there, "tcp", 25565, "server")).toEqual(list);
    expect(viaOf(list, "udp", 25565)).toBe("nd_1");
    expect(viaOf(list, "tcp", 25565)).toBe("server");
  });
  it("adds nothing when somebody removed the port", () => {
    expect(openedOn(list, "tcp", 80, "nd_2")).toBeUndefined();
    expect(openedOn(undefined, "tcp", 80, "nd_2")).toBeUndefined();
  });
});

it("puts a switch at its service while it is on its way, and takes it off", () => {
  const v = { resources: [{ id: "a" }, { id: "b" }] } as unknown as EnvironmentView;
  const sw = { resourceId: "b", state: "moving" } as PortSwitch;
  const on = withSwitch(v, sw);
  expect(on.resources.map((r) => r.portSwitch?.state)).toEqual([undefined, "moving"]);
  expect(withSwitch(on, { ...sw, state: "failed" }).resources[1]!.portSwitch).toBeUndefined();
});

it("says on a card which ports open elsewhere", () => {
  const p = { kind: "tcp", port: 25565 } as never;
  expect(portsElsewhere([p])).toBeUndefined();
  expect(portsElsewhere([p, { kind: "udp", port: 1, via: "nd_1", viaName: "berlin" } as never])).toBe("UDP port 1 opens on berlin");
});
