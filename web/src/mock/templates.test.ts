import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { loadResolved } from "@/settings/store";
import { mockServer, startMock, stopMock } from "./index";
import { mockTemplates } from "./templates";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.mock.api_failure_rate", 0), set("ui.mock.deploy_failure_rate", 0), set("ui.mock.component_crash_every", 0)]);
});
afterEach(() => stopMock());

const ENV = "env_prod";

describe("mock templates", () => {
  it("lists the gallery, quick adds first-class databases with resolved versions", async () => {
    startMock();
    const t = mockTemplates();
    const qa = await t.list({ quickAdd: true });
    expect(qa.map((x) => x.id)).toEqual(["postgres", "redis", "mysql", "mariadb", "valkey", "mongo"]);
    expect(qa[0]!.inputs[0]!.options?.length).toBeGreaterThan(0);
    expect((await t.list({ q: "workflow" })).map((x) => x.id)).toEqual(["n8n"]);
  });

  it("renders without staging: names avoid clashes, secrets stay as written", async () => {
    startMock();
    const server = mockServer()!;
    const t = mockTemplates();
    const taken = server.draftResources(ENV).map((r) => r.name);
    const p = await t.render(ENV, { templateId: "postgres", name: taken[0] });
    expect(p.resources[0]!.name).toBe(`${taken[0]}-2`);
    expect(p.resources[0]!.variables?.POSTGRES_PASSWORD).toBe("${{ secret(32) }}");
    expect(p.resources.at(-1)).toMatchObject({ kind: "volume" });
    expect(server.draftResources(ENV).length).toBe(taken.length);
    await expect(t.render(ENV, { templateId: "pgweb" })).rejects.toMatchObject({ code: "template_invalid" });
  });

  it("imports Compose with its .env and adopts databases by image", async () => {
    startMock();
    const t = mockTemplates();
    const p = await t.render(ENV, { source: "services:\n  api:\n    image: acme/api:${TAG}\n    env_file: app.env\n  db:\n    image: postgres:16\n", envFiles: { ".env": "TAG=2", "app.env": "A=1" } });
    expect(p.resources.find((r) => r.key === "api")).toMatchObject({ image: "acme/api:2", variables: { A: "1" } });
    expect(p.resources.find((r) => r.key === "db")).toMatchObject({ kind: "database" });
    expect(p.notes.join(" ")).toMatch(/generated password/);
    await expect(t.render(ENV, { source: "nope: 1" })).rejects.toMatchObject({ code: "template_invalid" });
  });

  it("deploys: stages every resource, generates secrets and connects", async () => {
    startMock();
    const server = mockServer()!;
    const t = mockTemplates();
    const api = server.draftResources(ENV).find((r) => r.kind === "service")!;
    const out = await t.deploy(ENV, { templateId: "redis", position: { x: 10, y: 20 }, connectTo: api.id });
    const redis = server.draftResources(ENV).find((r) => r.id === out.ids.redis)!;
    expect(redis.position).toEqual({ x: 10, y: 20 });
    const pass = server.draftVariables(redis.id).find((v) => v.name === "REDIS_PASSWORD")!.value!;
    expect(pass).toMatch(/^[A-Za-z0-9]{32}$/);
    expect(out.connected?.[0]?.value).toContain(".REDIS_URL }}");
    expect(server.draftVariables(api.id).some((v) => v.value?.includes(`${redis.name}.REDIS_URL`))).toBe(true);
  });

  it("imports a .env, skipping names that exist unless overwrite", async () => {
    startMock();
    const server = mockServer()!;
    const t = mockTemplates();
    const rid = server.draftResources(ENV).find((r) => r.kind === "service")!.id;
    const first = await t.importEnv(ENV, { content: "NEW_ONE=1\nTOKEN=x", resourceId: rid, sealed: ["TOKEN"] });
    expect(first.added).toEqual(["NEW_ONE", "TOKEN"]);
    expect(server.draftVariables(rid).find((v) => v.name === "TOKEN")?.sealed).toBe(true);
    expect((await t.importEnv(ENV, { content: "NEW_ONE=2", resourceId: rid })).skipped).toEqual(["NEW_ONE"]);
    await expect(t.importEnv(ENV, { content: "oops", resourceId: rid })).rejects.toMatchObject({ code: "dotenv_invalid" });
  });
});
