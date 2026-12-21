import { describe, expect, it } from "vitest";
import { allows, commandFor, cutOff, deviceList, isLive, modeSet, ownerOf, seenLabel, toModes, traffic, until } from "./logic";
import type { ConnectPeerView } from "./types";

const NOW = Date.parse("2026-12-21T12:00:00Z");
const at = (ms: number) => new Date(NOW + ms).toISOString();

const dev = (over: Partial<ConnectPeerView>): ConnectPeerView => ({
  id: "cp_1",
  projectId: "prj_1",
  environmentId: "env_1",
  userId: "usr_1",
  device: "ana-mbp",
  mode: "ports",
  createdAt: at(-3_600_000),
  expiresAt: at(3_600_000),
  rxBytes: 0,
  txBytes: 0,
  mine: false,
  ...over,
});

describe("isLive", () => {
  it("is live within two heartbeats", () => {
    expect(isLive(at(-59_000), NOW, 30_000)).toBe(true);
    expect(isLive(at(-60_000), NOW, 30_000)).toBe(true);
    expect(isLive(at(-61_000), NOW, 30_000)).toBe(false);
  });
  it("follows the heartbeat setting", () => {
    expect(isLive(at(-100_000), NOW, 60_000)).toBe(true);
  });
  it("is not live without a heartbeat or with a bad time", () => {
    expect(isLive(undefined, NOW)).toBe(false);
    expect(isLive("nonsense", NOW)).toBe(false);
  });
});

describe("seenLabel", () => {
  it("says Live, a relative time, or Not yet", () => {
    expect(seenLabel(at(-10_000), NOW)).toBe("Live");
    expect(seenLabel(at(-5 * 60_000), NOW)).toBe("5m ago");
    expect(seenLabel(undefined, NOW)).toBe("Not yet");
  });
});

describe("until", () => {
  it("counts down to the minute", () => {
    expect(until(at(30_000), NOW)).toBe("in <1m");
    expect(until(at(5 * 60_000), NOW)).toBe("in 5m");
    expect(until(at(11 * 3_600_000), NOW)).toBe("in 11h");
    expect(until(at(2 * 86_400_000), NOW)).toBe("in 2d");
  });
  it("says Expired at or past the end, and for a bad time", () => {
    expect(until(at(0), NOW)).toBe("Expired");
    expect(until(at(-1), NOW)).toBe("Expired");
    expect(until("", NOW)).toBe("Expired");
  });
});

describe("traffic", () => {
  it("formats in and out bytes", () => {
    expect(traffic({ rxBytes: 0, txBytes: 1536 })).toEqual({ in: "0b", out: "1.5kb" });
    expect(traffic({ rxBytes: 5 * 2 ** 20, txBytes: 200 })).toEqual({ in: "5.0mb", out: "200b" });
  });
});

describe("ownerOf", () => {
  it("says You for your own devices, else the name or the id", () => {
    expect(ownerOf({ mine: true, userName: "Ana", userId: "usr_1" })).toBe("You");
    expect(ownerOf({ mine: false, userName: "Ana", userId: "usr_1" })).toBe("Ana");
    expect(ownerOf({ mine: false, userId: "usr_1" })).toBe("usr_1");
  });
});

describe("commandFor", () => {
  const command = "kild connect prod --project shop";
  it("asks for tunnel mode when only tunnel is allowed", () => {
    expect(commandFor({ command, modes: "both" })).toBe(command);
    expect(commandFor({ command, modes: "ports" })).toBe(command);
    expect(commandFor({ command, modes: "tunnel" })).toBe(`${command} --mode tunnel`);
  });
  it("takes an explicit mode", () => {
    expect(commandFor({ command, modes: "both" }, "ports")).toBe(`${command} --mode ports`);
  });
  it("asks for http mode when ports mode is off", () => {
    expect(commandFor({ command, modes: "ports+http" })).toBe(command);
    expect(commandFor({ command, modes: "http" })).toBe(`${command} --mode http`);
    expect(commandFor({ command, modes: "tunnel+http" })).toBe(`${command} --mode http`);
  });
});

describe("modes", () => {
  it("reads every value of the setting, the old ones included", () => {
    expect(modeSet("both")).toEqual(["ports", "tunnel"]);
    expect(modeSet("all")).toEqual(["ports", "http", "tunnel"]);
    expect(modeSet("ports+http")).toEqual(["ports", "http"]);
    expect(modeSet("tunnel+http")).toEqual(["http", "tunnel"]);
    expect(allows("ports+http", "tunnel")).toBe(false);
  });
  it("writes a set back as the server's enum value", () => {
    expect(toModes(["http", "ports"])).toBe("ports+http");
    expect(toModes(["tunnel", "ports"])).toBe("both");
    expect(toModes(["tunnel", "http"])).toBe("tunnel+http");
    expect(toModes(["tunnel", "http", "ports"])).toBe("all");
    expect(toModes(["http"])).toBe("http");
    expect(toModes([])).toBeUndefined();
  });
});

describe("cutOff", () => {
  const list = [dev({ id: "a", mode: "ports" }), dev({ id: "b", mode: "tunnel" })];
  it("turning off cuts every device", () => {
    expect(cutOff(list, false, "both").map((d) => d.id)).toEqual(["a", "b"]);
  });
  it("narrowing the modes cuts the other mode's devices", () => {
    expect(cutOff(list, true, "tunnel").map((d) => d.id)).toEqual(["a"]);
    expect(cutOff(list, true, "ports").map((d) => d.id)).toEqual(["b"]);
    expect(cutOff(list, true, "both")).toEqual([]);
    expect(cutOff([...list, dev({ id: "c", mode: "http" })], true, "ports+http").map((d) => d.id)).toEqual(["b"]);
  });
});

describe("deviceList", () => {
  it("names a few and counts the rest", () => {
    expect(deviceList([])).toBe("");
    expect(deviceList([{ device: "a" }])).toBe("a");
    expect(deviceList([{ device: "a" }, { device: "b" }])).toBe("a and b");
    expect(deviceList([{ device: "a" }, { device: "b" }, { device: "c" }, { device: "d" }])).toBe("a, b and 2 more");
  });
});
