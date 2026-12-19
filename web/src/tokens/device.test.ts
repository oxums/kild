import { describe, expect, it } from "vitest";
import { choiceOf, cleanCode, codeFromParam, codeProblem, deviceLine, formatCode, lifetimeChoices, networkHint, osLabel, scopeChoices, withinScopes } from "./device";
import { DAY } from "./logic";

describe("user codes", () => {
  it("uppercases, drops separators and caps at eight letters", () => {
    expect(cleanCode("wdjb-mjht")).toEqual({ letters: "WDJBMJHT", rejected: "" });
    expect(cleanCode(" WDJB MJHT extra")).toEqual({ letters: "WDJBMJHT", rejected: "EA" });
    expect(cleanCode("wdjbmjhtx").letters).toBe("WDJBMJHT");
  });
  it("rejects vowels and digits once each", () => {
    expect(cleanCode("A1A")).toEqual({ letters: "", rejected: "A1" });
  });
  it("inserts the dash after four letters", () => {
    expect(formatCode("WDJB")).toBe("WDJB");
    expect(formatCode("WDJBM")).toBe("WDJB-M");
    expect(formatCode("WDJBMJHT")).toBe("WDJB-MJHT");
  });
  it("reads ?code= only when it is a whole valid code", () => {
    expect(codeFromParam("wdjbmjht")).toBe("WDJB-MJHT");
    expect(codeFromParam("WDJB-MJH")).toBeNull();
    expect(codeFromParam("WDJB-MJHA")).toBeNull();
    expect(codeFromParam(undefined)).toBeNull();
  });
  it("explains what is wrong with a typed code", () => {
    expect(codeProblem("WDJB-MJHT")).toBeNull();
    expect(codeProblem("WDJB-MJH")).toBe("1 more letter");
    expect(codeProblem("WDJE")).toMatch(/never contain E/);
  });
});

describe("who is asking", () => {
  it("warns only for a different network", () => {
    expect(networkHint("same_address")).toEqual({ tone: "ok", text: "Same address as you" });
    expect(networkHint("same_network").tone).toBe("ok");
    expect(networkHint("different_network").tone).toBe("warn");
  });
  it("names systems and architectures", () => {
    expect(osLabel("darwin", "arm64")).toBe("macOS · Apple silicon");
    expect(osLabel("linux", "amd64")).toBe("Linux · x86-64");
    expect(osLabel("plan9", "")).toBe("plan9");
    expect(osLabel("", "")).toBe("Unknown system");
  });
  it("describes a linked device", () => {
    expect(deviceLine({ client: "kild CLI", version: "0.4.2", hostname: "LAPTOP-7" })).toBe("kild CLI 0.4.2 on LAPTOP-7");
    expect(deviceLine({ client: "", version: "", hostname: "" })).toBe("kild CLI");
  });
});

describe("narrowing", () => {
  it("only narrows the requested scopes", () => {
    expect(withinScopes(["read"], [])).toBe(true);
    expect(withinScopes([], ["read"])).toBe(false);
    expect(withinScopes(["deploy", "read"], ["read"])).toBe(false);
    expect(withinScopes(["read"], ["read", "deploy"])).toBe(true);
  });
  it("recognises presets and offers the request itself when it is custom", () => {
    expect(choiceOf([])).toBe("full");
    expect(choiceOf(["read", "deploy"])).toBe("deploy");
    expect(choiceOf(["read", "edit"])).toBe("requested");
    const c = scopeChoices(["read", "edit"]);
    expect(c.map((x) => x.id)).toEqual(["full", "requested", "deploy", "read"]);
    expect(c.find((x) => x.id === "full")?.disabled).toBeTruthy();
    expect(c.find((x) => x.id === "read")?.disabled).toBeUndefined();
  });
  it("offers shorter lifetimes up to the request, capped at the maximum", () => {
    const presets = [1 * DAY, 7 * DAY, 30 * DAY, 90 * DAY];
    expect(lifetimeChoices(presets, 30 * DAY, 365 * DAY).map((c) => c.label)).toEqual(["1d", "7d", "30d"]);
    expect(lifetimeChoices(presets, 400 * DAY, 90 * DAY).map((c) => c.label)).toEqual(["1d", "7d", "30d", "90d"]);
    expect(lifetimeChoices(presets, 3 * DAY, 0).map((c) => c.label)).toEqual(["1d", "3d"]);
  });
});
