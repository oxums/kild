import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { loadResolved } from "@/settings/store";
import { GITHUB_ISSUER } from "@/tokens/logic";
import { mockServer, startMock, stopMock } from "./index";
import { createMockTokens } from "./tokens";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });
const DAY = 86_400_000;

beforeEach(() => {
  sessionStorage.clear();
  vi.useFakeTimers();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0)]);
});
afterEach(() => {
  stopMock();
  vi.useRealTimers();
});

/** Settles a mock call: its latency sleep is a timer. */
async function go<T>(p: Promise<T>): Promise<T> {
  p.catch(() => {});
  await vi.advanceTimersByTimeAsync(1);
  return p;
}
async function refused(p: Promise<unknown>): Promise<ApiError> {
  try {
    await go(p);
  } catch (e) {
    return e as ApiError;
  }
  throw new Error("expected a refusal");
}

function setup() {
  startMock();
  const server = mockServer()!;
  return { api: createMockTokens(server), server };
}

describe("mock tokens", () => {
  it("seeds every type, newest first, with a GitHub trust rule", async () => {
    const { api } = setup();
    const list = await go(api.list());
    expect(new Set(list.map((t) => t.type))).toEqual(new Set(["pat", "prj", "dep", "fed"]));
    expect(list.some((t) => t.revokedAt)).toBe(true);
    const sorted = [...list].sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));
    expect(list.map((t) => t.id)).toEqual(sorted.map((t) => t.id));
    const trusts = await go(api.trusts("prj_example"));
    expect(trusts[0]!.issuer).toBe(GITHUB_ISSUER);
  });

  it("creates a token, returns the secret once and lists it on top", async () => {
    const { api } = setup();
    const r = await go(api.create({ type: "dep", name: "ci", environmentId: "env_prod", expiresAt: new Date(Date.now() + 7 * DAY).toISOString() }));
    expect(r.secret).toMatch(/^kild_dep_[0-9A-Za-z]{32}_[0-9A-Za-z]{6}$/);
    expect(r.token.hint).toBe(`…${r.secret.slice(-4)}`);
    expect(r.token.scopes).toEqual(["deploy", "read"]);
    expect((await go(api.list()))[0]!.id).toBe(r.token.id);
  });

  it("refuses deploy tokens with more than read/deploy, and lifetimes over the max", async () => {
    const { api } = setup();
    const e1 = await refused(api.create({ type: "dep", name: "x", environmentId: "env_prod", scopes: ["edit"], expiresAt: new Date(Date.now() + DAY).toISOString() }));
    expect(e1.status).toBe(422);
    expect(e1.detail).toMatch(/only read and deploy/);
    const e2 = await refused(api.create({ type: "prj", name: "x", projectId: "prj_example", expiresAt: new Date(Date.now() + 200 * DAY).toISOString() }));
    expect(e2.detail).toMatch(/at most 90 days/);
    const e3 = await refused(api.create({ type: "dep", name: "x", expiresAt: new Date(Date.now() + DAY).toISOString() }));
    expect(e3.detail).toMatch(/need an environment/);
  });

  it("rotates with a grace window, or revokes at once with 0, and refuses revoked tokens", async () => {
    const { api } = setup();
    const { token } = await go(api.create({ type: "pat", name: "r", expiresAt: new Date(Date.now() + 30 * DAY).toISOString() }));
    const r = await go(api.rotate(token.id, 3600));
    expect(r.token.id).not.toBe(token.id);
    expect(r.token.name).toBe("r");
    expect(Date.parse(r.previous.expiresAt) - Date.now()).toBeLessThanOrEqual(3600_000);
    const r2 = await go(api.rotate(r.token.id, 0));
    expect(r2.previous.revokedAt).toBeTruthy();
    const e = await refused(api.rotate(r.token.id));
    expect(e.code).toBe("token_revoked");
  });

  it("revokes", async () => {
    const { api } = setup();
    const { token } = await go(api.create({ type: "pat", name: "gone", expiresAt: new Date(Date.now() + DAY).toISOString() }));
    await go(api.revoke(token.id));
    expect((await go(api.list())).find((t) => t.id === token.id)!.revokedAt).toBeTruthy();
  });

  it("creates, updates and deletes trust rules with typed confirmation", async () => {
    const { api } = setup();
    const t = await go(api.createTrust("prj_example", { name: "shop tags", provider: "github", issuer: GITHUB_ISSUER, subject: "repo:*:ref:refs/tags/v*", claims: { repository: "acme/shop" } }));
    expect(t.audience).toBe("kild");
    expect(t.ttlSeconds).toBe(900);
    const dup = await refused(api.createTrust("prj_example", { name: "Shop Tags", issuer: GITHUB_ISSUER, subject: "repo:acme/x:*" }));
    expect(dup.status).toBe(409);
    const u = await go(api.updateTrust("prj_example", t.id, { name: "shop tags", issuer: GITHUB_ISSUER, subject: "repo:*:ref:refs/tags/v*", claims: { repository: "acme/shop" }, disabled: true }));
    expect(u.disabled).toBe(true);
    const e = await refused(api.deleteTrust("prj_example", t.id, "nope"));
    expect(e.status).toBe(428);
    expect(e.code).toBe("confirmation_required");
    await go(api.deleteTrust("prj_example", t.id, "shop tags"));
    expect((await go(api.trusts("prj_example"))).some((x) => x.id === t.id)).toBe(false);
  });

  it("refuses GitHub rules that pin no repository", async () => {
    const { api } = setup();
    const e = await refused(api.createTrust("prj_example", { name: "all of github", issuer: GITHUB_ISSUER, subject: "repo:*" }));
    expect(e.detail).toMatch(/every GitHub repository/);
  });

  it("tests an unsaved rule against claims and a JWT with verify", async () => {
    const { api } = setup();
    const rule = { name: "x", issuer: GITHUB_ISSUER, subject: "repo:*:ref:refs/heads/main", claims: { repository: "acme/shop" } };
    const ok = await go(api.testTrust("prj_example", { rule, claims: { iss: GITHUB_ISSUER, aud: "kild", sub: "repo:acme@1/shop@2:ref:refs/heads/main", repository: "acme/shop" } }));
    expect(ok.match).toBe(true);
    expect(ok.checks.map((c) => c.condition)).toEqual(["issuer", "audience", "subject", "claim:repository"]);
    const payload = btoa(JSON.stringify({ iss: GITHUB_ISSUER, aud: "kild", sub: "repo:acme/shop:ref:refs/heads/main", repository: "acme/other", exp: Math.floor(Date.now() / 1000) + 60 })).replace(/=+$/, "");
    const bad = await go(api.testTrust("prj_example", { rule, token: `e30.${payload}.invalid`, verify: true }));
    expect(bad.match).toBe(false);
    expect(bad.checks.find((c) => c.condition === "signature")!.pass).toBe(false);
    expect(bad.checks.find((c) => c.condition === "claim:repository")!.pass).toBe(false);
  });
});
