import { describe, expect, it } from "vitest";
import { inlineDiff } from "./diff";
import { passwordStrength } from "./password";

describe("passwordStrength", () => {
  it("orders obvious cases", () => {
    expect(passwordStrength("").score).toBe(0);
    expect(passwordStrength("abc123").score).toBe(0);
    expect(passwordStrength("password123!").score).toBeLessThanOrEqual(1);
    expect(passwordStrength("correct horse battery staple").score).toBeGreaterThanOrEqual(3);
    expect(passwordStrength("T7#qv!Lm2@wZ9pX").score).toBe(4);
  });
  it("penalises personal info and repeats", () => {
    expect(passwordStrength("adalovelace2024", ["Ada"]).score).toBeLessThan(passwordStrength("zqxjvbnmwtrk2024").score);
    expect(passwordStrength("aaaaaaaaaaaa").tip).toMatch(/repeated/);
  });
});

describe("inlineDiff", () => {
  it("keeps the shared ends", () => {
    expect(inlineDiff("postgres://a:5432/db", "postgres://b:5432/db")).toEqual({ prefix: "postgres://", removed: "a", added: "b", suffix: ":5432/db" });
    expect(inlineDiff("", "x")).toEqual({ prefix: "", removed: "", added: "x", suffix: "" });
    expect(inlineDiff("aaa", "aa")).toEqual({ prefix: "aa", removed: "a", added: "", suffix: "" });
  });
});
