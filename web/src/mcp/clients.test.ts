// What each client gets, against its own documentation (opened 2026-12-27; the
// pages are noted in clients.ts). A format that changes there changes here.
import { describe, expect, it } from "vitest";
import { CLIENTS, endpointOrigin, fileSecret, isTokenOf, mcpUrl, primary, quote, reach, safeEnvVar, safeName, saveCommand, secretFor, systemGuess, tokenName, type ClientId, type McpOptions } from "./clients";

const base: McpOptions = { origin: "https://kild.example.com/", system: "mac", secret: "env", name: "kild", envVar: "KILD_MCP_TOKEN" };
const url = "https://kild.example.com/mcp";
const get = (id: ClientId) => CLIENTS.find((c) => c.id === id)!;
const cmd = (id: ClientId, o: Partial<McpOptions> = {}) => get(id).command!({ ...base, ...o });
const file = (id: ClientId, o: Partial<McpOptions> = {}) => get(id).file({ ...base, ...o });
const parsed = (id: ClientId, o: Partial<McpOptions> = {}) => JSON.parse(file(id, o).code) as unknown;
const SECRET = "kild_pat_abc123";
// What is pasted is checked: the clipboard often still holds the command.
const NOT_SH = "echo 'That is not a Kild token (it starts with kild_). Copy the token, then run this again.'";
const NOT_PS = "else { 'That is not a Kild token (it starts with kild_). Copy the token, then run this again.' }";

describe("the endpoint", () => {
  it("has only the options that are on", () => {
    expect(mcpUrl(base)).toBe(url);
    expect(mcpUrl({ ...base, projectId: "prj_1", readOnly: true, allOperations: true })).toBe(`${url}?project=prj_1&read_only=1&tools=operations`);
  });
  it("never has an & on Windows, where npm's .cmd shims split the command at it", () => {
    for (const system of ["powershell", "cmd"] as const) {
      expect(mcpUrl({ ...base, system, projectId: "prj_1", readOnly: true, allOperations: true })).toBe(`${url}?options=project:prj_1,read_only,operations`);
      expect(mcpUrl({ ...base, system, readOnly: true })).toBe(`${url}?read_only=1`);
    }
  });
});

describe("commands, per shell", () => {
  it("Claude Code", () => {
    expect(cmd("claude-code")).toBe(`claude mcp add --transport http --scope user kild '${url}' --header 'Authorization: Bearer \${KILD_MCP_TOKEN}'`);
    expect(cmd("claude-code", { system: "powershell" })).toBe(cmd("claude-code"));
    expect(cmd("claude-code", { system: "cmd" })).toBe(`claude mcp add --transport http --scope user kild "${url}" --header "Authorization: Bearer \${KILD_MCP_TOKEN}"`);
    expect(cmd("claude-code", { secret: "ask" })).toBe(`printf 'Kild token: '; read -rs T; echo; case "$T" in kild_*) claude mcp add --transport http --scope user kild '${url}' --header "Authorization: Bearer $T";; *) ${NOT_SH};; esac; unset T`);
    expect(cmd("claude-code", { secret: "ask", system: "powershell" })).toBe(
      `$t = [Net.NetworkCredential]::new('', (Read-Host 'Kild token' -AsSecureString)).Password; if ($t -like 'kild_*') { claude mcp add --transport http --scope user kild '${url}' --header ('Authorization: Bearer ' + $t) } ${NOT_PS}; Remove-Variable t`,
    );
    expect(cmd("claude-code", { secret: "inline", token: SECRET })).toBe(`claude mcp add --transport http --scope user kild '${url}' --header 'Authorization: Bearer ${SECRET}'`);
  });
  it("in cmd, the asking command is one double-quoted PowerShell line with no double quote inside", () => {
    for (const c of CLIENTS.filter((x) => x.command && x.secrets.includes("ask"))) {
      const m = /^powershell -NoProfile -ExecutionPolicy Bypass -Command "(.*)"$/.exec(c.command!({ ...base, system: "cmd", secret: "ask" }));
      expect(m?.[1], c.id).toBeTruthy();
      expect(m![1], c.id).not.toContain('"');
    }
  });
  it("Codex takes the variable's name", () => {
    expect(cmd("codex")).toBe(`codex mcp add kild --url '${url}' --bearer-token-env-var KILD_MCP_TOKEN`);
  });
  it("Gemini CLI", () => {
    expect(cmd("gemini")).toBe(`gemini mcp add --transport http --scope user kild '${url}' --header 'Authorization: Bearer \${KILD_MCP_TOKEN}'`);
  });
  it("OpenCode writes headers as KEY=VALUE and variables as {env:}", () => {
    expect(cmd("opencode")).toBe(`opencode mcp add kild --global --url '${url}' --header 'Authorization=Bearer {env:KILD_MCP_TOKEN}'`);
  });
  it("Cline has no variables", () => {
    expect(cmd("cline", { secret: "ask" })).toBe(`printf 'Kild token: '; read -rs T; echo; case "$T" in kild_*) cline mcp add kild '${url}' --transport http --header "Authorization: Bearer $T" --yes;; *) ${NOT_SH};; esac; unset T`);
    expect(get("cline").secrets).not.toContain("env");
  });
});

describe("files", () => {
  const headers = (v: string) => ({ Authorization: `Bearer ${v}` });
  it("Claude Code's .mcp.json", () => expect(parsed("claude-code")).toEqual({ mcpServers: { kild: { type: "http", url, headers: headers("${KILD_MCP_TOKEN}") } } }));
  it("Codex's config.toml", () => {
    expect(file("codex").code).toBe(`[mcp_servers.kild]\nurl = "${url}"\nbearer_token_env_var = "KILD_MCP_TOKEN"`);
    expect(file("codex", { secret: "inline", token: SECRET }).code).toBe(`[mcp_servers.kild]\nurl = "${url}"\nhttp_headers = { Authorization = "Bearer ${SECRET}" }`);
  });
  it("Cursor", () => expect(parsed("cursor")).toEqual({ mcpServers: { kild: { url, headers: headers("${env:KILD_MCP_TOKEN}") } } }));
  it("VS Code", () => expect(parsed("vscode")).toEqual({ mcpServers: { kild: { type: "http", url, headers: headers("${KILD_MCP_TOKEN}"), tools: ["*"] } } }));
  it("Gemini CLI", () => expect(parsed("gemini")).toEqual({ mcpServers: { kild: { httpUrl: url, headers: headers("${KILD_MCP_TOKEN}") } } }));
  it("OpenCode", () => expect(parsed("opencode")).toMatchObject({ mcp: { servers: { kild: { type: "remote", url, oauth: false, headers: headers("{env:KILD_MCP_TOKEN}") } } } }));
  it("Claude Desktop, through mcp-remote", () => {
    const o = { secret: "inline", token: SECRET } as const;
    expect(parsed("claude-desktop", o)).toEqual({ mcpServers: { kild: { command: "npx", args: ["-y", "mcp-remote", url, "--header", "Authorization:${KILD_AUTH}", "--no-oauth"], env: { KILD_AUTH: `Bearer ${SECRET}` } } } });
    expect(file("claude-desktop", { ...o, origin: "http://10.0.0.5:8080" }).code).toContain("--allow-http");
    expect(file("claude-desktop", { system: "linux" }).path).toBe("~/.config/Claude/claude_desktop_config.json");
    expect(file("claude-desktop", { system: "cmd" }).path).toBe("%APPDATA%\\Claude\\claude_desktop_config.json");
  });
  it("Windsurf, Zed, Cline, Junie and Warp take the token itself", () => {
    const o = { secret: "inline", token: SECRET } as const;
    expect(parsed("windsurf", o)).toEqual({ mcpServers: { kild: { url, transport: "http", headers: headers(SECRET) } } });
    expect(parsed("zed", o)).toEqual({ context_servers: { kild: { url, headers: headers(SECRET) } } });
    expect(parsed("cline", o)).toEqual({ mcpServers: { kild: { type: "streamableHttp", url, headers: headers(SECRET) } } });
    expect(parsed("junie", o)).toEqual({ mcpServers: { kild: { url, headers: headers(SECRET) } } });
    expect(parsed("warp", o)).toEqual({ mcpServers: { kild: { url, headers: headers(SECRET) } } });
  });
  it("Goose's YAML", () => {
    expect(file("goose", { secret: "inline", token: SECRET }).code).toBe(
      `extensions:\n  kild:\n    type: streamable_http\n    name: kild\n    enabled: true\n    uri: "${url}"\n    headers:\n      Authorization: "Bearer ${SECRET}"\n    timeout: 300`,
    );
  });
  it("another agent gets the endpoint and the header", () => expect(file("other", { secret: "inline" }).code).toBe(`${url}\nAuthorization: Bearer <your Kild token>`));
});

describe("one-click links", () => {
  it("Cursor: the name and the server as base64 JSON", () => {
    const u = new URL(get("cursor").link!(base));
    expect(u.href.startsWith("cursor://anysphere.cursor-deeplink/mcp/install?name=kild&config=")).toBe(true);
    expect(JSON.parse(atob(u.searchParams.get("config")!))).toEqual({ url, headers: { Authorization: "Bearer ${env:KILD_MCP_TOKEN}" } });
  });
  it("VS Code: the server as encoded JSON", () => {
    const l = get("vscode").link!(base);
    expect(l.startsWith("vscode:mcp/install?%7B")).toBe(true);
    expect(JSON.parse(decodeURIComponent(l.slice("vscode:mcp/install?".length)))).toEqual({ name: "kild", type: "http", url, headers: { Authorization: "Bearer ${env:KILD_MCP_TOKEN}" } });
  });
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
  it("is asked for, not written, when it is saved as a variable", () => {
    const sh = (rc: string) =>
      `printf 'Kild token: '; read -rs T; echo; case "$T" in kild_*) export KILD_MCP_TOKEN="$T"; (umask 077; printf 'export KILD_MCP_TOKEN=%s\\n' "$T" > ~/.kild_mcp_token); ${rc}; case "$SHELL" in *zsh) rc=~/.zshrc;; esac; grep -qs '.kild_mcp_token' "$rc" || printf '\\n. ~/.kild_mcp_token\\n' >> "$rc";; *) ${NOT_SH};; esac; unset T`;
    expect(saveCommand("linux", "KILD_MCP_TOKEN")).toBe(sh("rc=~/.bashrc"));
    expect(saveCommand("mac", "KILD_MCP_TOKEN")).toBe(sh('rc=~/.bash_profile; [ -f "$rc" ] || rc=~/.profile'));
    expect(saveCommand("powershell", "KILD_MCP_TOKEN")).toBe(
      `$t = [Net.NetworkCredential]::new('', (Read-Host 'Kild token' -AsSecureString)).Password; if ($t -like 'kild_*') { [Environment]::SetEnvironmentVariable('KILD_MCP_TOKEN', $t, 'User'); $env:KILD_MCP_TOKEN = $t } ${NOT_PS}; Remove-Variable t`,
    );
    expect(saveCommand("cmd", "X").slice(1, -1).split('"')).toHaveLength(2);
  });
  it("never goes into Claude Code's file, which is in a repository", () => {
    const c = get("claude-code");
    expect(c.file({ ...base, secret: "inline", token: SECRET }).code).not.toContain(SECRET);
    expect(fileSecret(c, "inline")).toBe("env");
    expect(fileSecret(get("gemini"), "ask")).toBe("env");
    expect(fileSecret(get("cline"), "ask")).toBe("inline");
    expect(fileSecret(get("codex"), "inline")).toBe("inline");
  });
  it("falls back to a way the client has", () => {
    expect(secretFor(get("codex"), "ask")).toBe("env");
    expect(secretFor(get("zed"), "ask")).toBe("inline");
    expect(secretFor(get("gemini"), "env")).toBe("env");
  });
  it("is named after the client, so its row finds it again", () => {
    const c = get("claude-code");
    expect(tokenName(c, "shop")).toBe("Claude Code for shop");
    expect(isTokenOf(c, tokenName(c, "shop")) && isTokenOf(c, "Claude Code")).toBe(true);
    expect(isTokenOf(c, "Claude Code Review") || isTokenOf(c, "Codex")).toBe(false);
    expect(tokenName(c, "x".repeat(300))).toHaveLength(200);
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

describe("the address", () => {
  it("prefers https when the page was opened without it", () => {
    expect(endpointOrigin("http://10.0.0.5:8080", "https://kild.example.com/")).toBe("https://kild.example.com");
    expect(endpointOrigin("https://kild.lan", "https://kild.example.com")).toBe("https://kild.lan");
    for (const none of ["", "https://", undefined]) expect(endpointOrigin("http://10.0.0.5:8080", none)).toBe("http://10.0.0.5:8080");
  });
  it("knows what a cloud agent can't reach", () => {
    for (const h of ["http://localhost:8080", "http://127.0.0.1", "http://[::1]:80", "https://kild.localhost"]) expect(reach(h), h).toBe("loopback");
    for (const h of ["http://10.1.2.3", "http://192.168.1.4:80", "http://172.20.0.1", "http://100.101.102.103", "http://[fd00::1]", "https://kild.local", "http://homeserver"]) expect(reach(h), h).toBe("private");
    for (const h of ["https://kild.example.com", "http://172.32.0.1", "http://100.128.0.1", "http://8.8.8.8", "https://kild.tail1.ts.net"]) expect(reach(h), h).toBe("unknown");
  });
  it("picks the visitor's system", () => {
    expect(systemGuess({ platform: "Win32", userAgent: "" })).toBe("powershell");
    expect(systemGuess({ platform: "MacIntel", userAgent: "" })).toBe("mac");
    expect(systemGuess({ platform: "Linux x86_64", userAgent: "" })).toBe("linux");
  });
});
