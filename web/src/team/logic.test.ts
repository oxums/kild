import { describe, expect, it } from "vitest";
import { adminsAfter, afterSignIn, dropLeftover, formatDim, leftoverSummary, leftoverWho, grantText, initials, meter, ownedRows, parseDim, parseDomains, parseInviteToken, parsePasswordToken, safeRedirect, ssoStartUrl, validateMappings, hasErrors } from "./logic";

describe("parseInviteToken", () => {
  it("reads #token=", () => expect(parseInviteToken("#token=kild_inv_abc-DEF_123")).toBe("kild_inv_abc-DEF_123"));
  it("reads a bare token and trims", () => expect(parseInviteToken("#kild_inv_xyz ")).toBe("kild_inv_xyz"));
  it("ignores other params", () => expect(parseInviteToken("#foo=1&token=kild_inv_q")).toBe("kild_inv_q"));
  it("rejects junk", () => {
    expect(parseInviteToken("")).toBeNull();
    expect(parseInviteToken("#token=")).toBeNull();
    expect(parseInviteToken("#token=kild_pat_abc")).toBeNull();
    expect(parseInviteToken("#token=kild_inv_<script>")).toBeNull();
  });
});

it("parsePasswordToken takes password links and nothing else", () => {
  expect(parsePasswordToken("#token=kild_pwd_abc")).toBe("kild_pwd_abc");
  expect(parsePasswordToken("#token=kild_inv_abc")).toBeNull();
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
  it("keeps same-origin paths", () => {
    expect(safeRedirect("/team?tab=sso")).toBe("/team?tab=sso");
    expect(safeRedirect("/invite")).toBe("/invite");
  });
  it("refuses other origins and tricks", () => {
    for (const bad of ["https://evil.com", "//evil.com", "/\\evil.com", "/.//evil.com", "/a/..//evil.com?x=1", "/.\\\\evil.com", "javascript:alert(1)", "evil", "/a\nb", "", undefined]) expect(safeRedirect(bad as string)).toBe("/");
  });
  it("drops the fragment", () => expect(safeRedirect("/invite#token=x")).toBe("/invite"));
  it("builds start urls", () => {
    expect(ssoStartUrl("prov 1", "/team")).toBe("/v1/sso/prov%201/start?redirect=%2Fteam");
    expect(ssoStartUrl("p", "https://evil.com", true)).toBe("/v1/sso/p/start?redirect=%2F&link=true");
  });
});

describe("meter", () => {
  it("unlimited at 0", () => expect(meter(5, 0).tone).toBe("unlimited"));
  it("tones", () => {
    expect(meter(1, 10)).toEqual({ fill: 0.1, tone: "ok", pct: 10 });
    expect(meter(8, 10).tone).toBe("warn");
    expect(meter(10, 10).tone).toBe("over");
    expect(meter(15, 10)).toEqual({ fill: 1, tone: "over", pct: 150 });
    expect(meter(-1, 10).fill).toBe(0);
  });
});

describe("parseDim / formatDim", () => {
  it("bytes", () => {
    expect(parseDim("10gb", "bytes")).toBe(10 * 1024 ** 3);
    expect(parseDim("512 MiB", "bytes")).toBe(512 * 1024 ** 2);
    expect(parseDim("2", "bytes")).toBe(2 * 1024 ** 3);
    expect(parseDim("lots", "bytes")).toBeNull();
    expect(formatDim(2 * 1024 ** 3, "bytes")).toBe("2.0gb");
  });
  it("cpu", () => {
    expect(parseDim("1.5", "vCPU")).toBe(1.5);
    expect(parseDim("500m", "vCPU")).toBe(0.5);
    expect(formatDim(1.5, "vCPU")).toBe("1.5");
    expect(formatDim(2, "vCPU")).toBe("2");
  });
  it("counts and unlimited", () => {
    expect(parseDim("12")).toBe(12);
    expect(parseDim("1.5")).toBeNull();
    expect(parseDim("")).toBe(0);
    expect(parseDim("unlimited", "bytes")).toBe(0);
  });
});

describe("validateMappings", () => {
  const ws = [{ id: "ws1" }];
  it("accepts good rows", () => {
    const es = validateMappings([{ group: "eng", scope: "workspace", workspaceId: "ws1", role: "deployer" }, { group: "ops", scope: "instance", role: "admin" }], ws);
    expect(hasErrors(es)).toBe(false);
  });
  it("flags each problem", () => {
    const es = validateMappings(
      [
        { group: "", scope: "instance", role: "owner" },
        { group: "eng", scope: "workspace", role: "admin" },
        { group: "x", scope: "workspace", workspaceId: "gone", role: "admin" },
        { group: "x", scope: "workspace", workspaceId: "gone", role: "admin" },
      ],
      ws,
    );
    expect(es[0]).toEqual({ group: expect.any(String), role: expect.any(String) });
    expect(es[1]!.workspace).toBe("Pick a workspace");
    expect(es[2]!.workspace).toMatch(/no longer exists/);
    expect(es[3]!.group).toBe("Same as mapping 3");
  });
});

describe("misc", () => {
  it("parses domains", () => expect(parseDomains("Example.com, @acme.io; bad_domain example.com")).toEqual({ domains: ["example.com", "acme.io"], invalid: ["bad_domain"] }));
  it("initials", () => {
    expect(initials("Grace Hopper", "g@x")).toBe("GH");
    expect(initials("", "ada.lovelace@x.io")).toBe("AL");
  });
  it("counts admins after a change", () => {
    const m = [
      { userId: "a", role: "admin" },
      { userId: "b", role: "member" },
    ];
    expect(adminsAfter(m, "a", "member")).toBe(0);
    expect(adminsAfter(m, "b", "admin")).toBe(2);
    expect(adminsAfter(m, "a")).toBe(0);
  });
  it("describes grants", () => {
    expect(grantText({ workspaceRole: "deployer", workspaceName: "Acme", instanceRole: "user" })).toBe("Deployer in Acme");
    expect(grantText({ instanceRole: "user" })).toBe("An account on this instance");
  });
});

describe("ownedRows", () => {
  it("hides kinds the user has none of", () => {
    expect(ownedRows({ gitCredentials: 2, aiKeys: 0 }).map((r) => [r.key, r.count])).toEqual([["gitCredentials", 2]]);
    expect(ownedRows({ gitCredentials: 0, aiKeys: 0 })).toEqual([]);
  });
  it("keeps every row, without counts, when counting failed", () => {
    expect(ownedRows(null).map((r) => [r.key, r.count])).toEqual([["gitCredentials", undefined], ["aiKeys", undefined]]);
  });
});

describe("leftovers", () => {
  const rec = (id: string, kind: "git_credential" | "ai_key") => ({ id, kind, label: id, createdAt: "2026-01-01T00:00:00Z" });
  const list = [
    { userId: "usr_a", email: "a@example.com", gitCredentials: 1, aiKeys: 1, records: [rec("usr_a:github.com", "git_credential"), rec("usr_a:openai", "ai_key")] },
    { userId: "usr_b", gitCredentials: 0, aiKeys: 1, records: [rec("usr_b:openai", "ai_key")] },
  ];
  it("names a former user by name, email, then id", () => {
    expect(leftoverWho({ userId: "usr_a", name: "Ada", email: "a@example.com" })).toBe("Ada");
    expect(leftoverWho(list[0]!)).toBe("a@example.com");
    expect(leftoverWho(list[1]!)).toBe("usr_b");
  });
  it("summarises counts, skipping zeros", () => {
    expect(leftoverSummary({ gitCredentials: 2, aiKeys: 1 })).toBe("2 git credentials · 1 AI key");
    expect(leftoverSummary({ gitCredentials: 0, aiKeys: 3 })).toBe("3 AI keys");
  });
  it("drops one record and recounts", () => {
    const out = dropLeftover(list, "usr_a", "usr_a:openai");
    expect(out.map((o) => [o.userId, o.gitCredentials, o.aiKeys, o.records.length])).toEqual([["usr_a", 1, 0, 1], ["usr_b", 0, 1, 1]]);
  });
  it("drops the user with their last record, or all at once", () => {
    expect(dropLeftover(list, "usr_b", "usr_b:openai").map((o) => o.userId)).toEqual(["usr_a"]);
    expect(dropLeftover(list, "usr_a").map((o) => o.userId)).toEqual(["usr_b"]);
  });
});
