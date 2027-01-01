import { describe, expect, it } from "vitest";
import {
  evaluate,
  ghClaims,
  ghExamples,
  ghFormOf,
  ghSubject,
  GITHUB_ISSUER,
  globMatch,
  pinsProblem,
  trustProblems
  } from "./logic";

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

describe("GitHub wizard", () => {
  const form = { repo: "https://github.com/acme/shop.git", trigger: "branch" as const, value: "main", ownerId: "" };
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
});
