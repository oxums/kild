import { describe, expect, it } from "vitest";
import {
  actionSuggestions,
  actionTone,
  apiParams,
  beyondRetention,
  changedKeys,
  exportUrl,
  filterOf,
  humanDuration,
  matches,
  normaliseAction,
  parseSearch,
  prettyJson,
  targetLink,
  verbOf,
  type AuditEntry,
} from "./logic";

const NOW = Date.parse("2026-12-13T12:00:00Z");
const entry = (p: Partial<AuditEntry> = {}): AuditEntry => ({
  id: "aud_1",
  seq: 1,
  time: "2026-12-13T11:00:00Z",
  actorKind: "user",
  actorId: "usr_ada",
  actorName: "ada@example.com",
  action: "member.removed",
  targetKind: "user",
  targetId: "usr_bob",
  targetName: "bob@example.com",
  workspaceId: "wsp_acme",
  ip: "203.0.113.4",
  prevHash: "",
  hash: "h",
  ...p,
});

it("finds what was done through the main instance, and drops a kind there is none of", () => {
  const s = parseSearch({ actorKind: "main", since: "2026-12-01T00:00:00Z" });
  expect(Object.fromEntries(apiParams(filterOf(s), NOW))).toEqual({ actorKind: "main", since: "2026-12-01T00:00:00.000Z" });
  expect(matches(entry({ actorKind: "main" }), s, NOW)).toBe(true);
  expect(matches(entry(), s, NOW)).toBe(false);
  expect(parseSearch({ actorKind: "toString" })).toEqual({});
});

describe("parseSearch", () => {
  it("keeps valid values and drops junk", () => {
    expect(parseSearch({ actor: " usr_ada ", action: "member.*", range: "7d", since: "nope", until: "2026-12-01T00:00:00Z", entry: "aud_1", bogus: 1, q: "" })).toEqual({
      actor: "usr_ada",
      action: "member.*",
      range: "7d",
      until: "2026-12-01T00:00:00.000Z",
      entry: "aud_1",
    });
    expect(parseSearch({ range: "2y", verify: "1" })).toEqual({ verify: true });
  });
  it("round-trips through the API query", () => {
    const s = parseSearch({ actor: "usr_ada", action: "member.", targetKind: "user", target: "usr_bob", workspaceId: "wsp_acme", projectId: "prj_x", q: "bob", entry: "aud_9" });
    const f = filterOf(s);
    expect(f).not.toHaveProperty("entry");
    expect(Object.fromEntries(apiParams(f, NOW))).toEqual({ actor: "usr_ada", action: "member.*", targetKind: "user", target: "usr_bob", workspaceId: "wsp_acme", projectId: "prj_x", q: "bob" });
  });
  it("resolves relative ranges; explicit since/until win", () => {
    expect(apiParams({ range: "1h" }, NOW).get("since")).toBe("2026-12-13T11:00:00.000Z");
    expect(apiParams({ range: "1h", since: "2026-01-01T00:00:00.000Z" }, NOW).get("since")).toBe("2026-01-01T00:00:00.000Z");
  });
});

describe("exportUrl", () => {
  it("carries the filters and the format", () => {
    expect(exportUrl({ action: "sso." }, "csv", NOW)).toBe("/v1/audit/export?action=sso.*&format=csv");
    const u = new URL(exportUrl({ actor: "usr_ada", range: "24h" }, "jsonl", NOW), "http://x");
    expect(u.pathname).toBe("/v1/audit/export");
    expect(u.searchParams.get("format")).toBe("jsonl");
    expect(u.searchParams.get("since")).toBe("2026-12-12T12:00:00.000Z");
  });
});

describe("actions", () => {
  it("normalises prefixes", () => {
    expect(normaliseAction("member.")).toBe("member.*");
    expect(normaliseAction("member.*")).toBe("member.*");
    expect(normaliseAction("member.added")).toBe("member.added");
  });
  it("colours by family, destructive verbs red", () => {
    expect(actionTone("member.added")).toBe("accent");
    expect(actionTone("member.removed")).toBe("danger");
    expect(actionTone("auth.break_glass")).toBe("danger");
    expect(actionTone("sso.provider_updated")).toBe("live");
    expect(actionTone("weird.thing")).toBe("neutral");
  });
  it("suggests prefixes and seen actions", () => {
    expect(actionSuggestions("")).toContain("member.*");
    expect(actionSuggestions("mem", ["member.added", "invite.created"])).toEqual(["member.*", "member.added"]);
    expect(actionSuggestions("member.*")).toEqual([]);
  });
  it("has a readable verb", () => expect(verbOf("member.role_changed")).toBe("role changed"));
});

describe("matches", () => {
  it("follows the server's filter rules", () => {
    const e = entry();
    expect(matches(e, {}, NOW)).toBe(true);
    expect(matches(e, { action: "member.*" }, NOW)).toBe(true);
    expect(matches(e, { action: "member." }, NOW)).toBe(true);
    expect(matches(e, { action: "member.added" }, NOW)).toBe(false);
    expect(matches(e, { actor: "usr_x" }, NOW)).toBe(false);
    expect(matches(e, { range: "1h" }, NOW)).toBe(true);
    expect(matches(entry({ time: "2026-12-13T10:00:00Z" }), { range: "1h" }, NOW)).toBe(false);
    expect(matches(e, { q: "BOB@" }, NOW)).toBe(true);
    expect(matches(e, { q: "203.0.113" }, NOW)).toBe(true);
    expect(matches(e, { workspaceId: "wsp_other" }, NOW)).toBe(false);
  });
});

describe("values", () => {
  it("pretty-prints with sorted keys", () => {
    expect(prettyJson({ b: 1, a: { d: 2, c: [{ z: 1, y: 2 }] } })).toBe(prettyJson({ a: { c: [{ y: 2, z: 1 }], d: 2 }, b: 1 }));
    expect(prettyJson(undefined)).toBeNull();
    expect(prettyJson(null)).toBeNull();
  });
  it("lists changed top-level keys", () => {
    expect(changedKeys({ role: "member", x: 1 }, { role: "admin", x: 1, y: 2 })).toEqual(["role", "y"]);
    expect(changedKeys(undefined, { a: 1 })).toEqual(["a"]);
  });
});

describe("targets and time", () => {
  it("maps targets to pages", () => {
    expect(targetLink({ targetKind: "component", targetId: "cmp_1" })).toEqual({ to: "/components/$id", params: { id: "cmp_1" } });
    expect(targetLink({ targetKind: "backup", targetId: "b" })).toEqual({ to: "/settings/backups" });
    expect(targetLink({ targetKind: "user", targetId: "u" })).toBeUndefined();
  });
  it("formats retention", () => {
    expect(humanDuration(365 * 86_400_000)).toBe("365 days");
    expect(humanDuration(6 * 3_600_000)).toBe("6 hours");
    expect(humanDuration(0)).toBe("forever");
  });
  it("knows when a window reaches past retention", () => {
    const year = 365 * 86_400_000;
    expect(beyondRetention({}, year, NOW)).toBe(true);
    expect(beyondRetention({ range: "7d" }, year, NOW)).toBe(false);
    expect(beyondRetention({}, 0, NOW)).toBe(false);
  });
});
