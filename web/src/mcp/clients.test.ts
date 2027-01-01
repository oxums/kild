// What each client gets, against its own documentation (opened 2026-12-27; the
// pages are noted in clients.ts). A format that changes there changes here.
import { describe, expect, it } from "vitest";
import { CLIENTS, fileSecret, mcpUrl, primary, quote, safeEnvVar, safeName, type ClientId, type McpOptions } from "./clients";

const base: McpOptions = { origin: "https://kild.example.com/", system: "mac", secret: "env", name: "kild", envVar: "KILD_MCP_TOKEN" };
const url = "https://kild.example.com/mcp";
const get = (id: ClientId) => CLIENTS.find((c) => c.id === id)!;
const SECRET = "kild_pat_abc123";

describe("the endpoint", () => {
  it("never has an & on Windows, where npm's .cmd shims split the command at it", () => {
    for (const system of ["powershell", "cmd"] as const) {
      expect(mcpUrl({ ...base, system, projectId: "prj_1", readOnly: true, allOperations: true })).toBe(`${url}?options=project:prj_1,read_only,operations`);
      expect(mcpUrl({ ...base, system, readOnly: true })).toBe(`${url}?read_only=1`);
    }
  });
});

describe("commands, per shell", () => {
  it("in cmd, the asking command is one double-quoted PowerShell line with no double quote inside", () => {
    for (const c of CLIENTS.filter((x) => x.command && x.secrets.includes("ask"))) {
      const m = /^powershell -NoProfile -ExecutionPolicy Bypass -Command "(.*)"$/.exec(c.command!({ ...base, system: "cmd", secret: "ask" }));
      expect(m?.[1], c.id).toBeTruthy();
      expect(m![1], c.id).not.toContain('"');
    }
  });
});

describe("one-click links", () => {
  it("never carry the token, and are not offered when the token goes into what is copied", () => {
    for (const c of CLIENTS.filter((x) => x.link)) {
      const o = { ...base, token: SECRET };
      expect(c.link!(o), c.id).not.toContain(SECRET);
      expect(atob(new URLSearchParams(c.link!(o).split("?")[1]).get("config") ?? ""), c.id).not.toContain(SECRET);
      expect(primary(c, { ...o, secret: "inline" }).kind, c.id).toBe("file");
    }
  });
});

describe("the token", () => {
  it("is only in what is copied when that was chosen", () => {
    for (const c of CLIENTS)
      for (const secret of c.secrets)
        for (const system of ["mac", "linux", "powershell", "cmd"] as const) {
          const p = primary(c, { ...base, system, secret, token: SECRET });
          expect(JSON.stringify(p).includes(SECRET), `${c.id} ${secret} ${system}`).toBe(secret === "inline");
        }
  });
  it("never goes into Claude Code's file, which is in a repository", () => {
    const c = get("claude-code");
    expect(c.file({ ...base, secret: "inline", token: SECRET }).code).not.toContain(SECRET);
    expect(fileSecret(c, "inline")).toBe("env");
    expect(fileSecret(get("gemini"), "ask")).toBe("env");
    expect(fileSecret(get("cline"), "ask")).toBe("inline");
    expect(fileSecret(get("codex"), "inline")).toBe("inline");
  });
});

describe("what people type into settings", () => {
  it("can't break out of a command or a file", () => {
    expect(safeName("my kild; rm -rf /")).toBe("my-kild-rm--rf");
    expect(safeName("  ")).toBe("kild");
    expect(safeEnvVar("A B")).toBe("KILD_MCP_TOKEN");
    expect(safeEnvVar("TOK_2")).toBe("TOK_2");
    expect(quote("mac", "it's")).toBe("'it'\\''s'");
    expect(quote("powershell", "it's")).toBe("'it''s'");
    expect(quote("cmd", 'a"b')).toBe('"a""b"');
  });
});
