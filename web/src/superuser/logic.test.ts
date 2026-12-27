import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { ApiError } from "@/api/api";
import { parseJsonField, sameJson } from "@/forms/json";
import { createMockSuperuser } from "@/mock/superuser";
import { mockServer, startMock, stopMock } from "@/mock/index";
import { hasSuperuserSetup, hintOf, problemOf, safeUrl, showSuperuser } from "./logic";

describe("superuser logic", () => {
  it("opens only http(s) links", () => {
    expect(safeUrl("https://pb.example.com/_/#/pbinstall/x")).toBe("https://pb.example.com/_/#/pbinstall/x");
    expect(safeUrl("javascript:alert(1)")).toBeNull();
    expect(safeUrl("data:text/html,hi")).toBeNull();
    expect(safeUrl("not a url")).toBeNull();
    expect(safeUrl(undefined)).toBeNull();
  });

  it("knows which resources have a setup", () => {
    expect(hasSuperuserSetup({ superuserSetup: { kind: "url", from: [{ env: { url: "X" } }] } })).toBe(true);
    expect(hasSuperuserSetup({ superuserSetup: { kind: "url", from: [] } })).toBe(false);
    expect(hasSuperuserSetup({})).toBe(false);
    expect(hasSuperuserSetup(undefined)).toBe(false);
  });

  it("leaves out that the login is only the first one, and keeps what signing in needs", () => {
    expect(hintOf("Set on the first start only. After you change the password in Grafana, this one no longer works.")).toBe("");
    expect(hintOf("Signs in to the management UI and AMQP. Created on the first start only: later changes are made in the UI (Admin › Users).")).toBe("Signs in to the management UI and AMQP.");
    expect(hintOf("Sign in to the dashboard at /_/.")).toBe("Sign in to the dashboard at /_/.");
    expect(hintOf(undefined)).toBe("");
  });

  it("doesn't retry answers that won't change", () => {
    expect(problemOf(new ApiError(403, "Needs edit", "Ask an owner", "forbidden")).final).toBe(true);
    expect(problemOf(new ApiError(429, "Too many", "Wait", "rate_limited", 12))).toMatchObject({ final: true, retryAfter: 12 });
    expect(problemOf(new Error("offline")).final).toBe(false);
  });
});

describe("json widget parser", () => {
  it("parses objects, clears on empty, never passes garbage", () => {
    expect(parseJsonField('{"kind": "url"}', "object")).toEqual({ value: { kind: "url" } });
    expect(parseJsonField("  \n", "object")).toEqual({ value: undefined });
    expect(parseJsonField("{kind: 1}", "object")).toHaveProperty("error");
    expect(parseJsonField("[1]", "object")).toEqual({ error: "This needs a JSON object: wrap it in { }." });
    expect(parseJsonField("null", "object")).toHaveProperty("error");
    expect(sameJson('{ "a": 1 }', { a: 1 })).toBe(true);
    expect(sameJson('{ "a": 1', { a: 1 })).toBe(false);
  });
});

describe("mock superuser backend", () => {
  beforeEach(() => sessionStorage.clear());
  afterEach(() => stopMock());
  const setup = () => {
    startMock();
    return createMockSuperuser(mockServer()!, async () => {});
  };

  it("lists what it found without the values, reveals on request", async () => {
    const api = setup();
    const v = await api.get("res_web");
    expect(v).toMatchObject({ configured: true, found: true, revealed: false, has: ["user", "password"], source: { type: "env" } });
    expect(v.user).toBe("admin@example.com"); // the user name comes without reveal
    expect(v.password).toBeUndefined();
    expect(v.sources?.map((s) => s.status)).toEqual(["found", "skipped", "manual"]);
    expect(await api.get("res_web", { reveal: true })).toMatchObject({ revealed: true, user: "admin@example.com" });
  });

  it("runs a command source and explains sealed variables", async () => {
    const api = setup();
    const run = await api.run("res_web");
    expect(run).toMatchObject({ found: true, revealed: true, source: { type: "command", index: 2 } });
    expect(run.password).toBeTruthy();
    await expect(api.run("res_web", 0)).rejects.toMatchObject({ status: 422, code: "not_a_command" });
    const pg = await api.get("res_pg");
    expect(pg.found).toBe(false);
    expect(pg.reason).toMatch(/POSTGRES_PASSWORD is sealed/);
  });
});

describe("showSuperuser", () => {
  const config = { superuserSetup: { kind: "url", from: [{ env: { url: "X" } }] } };
  it("waits for a deployment", () => {
    expect(showSuperuser({ config })).toBe(false);
    expect(showSuperuser({ config, status: { state: "active" } })).toBe(true);
    expect(showSuperuser({ status: { state: "active" } })).toBe(false);
  });
});
