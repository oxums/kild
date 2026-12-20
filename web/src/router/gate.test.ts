import { describe, expect, it } from "vitest";
import { allowOnly, blockCountries, dbState, describeChallenge, describeRate, fileState, keyLabel, looksLikeApi, validCountry } from "./gate";
import { actionDefaults, describeAction } from "./logic";

describe("rate limits in words", () => {
  it("says the sentence the card shows", () => {
    expect(describeRate({ type: "rate_limit", rate: 100, per: "minute", key: "ip", burst: 20 })).toBe("100 per minute per client address (burst 20), then 429");
    expect(describeRate({ type: "rate_limit", rate: 5, per: "second", key: "header:X-Api-Key", over: "delay" })).toBe("5 per second per header X-Api-Key, then slow down");
    expect(describeAction({ type: "rate_limit", rate: 10, per: "hour", over: "challenge" })).toBe("10 per hour per client address, then challenge");
    expect(keyLabel("token")).toBe("token");
  });
  it("starts new actions from sensible defaults", () => {
    expect(actionDefaults("rate_limit", { type: "block" })).toEqual({ type: "rate_limit", key: "ip", rate: 100, per: "minute", burst: 20, over: "reject" });
    expect(actionDefaults("challenge", { type: "block" })).toEqual({ type: "challenge", mode: "auto" });
  });
  it("describes challenges", () => {
    expect(describeChallenge({ type: "challenge", mode: "checkbox", clearance: 3600, bindAddress: true })).toBe("Tick a box for 1 h, tied to the address");
    expect(describeChallenge({ type: "challenge" })).toBe("Prove human");
  });
});

describe("a challenge that can catch API calls", () => {
  it("warns when nothing leaves the API out", () => {
    expect(looksLikeApi(undefined)).toBe(true);
    expect(looksLikeApi({ field: "path", op: "prefix", value: "/api/" })).toBe(true);
    expect(looksLikeApi({ field: "path", op: "prefix", value: "/" })).toBe(true);
    expect(looksLikeApi({ field: "host", op: "equals", value: "shop.example.com" })).toBe(true);
    expect(looksLikeApi({ any: [{ field: "path", op: "prefix", value: "/blog" }, { field: "path", op: "prefix", value: "/v1/" }] })).toBe(true);
  });
  it("is quiet when the API is excluded or out of reach", () => {
    expect(looksLikeApi({ field: "path", op: "prefix", value: "/api/", not: true })).toBe(false);
    expect(looksLikeApi({ field: "path", op: "prefix", value: "/login" })).toBe(false);
    expect(looksLikeApi({ all: [{ field: "path", op: "prefix", value: "/" }, { field: "path", op: "prefix", value: "/graphql", not: true }] })).toBe(false);
  });
});

describe("firewall presets are ordinary rules", () => {
  it("blocks countries with upper-case codes", () => {
    expect(blockCountries([" ru", "kp", ""])).toEqual({ name: "Block countries", when: { field: "country", op: "in", values: ["RU", "KP"] }, then: { type: "block", status: 403 } });
    expect(validCountry("de")).toBe(true);
    expect(validCountry("Germany")).toBe(false);
  });
  it("lets only some addresses in", () => {
    expect(allowOnly(["203.0.113.0/24 ", "2001:db8::/32"]).when).toEqual({ field: "ip", op: "cidr", values: ["203.0.113.0/24", "2001:db8::/32"], not: true });
  });
});

describe("GeoIP rows", () => {
  const base = { id: "country" as const, name: "Country", description: "", file: "f.mmdb", approxBytes: 1, path: "/x/f.mmdb" };
  it("maps every download state", () => {
    expect(dbState({ ...base, state: "missing" })).toEqual({ kind: "missing" });
    expect(dbState({ ...base, state: "downloading", done: 5, total: 0 })).toEqual({ kind: "downloading", done: 5, total: undefined });
    expect(dbState({ ...base, state: "update", version: "2026-11", latest: "2026-12", size: 9 })).toMatchObject({ kind: "update", version: "2026-11", latest: "2026-12" });
    expect(dbState({ ...base, state: "failed", problem: { what: "The disk is full", fix: "Free space" } })).toEqual({ kind: "failed", what: "The disk is full", why: undefined, fix: "Free space" });
  });
  it("shows a broken own file with what to do, and says the old one stays in use", () => {
    const f = { setting: "geoip.database.path", path: "/data/c.mmdb", loaded: false, error: "not an MMDB file" };
    expect(fileState(f)).toMatchObject({ kind: "failed", what: "Kild cannot use this file" });
    expect(fileState({ ...f, loaded: true })).toMatchObject({ kind: "failed", what: "The new file is broken; the one loaded before stays in use" });
    expect(fileState({ ...f, error: undefined, loaded: true, type: "GeoLite2-Country", built: "2026-12-01T00:00:00Z" })).toMatchObject({ kind: "installed", version: "GeoLite2-Country" });
  });
});
