import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { createMockSuperuser } from "@/mock/superuser";
import { mockServer, startMock, stopMock } from "@/mock/index";
import { safeUrl } from "./logic";

describe("superuser logic", () => {
  it("opens only http(s) links", () => {
    expect(safeUrl("https://pb.example.com/_/#/pbinstall/x")).toBe("https://pb.example.com/_/#/pbinstall/x");
    expect(safeUrl("javascript:alert(1)")).toBeNull();
    expect(safeUrl("data:text/html,hi")).toBeNull();
    expect(safeUrl("not a url")).toBeNull();
    expect(safeUrl(undefined)).toBeNull();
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
});
