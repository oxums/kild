import { describe, expect, it } from "vitest";
import { isMcpClient, MCP_CLIENTS, mcpSnippet, mcpUrl } from "./mcp";

const origin = "https://kild.example.com/";

describe("mcpUrl", () => {
  it("is the endpoint with only the options that are on", () => {
    expect(mcpUrl({ origin })).toBe("https://kild.example.com/mcp");
    expect(mcpUrl({ origin, projectId: "prj_1", readOnly: true, allOperations: true })).toBe("https://kild.example.com/mcp?project=prj_1&read_only=1&tools=operations");
  });
});

describe("mcpSnippet", () => {
  it("never holds a token, and every JSON one parses", () => {
    for (const { value } of MCP_CLIENTS) {
      const s = mcpSnippet(value, { origin, readOnly: true });
      expect(s.code).toContain("https://kild.example.com/mcp?read_only=1");
      expect(s.code).not.toMatch(/kild_pat_/);
      if (s.code.startsWith("{")) expect(() => JSON.parse(s.code)).not.toThrow();
    }
  });

  it("uses each client's own way of passing the header", () => {
    expect(mcpSnippet("claude-code", { origin }).code).toBe('claude mcp add --transport http kild "https://kild.example.com/mcp" --header "Authorization: Bearer $KILD_TOKEN"');
    expect(JSON.parse(mcpSnippet("cursor", { origin }).code).mcpServers.kild.headers.Authorization).toBe("Bearer ${env:KILD_TOKEN}");
    const vs = JSON.parse(mcpSnippet("vscode", { origin, name: "prod" }).code);
    expect(vs.servers.prod).toMatchObject({ type: "http", headers: { Authorization: "Bearer ${input:prod-token}" } });
    expect(vs.inputs[0]).toMatchObject({ id: "prod-token", password: true });
    expect(JSON.parse(mcpSnippet("claude-desktop", { origin }).code).mcpServers.kild.args).toContain("Authorization:${KILD_AUTH}");
    expect(mcpSnippet("codex", { origin, envVar: "K" }).code).toContain('bearer_token_env_var = "K"');
  });

  it("knows its clients", () => {
    expect(isMcpClient("cursor")).toBe(true);
    expect(isMcpClient("emacs")).toBe(false);
  });
});
