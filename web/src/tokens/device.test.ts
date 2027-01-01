import { describe, expect, it } from "vitest";
import { cleanCode, codeFromParam, codeProblem, formatCode, networkHint, withinScopes } from "./device";

describe("user codes", () => {
  it("takes codes of every length auth.cli.user_code_length allows, with the dash where the terminal has it", () => {
    expect(codeFromParam("WDJ-BMJ")).toBe("WDJ-BMJ");
    expect(codeFromParam("WDJB-MJH")).toBe("WDJB-MJH");
    expect(codeFromParam("WDJBMJ-HTWDJB")).toBe("WDJBMJ-HTWDJB");
    expect(codeFromParam("WDJBMJ-HTWDJBM")).toBeNull();
    expect(cleanCode("wdjb-mjht-wd", 10).letters).toBe("WDJBMJHTWD");
    expect(formatCode("WDJBMJ", 10)).toBe("WDJBM-J");
    expect(codeProblem("WDJBMJHT", "", 10)).toBe("2 more letters");
    expect(codeProblem("WDJBMJ", "", 6)).toBeNull();
    expect(cleanCode("482915-073642", 6).letters).toBe("482915073642");
  });
});

describe("who is asking", () => {
  it("warns only for a different network", () => {
    expect(networkHint("same_address")).toEqual({ tone: "ok", text: "Same address as you" });
    expect(networkHint("same_network").tone).toBe("ok");
    expect(networkHint("different_network").tone).toBe("warn");
  });
});

describe("narrowing", () => {
  it("only narrows the requested scopes", () => {
    expect(withinScopes(["read"], [])).toBe(true);
    expect(withinScopes([], ["read"])).toBe(false);
    expect(withinScopes(["deploy", "read"], ["read"])).toBe(false);
    expect(withinScopes(["read"], ["read", "deploy"])).toBe(true);
  });
});
