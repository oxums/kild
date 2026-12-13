import { describe, expect, it } from "vitest";
import {
  bindingLabel,
  countdown,
  customExpiry,
  DAY,
  evaluate,
  expiryChoices,
  expiryTone,
  filterTokens,
  ghClaims,
  ghExamples,
  ghFormOf,
  ghFormProblems,
  ghSubject,
  GITHUB_ISSUER,
  globMatch,
  graceChoices,
  groupFederated,
  HOUR,
  inactiveReason,
  normalizeRepo,
  parseDuration,
  parsePaste,
  parsePresets,
  pinsProblem,
  presetOf,
  tokenState,
  trustProblems,
  workflowYaml,
} from "./logic";
import type { Token } from "./types";

const NOW = Date.parse("2026-12-13T12:00:00Z");
const tok = (o: Partial<Token>): Token => ({ id: "tok_1", type: "pat", name: "t", userId: "u", hint: "…ab12", createdAt: new Date(NOW - DAY).toISOString(), expiresAt: new Date(NOW + 30 * DAY).toISOString(), ...o });
const dir = {
  projects: [{ id: "p1", workspaceId: "w", name: "shop", icon: { kind: "emoji" as const, value: "🛒" }, createdAt: "" }],
  environments: [{ id: "e1", projectId: "p1", name: "production", protected: true, headRevision: 1 }],
};

describe("globs (core/tokens compileGlob)", () => {
  it("* spans : and /, ? is one char, anchored, case-sensitive", () => {
    expect(globMatch("repo:*:ref:refs/heads/main", "repo:acme/shop:ref:refs/heads/main")).toBe(true);
    expect(globMatch("repo:*:ref:refs/heads/main", "repo:acme@1/shop@2:ref:refs/heads/main")).toBe(true);
    expect(globMatch("v?", "v1")).toBe(true);
    expect(globMatch("v?", "v10")).toBe(false);
    expect(globMatch("main", "Main")).toBe(false);
    expect(globMatch("a.b", "axb")).toBe(false);
    expect(globMatch("release/*", "release/1.0")).toBe(true);
    expect(globMatch("", "")).toBe(false);
  });
});

describe("pins (core/tokens pins)", () => {
  it("refuses a GitHub rule that pins no repository", () => {
    expect(pinsProblem(GITHUB_ISSUER, "repo:*", {})).toMatch(/every GitHub repository/);
    expect(pinsProblem(GITHUB_ISSUER, "repo:acme*", {})).toMatch(/every GitHub repository/);
    expect(pinsProblem(GITHUB_ISSUER, "repo:acme/shop:*", {})).toBeNull();
    expect(pinsProblem(GITHUB_ISSUER, "repo:*", { repository: "acme/shop" })).toBeNull();
    expect(pinsProblem(GITHUB_ISSUER, "repo:*", { repository_owner_id: "123" })).toBeNull();
    expect(pinsProblem(GITHUB_ISSUER, "repo:*", { repository_owner_id: "1*" })).not.toBeNull();
  });
  it("other issuers need fixed text somewhere", () => {
    expect(pinsProblem("https://gitlab.com", "*", {})).toMatch(/every token/);
    expect(pinsProblem("https://gitlab.com", "project_path:acme/*", {})).toBeNull();
  });
});

describe("token states", () => {
  it("knows active, expired and revoked, with reasons", () => {
    expect(tokenState(tok({}), NOW)).toBe("active");
    expect(tokenState(tok({ expiresAt: new Date(NOW - HOUR).toISOString() }), NOW)).toBe("expired");
    expect(tokenState(tok({ revokedAt: new Date(NOW - 2 * DAY).toISOString() }), NOW)).toBe("revoked");
    expect(inactiveReason(tok({ revokedAt: new Date(NOW - 2 * DAY).toISOString() }), NOW)).toBe("Revoked 2d ago");
    expect(inactiveReason(tok({}), NOW)).toBeNull();
  });
  it("colours the countdown: warn within N days, danger under a day", () => {
    expect(expiryTone(tok({}), 7, NOW)).toBe("ok");
    expect(expiryTone(tok({ expiresAt: new Date(NOW + 3 * DAY).toISOString() }), 7, NOW)).toBe("warn");
    expect(expiryTone(tok({ expiresAt: new Date(NOW + 5 * HOUR).toISOString() }), 7, NOW)).toBe("danger");
    expect(expiryTone(tok({ revokedAt: new Date(NOW).toISOString() }), 7, NOW)).toBe("off");
  });
  it("writes compact countdowns", () => {
    expect(countdown(new Date(NOW + 5 * DAY).toISOString(), NOW)).toBe("in 5d");
    expect(countdown(new Date(NOW + 3 * HOUR + 20 * 60_000).toISOString(), NOW)).toBe("in 3h 20m");
    expect(countdown(new Date(NOW + 365 * DAY).toISOString(), NOW)).toBe("in 1y");
    expect(countdown(new Date(NOW - 1).toISOString(), NOW)).toBe("expired");
  });
});

describe("bindings", () => {
  it("names where a token acts", () => {
    expect(bindingLabel({ type: "pat" }, dir)).toBe("Everywhere you may act");
    expect(bindingLabel({ type: "dep", environmentId: "e1" }, dir)).toBe("shop / production");
    expect(bindingLabel({ type: "prj", projectId: "p1" }, dir)).toBe("shop (whole project)");
  });
});

describe("presets", () => {
  it("parses durations and preset lists", () => {
    expect(parseDuration("30d")).toBe(30 * DAY);
    expect(parseDuration("1y")).toBe(365 * DAY);
    expect(parseDuration("0")).toBe(0);
    expect(parseDuration("soon")).toBeNull();
    expect(parsePresets("7d, nope, 30d, 7d")).toEqual([7 * DAY, 30 * DAY]);
  });
  it("disables expiry presets over the type's maximum", () => {
    const c = expiryChoices([7 * DAY, 90 * DAY, 365 * DAY], 90 * DAY, "dep");
    expect(c.map((x) => !!x.disabled)).toEqual([false, false, true]);
    expect(c[2]!.disabled).toMatch(/tokens\.deploy\.max_lifetime/);
  });
  it("offers the server's default grace and caps at the maximum", () => {
    const c = graceChoices([0, 15 * 60_000, 30 * DAY], { graceSeconds: 7200, maxGraceSeconds: 7 * 86400 });
    expect(c.map((x) => x.label)).toEqual(["Now", "15m", "2h", "30d"]);
    expect(c.at(-1)!.disabled).toMatch(/max_grace/);
  });
  it("validates custom dates with a fix", () => {
    expect("error" in customExpiry("2020-01-01", 90 * DAY, "prj", NOW)).toBe(true);
    const far = customExpiry("2028-01-01", 90 * DAY, "prj", NOW);
    expect("error" in far && far.error).toMatch(/at most 90 days/);
    expect("ms" in customExpiry("2026-12-20", 90 * DAY, "prj", NOW)).toBe(true);
  });
  it("recognises scope presets", () => {
    expect(presetOf("prj", [])).toBe("full");
    expect(presetOf("prj", ["read", "deploy"])).toBe("deploy");
    expect(presetOf("dep", [])).toBe("deploy");
    expect(presetOf("prj", ["edit"])).toBe("custom");
  });
});

describe("filter", () => {
  const list = [tok({ id: "a", name: "laptop" }), tok({ id: "b", name: "ci", type: "fed", trustId: "t1" }), tok({ id: "c", name: "old", revokedAt: new Date(NOW).toISOString() })];
  it("hides federated unless asked, and inactive under Active", () => {
    expect(filterTokens(list, "active", "", false, dir, NOW).map((t) => t.id)).toEqual(["a"]);
    expect(filterTokens(list, "all", "", false, dir, NOW).map((t) => t.id)).toEqual(["a", "c"]);
    expect(filterTokens(list, "all", "", true, dir, NOW).map((t) => t.id)).toEqual(["a", "b", "c"]);
    expect(filterTokens(list, "federated", "", false, dir, NOW).map((t) => t.id)).toEqual(["b"]);
    expect(filterTokens(list, "all", "lap", false, dir, NOW).map((t) => t.id)).toEqual(["a"]);
  });
  it("groups federated tokens by rule", () => {
    expect(groupFederated([tok({ trustId: "x" }), tok({ trustId: "y" }), tok({ trustId: "y" })]).map((g) => g.trustId)).toEqual(["y", "x"]);
  });
});

describe("GitHub wizard", () => {
  const form = { repo: "https://github.com/acme/shop.git", trigger: "branch" as const, value: "main", ownerId: "" };
  it("normalises repositories and validates", () => {
    expect(normalizeRepo(form.repo)).toBe("acme/shop");
    expect(normalizeRepo("git@github.com:acme/shop.git")).toBe("acme/shop");
    expect(ghFormProblems(form)).toEqual({});
    expect(ghFormProblems({ ...form, repo: "shop" }).repo).toBeTruthy();
    expect(ghFormProblems({ ...form, ownerId: "abc" }).ownerId).toMatch(/gh api/);
  });
  it("pins the repository with a claim and keeps the subject generic", () => {
    expect(ghSubject(form)).toBe("repo:*:ref:refs/heads/main");
    expect(ghSubject({ trigger: "environment", value: "production" })).toBe("repo:*:environment:production");
    expect(ghSubject({ trigger: "pull_request", value: "" })).toBe("repo:*:pull_request");
    expect(ghClaims(form)).toEqual({ repository: "acme/shop" });
    const rule = { name: "x", issuer: GITHUB_ISSUER, subject: ghSubject(form), claims: ghClaims(form) };
    expect(trustProblems(rule)).toEqual({});
  });
  it("marks examples: own branch and the immutable format pass, others fail", () => {
    const rule = { subject: ghSubject(form), claims: ghClaims(form) };
    const r = ghExamples(form).map((e) => [e.label, evaluate(rule, { sub: e.sub, ...e.claims }).pass]);
    expect(r).toContainEqual(["Push to main", true]);
    expect(r).toContainEqual(["New repository id format", true]);
    expect(r).toContainEqual(["Pull request", false]);
    expect(r.find(([l]) => String(l).startsWith("Another repository"))![1]).toBe(false);
  });
  it("reads a wizard-made rule back", () => {
    expect(ghFormOf({ issuer: GITHUB_ISSUER, subject: "repo:*:ref:refs/tags/v*", claims: { repository: "acme/shop" } })).toEqual({ repo: "acme/shop", trigger: "tag", value: "v*", ownerId: "" });
    expect(ghFormOf({ issuer: GITHUB_ISSUER, subject: "repo:acme/shop:*", claims: null })).toBeNull();
  });
  it("writes a workflow with id-token: write and the trust id", () => {
    const y = workflowYaml({ url: "https://kild.example.com", trustId: "trust_1", audience: "kild", form: { ...form, trigger: "environment", value: "production" }, install: "true" });
    expect(y).toContain("id-token: write");
    expect(y).toContain("KILD_TRUST_ID: trust_1");
    expect(y).toContain("environment: production");
    expect(y).toContain("kild up --yes");
  });
});

describe("test box input", () => {
  it("decodes JWTs and claims, and explains garbage", () => {
    const payload = btoa(JSON.stringify({ sub: "repo:a/b:pull_request" })).replace(/=+$/, "");
    const p = parsePaste(`eyJhbGciOiJSUzI1NiJ9.${payload}.sig`);
    expect(p.kind === "jwt" && p.claims.sub).toBe("repo:a/b:pull_request");
    expect(parsePaste('{"sub":"x"}').kind).toBe("claims");
    expect(parsePaste("hello").kind).toBe("bad");
    expect(parsePaste("").kind).toBe("empty");
  });
});
