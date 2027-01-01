import { describe, expect, it } from "vitest";
import { adminsAfter, afterSignIn, parseInviteToken, safeRedirect, ssoStartUrl } from "./logic";

describe("parseInviteToken", () => {
  it("rejects junk", () => {
    expect(parseInviteToken("")).toBeNull();
    expect(parseInviteToken("#token=")).toBeNull();
    expect(parseInviteToken("#token=kild_pat_abc")).toBeNull();
    expect(parseInviteToken("#token=kild_inv_<script>")).toBeNull();
  });
});

describe("afterSignIn", () => {
  it("leads to where somebody was going, on this Kild only", () => {
    expect(afterSignIn("/v1/access/authorize?rd=%2F&host=a.example.com")).toBe("/v1/access/authorize?rd=%2F&host=a.example.com");
    expect(afterSignIn("/p/prj_1/e/env_1?s=res_1")).toBe("/p/prj_1/e/env_1?s=res_1");
    expect(afterSignIn("/devices?code=x#boxes")).toBe("/devices?code=x#boxes");
    expect(afterSignIn("https://evil.com/#boxes")).toBe("/");
    for (const bad of ["https://evil.com/", "//evil.com", "/\t/evil.com", "/\\evil.com", "/signin?next=/signin", "/setup", undefined]) expect(afterSignIn(bad)).toBe("/");
  });
});

describe("safeRedirect", () => {
  it("refuses other origins and tricks", () => {
    for (const bad of ["https://evil.com", "//evil.com", "/\\evil.com", "/.//evil.com", "/a/..//evil.com?x=1", "/.\\\\evil.com", "javascript:alert(1)", "evil", "/a\nb", "", undefined]) expect(safeRedirect(bad as string)).toBe("/");
  });
  it("drops the fragment", () => expect(safeRedirect("/invite#token=x")).toBe("/invite"));
  it("builds start urls", () => {
    expect(ssoStartUrl("prov 1", "/team")).toBe("/v1/sso/prov%201/start?redirect=%2Fteam");
    expect(ssoStartUrl("p", "https://evil.com", true)).toBe("/v1/sso/p/start?redirect=%2F&link=true");
  });
});

describe("misc", () => {
  it("counts admins after a change", () => {
    const m = [
      { userId: "a", role: "admin" },
      { userId: "b", role: "member" },
    ];
    expect(adminsAfter(m, "a", "member")).toBe(0);
    expect(adminsAfter(m, "b", "admin")).toBe(2);
    expect(adminsAfter(m, "a")).toBe(0);
  });
});
