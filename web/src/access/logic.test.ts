import { describe, expect, it } from "vitest";
import type { AccessDefaultScope, AccessPolicy, ProjectDflt } from "@/gen/api/types.gen";
import {
  changeEffect,
  defaultLine,
  defaultNote,
  scopeText,
  scopeTree,
  addOnce,
  canonical,
  clampLifetime,
  countdown,
  DEFAULT_LIFETIMES,
  DEFAULT_SESSIONS,
  durationWords,
  extendBlocked,
  freshSuggestions,
  lifetimeError,
  methodBlocked,
  methodOn,
  methodsOn,
  parseDurations,
  policyErrors,
  presetOf,
  presetsOf,
  PUBLIC,
  sessionLabel,
  setAllow,
  setMethod,
  summary,
  usesLabel,
  validPath,
} from "./logic";

describe("countdown", () => {
  it("keeps at most 8 characters at every scale", () => {
    expect(countdown(4 * 60_000 + 59_000)).toBe("04:59");
    expect(countdown(999)).toBe("00:01");
    expect(countdown(5 * 3600_000 + 3 * 60_000)).toBe("5h 03m");
    expect(countdown((6 * 86_400 + 23 * 3600) * 1000)).toBe("6d 23h");
    expect(countdown(365 * 86_400_000).length).toBeLessThanOrEqual(8);
  });
  it("says Expired at zero, below and for NaN", () => {
    expect(countdown(0)).toBe("Expired");
    expect(countdown(-5)).toBe("Expired");
    expect(countdown(Number.NaN)).toBe("Expired");
  });
  it("rounds up so a fresh 1h link reads 1h, not 59 min", () => {
    expect(countdown(3600_000)).toBe("1h 00m");
  });
});

describe("lifetimes", () => {
  const week = 7 * 86_400;
  it("clamps into one minute .. share.max_lifetime", () => {
    expect(clampLifetime(10, week)).toBe(60);
    expect(clampLifetime(30 * 86_400, week)).toBe(week);
    expect(clampLifetime(3600.4, week)).toBe(3600);
    expect(clampLifetime(Number.NaN, week)).toBe(3600);
    expect(clampLifetime(3600, 1800)).toBe(1800);
  });
  it("explains a custom lifetime it can't use, with the setting", () => {
    expect(lifetimeError(0, week)).toMatch(/how long/);
    expect(lifetimeError(30, week)).toMatch(/one minute/);
    expect(lifetimeError(8 * 86_400, week)).toContain("share.max_lifetime");
    expect(lifetimeError(3 * 3600, week)).toBeNull();
  });
  it("blocks an extension that would pass the max from now", () => {
    const now = Date.parse("2026-12-20T12:00:00Z");
    const in6d = new Date(now + 6 * 86_400_000).toISOString();
    expect(extendBlocked(in6d, 86_400, week, now)).toBe(false);
    expect(extendBlocked(in6d, 2 * 86_400, week, now)).toContain("share.max_lifetime");
    // Already expired: counted from now.
    expect(extendBlocked(new Date(now - 3600_000).toISOString(), week, week, now)).toBe(false);
  });
  it("names presets and durations", () => {
    const presets = presetsOf(parseDurations(DEFAULT_LIFETIMES, DEFAULT_LIFETIMES));
    expect(presetOf(3600, presets)).toBe("1h");
    expect(presetOf(7200, presets)).toBe("custom");
    expect(durationWords(15 * 60)).toBe("15 min");
    expect(durationWords(3600)).toBe("1 hour");
    expect(durationWords(7 * 86_400)).toBe("7 days");
    expect(durationWords(86_400 + 6 * 3600)).toBe("1 day 6 hours");
    expect(usesLabel(2, 5)).toBe("2/5");
    expect(usesLabel(3)).toBe("3");
  });
});

describe("preset settings", () => {
  it("parses the defaults", () => {
    expect(presetsOf(parseDurations(DEFAULT_LIFETIMES, DEFAULT_LIFETIMES))).toEqual([
      { label: "15m", seconds: 900 },
      { label: "1h", seconds: 3600 },
      { label: "1d", seconds: 86_400 },
      { label: "7d", seconds: 604_800 },
    ]);
    expect(parseDurations(DEFAULT_SESSIONS, DEFAULT_SESSIONS, true)).toEqual([0, 3600, 28_800, 86_400, 604_800, 2_592_000]);
  });
  it("skips bad entries, repeats and blanks, keeping the order", () => {
    expect(parseDurations(" 2H, 30m ,banana,1w,-1h,1.5h,,30m, 90m", DEFAULT_LIFETIMES)).toEqual([7200, 1800, 5400]);
  });
  it("takes 0 only for sessions", () => {
    expect(parseDurations("0,1h", DEFAULT_LIFETIMES)).toEqual([3600]);
    expect(parseDurations("0,1h", DEFAULT_SESSIONS, true)).toEqual([0, 3600]);
    expect(parseDurations("0m,1h", DEFAULT_LIFETIMES)).toEqual([3600]);
    expect(parseDurations("0m,0", DEFAULT_SESSIONS, true)).toEqual([0]);
  });
  it("falls back to the default list when nothing valid is left", () => {
    expect(parseDurations("", DEFAULT_LIFETIMES)).toEqual([900, 3600, 86_400, 604_800]);
    expect(parseDurations("nope, 0", DEFAULT_LIFETIMES)).toEqual([900, 3600, 86_400, 604_800]);
    expect(parseDurations(undefined, DEFAULT_LIFETIMES)).toEqual([900, 3600, 86_400, 604_800]);
    // A broken fallback ends empty instead of looping.
    expect(parseDurations("x", "x")).toEqual([]);
  });
});

describe("policy edits", () => {
  const prot: AccessPolicy = { ...PUBLIC, protected: true };
  it("turns ways in on and off", () => {
    let p = setMethod(prot, "kild", true);
    p = setMethod(p, "password", true);
    p = setMethod(p, "addresses", true);
    expect(methodsOn(p)).toEqual(["kild", "password", "addresses"]);
    expect(p.methods.addresses).toEqual([]);
    p = setMethod(p, "kild", false);
    expect(methodOn(p, "kild")).toBe(false);
    expect("kild" in p.methods).toBe(false);
  });
  it("keeps an allow list when the method is switched on again", () => {
    const p = setAllow(setMethod(prot, "email", true), "email", ["@acme.com"]);
    expect(setMethod(p, "email", true).methods.email?.allow).toEqual(["@acme.com"]);
    expect(setAllow(p, "email", []).methods.email?.allow).toBeUndefined();
  });
  it("mirrors the server's checks", () => {
    expect(policyErrors(PUBLIC)).toEqual({});
    expect(policyErrors(prot).methods).toBeDefined();
    // Addresses on with an empty list is not a way in yet.
    expect(policyErrors(setMethod(prot, "addresses", true)).methods).toBeDefined();
    const email = setMethod(prot, "email", true);
    expect(policyErrors(email).email).toMatch(/List who/);
    expect(policyErrors(setAllow(email, "email", ["bob"])).email).toContain("“bob”");
    expect(policyErrors(setAllow(email, "email", ["*", "a@b.co", "@b.co"]))).toEqual({});
    expect(policyErrors({ ...setMethod(prot, "password", true), bypass: ["/webhooks*"] }).bypass).toContain("/webhooks*");
    expect(policyErrors({ ...setMethod(prot, "password", true), hosts: ["https://a.b"] }).hosts).toBeDefined();
  });
  it("accepts the path forms the router knows", () => {
    for (const ok of ["/healthz", "/webhooks/", "/webhooks/*", "/"]) expect(validPath(ok)).toBe(true);
    for (const bad of ["healthz", "/a*", "/a/*/b", "/a?b", "/a b"]) expect(validPath(bad)).toBe(false);
  });
  it("compares policies ignoring empty and off fields", () => {
    expect(canonical({ protected: true, methods: { kild: {}, password: false }, bypass: [], sessionSeconds: 0 })).toBe(canonical({ protected: true, methods: { kild: {} } }));
    expect(canonical({ protected: true, methods: { kild: {} } })).not.toBe(canonical({ protected: true, methods: { kild: { allow: ["*"] } } }));
    expect(canonical(null)).toBe("null");
  });
  it("summarises", () => {
    expect(summary(undefined)).toBe("Public");
    expect(summary(setMethod(setMethod(prot, "kild", true), "password", true))).toBe("Protected · Kild account, Password");
  });
  it("offers only fresh suggestions, once", () => {
    expect(freshSuggestions(["/healthz", "/webhooks/*"], ["/healthz"])).toEqual(["/webhooks/*"]);
    expect(freshSuggestions(null, null)).toEqual([]);
    expect(addOnce(["/a"], "/a")).toEqual(["/a"]);
    expect(addOnce(undefined, "/a")).toEqual(["/a"]);
  });
  it("says why a way in is not ready, with the fix", () => {
    const ready = { email: false, publicUrl: false, sso: [], tailscale: false, routers: true, reservedPath: "/.kild/" };
    expect(methodBlocked("email", ready)).toContain("notify.smtp.host");
    expect(methodBlocked("kild", ready)).toContain("server.public_url");
    expect(methodBlocked("sso", { ...ready, publicUrl: true })).toContain("Single sign-on");
    expect(methodBlocked("tailscale", ready)).toContain("net.publish.exposure_only");
    expect(methodBlocked("password", ready)).toBe(false);
    expect(methodBlocked("email", undefined)).toBe(false);
  });
  it("labels sessions", () => {
    expect(sessionLabel(0)).toBe("Default");
    expect(sessionLabel(8 * 3600)).toBe("8h");
    expect(sessionLabel(30 * 86_400)).toBe("30d");
    expect(sessionLabel(90 * 60)).toBe("90m");
  });
});

describe("defaults", () => {
  const pw: AccessPolicy = { protected: true, methods: { password: true } };
  const scope = (kind: AccessDefaultScope["kind"], id: string, d: ProjectDflt | null = null, more: Partial<AccessDefaultScope> = {}): AccessDefaultScope => ({
    kind,
    id,
    name: id || "This instance",
    set: !!d,
    previewsOnly: !!d?.previewsOnly,
    default: d ?? undefined,
    canManage: true,
    ...more,
  });
  const on: ProjectDflt = { policy: pw, previewsOnly: false };
  const prev: ProjectDflt = { policy: pw, previewsOnly: true };
  const open: ProjectDflt = { policy: PUBLIC, previewsOnly: false };
  const inst = (d?: ProjectDflt | null) => scope("instance", "", d);
  const ws = (d?: ProjectDflt | null) => scope("workspace", "acme", d);
  const prj = (d?: ProjectDflt | null) => scope("project", "shop", d, { workspaceId: "acme" });

  it("lists the instance, then workspaces with their projects, by name", () => {
    const rows = [prj(), scope("project", "blog", null, { workspaceId: "acme" }), scope("workspace", "zoo"), ws(), inst()];
    expect(scopeTree(rows).map((r) => r.id)).toEqual(["", "acme", "blog", "shop", "zoo"]);
    expect(scopeTree([prj()]).map((r) => r.id)).toEqual(["shop"]); // a token's project, without its workspace
  });

  it("says what a scope sets or follows", () => {
    const line = (i: ProjectDflt | null, w: ProjectDflt | null, p: ProjectDflt | null) => defaultLine(prj(p), [inst(i), ws(w), prj(p)]);
    expect(line(on, null, prev)).toBe("Protected · Password · PR previews only");
    expect(line(on, on, null)).toBe("Follows the acme workspace");
    expect(line(on, null, null)).toBe("Follows this instance");
    expect(line(on, prev, null)).toBe("Follows the acme workspace in PR previews, this instance elsewhere");
    expect(line(prev, prev, null)).toBe("Follows the acme workspace in PR previews, public elsewhere");
    expect(line(null, null, null)).toBe("None set here or above: public");
    expect(defaultLine(inst(), [inst()])).toContain("public");
    expect(defaultLine({ ...ws(on), default: undefined, canManage: false }, [])).toBe("Set by its admins");
  });

  it("asks before a change that opens or protects what is below, as the server does", () => {
    const effect = (i: ProjectDflt | null, before: ProjectDflt | null, after: ProjectDflt | null) => changeEffect(ws(before), after, [inst(i), ws(before)]);
    expect(effect(null, null, on)).toBe("protects");
    expect(effect(null, null, prev)).toBeNull();
    expect(effect(null, on, on)).toBeNull();
    expect(effect(null, on, prev)).toBe("opens"); // production
    expect(effect(null, on, null)).toBe("opens");
    expect(effect(null, prev, null)).toBe("opens"); // previews
    expect(effect(on, on, null)).toBeNull(); // the instance still protects it
    expect(effect(on, null, open)).toBe("opens"); // public under a protected instance
    expect(effect(on, open, null)).toBe("protects");
    // Set above by someone else, unseen: whatever it may change asks.
    const hidden = { ...inst(on), default: undefined, canManage: false };
    expect(changeEffect(ws(), open, [hidden, ws()])).toBe("opens");
    expect(changeEffect(ws(), on, [hidden, ws()])).toBe("protects");
    expect(changeEffect(inst(), on, [inst()])).toBe("protects");
  });

  it("names the default a service follows", () => {
    const v = { default: on, defaultFrom: { kind: "workspace" as const, id: "acme", name: "Acme" } };
    expect(defaultNote(v, false)).toBe("Follows the default of the Acme workspace: Protected · Password.");
    expect(defaultNote(v, true)).toContain("doesn't apply");
    expect(defaultNote({}, false)).toContain("public");
    expect(scopeText(inst())).toBe("instance");
    expect(scopeText(ws())).toBe("workspace:acme");
  });
});
