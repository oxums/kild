// Copy-ready configuration for connecting MCP clients to Kild's /mcp (D157).
// Formats from each client's own docs: Claude Code `claude mcp add --transport
// http … --header` (code.claude.com/docs/en/mcp), Claude Desktop through
// mcp-remote with the header in an env var (its README: no space after the
// colon, so Windows keeps it one argument), Cursor's mcp.json with
// ${env:NAME}, VS Code's mcp.json with a password input, Codex's config.toml
// with bearer_token_env_var. The token itself never goes into a snippet.

export type McpClient = "claude-code" | "claude-desktop" | "cursor" | "vscode" | "codex";

export const MCP_CLIENTS: { value: McpClient; label: string }[] = [
  { value: "claude-code", label: "Claude Code" },
  { value: "claude-desktop", label: "Claude Desktop" },
  { value: "cursor", label: "Cursor" },
  { value: "vscode", label: "VS Code" },
  { value: "codex", label: "Codex" },
];

export interface McpOptions {
  /** Where Kild is served, e.g. https://kild.example.com (no trailing slash needed). */
  origin: string;
  /** Act as if the token were bound to this project. */
  projectId?: string;
  readOnly?: boolean;
  /** Every operation as its own tool instead of the curated set. */
  allOperations?: boolean;
  /** The server's name in the client's config. */
  name?: string;
  /** The environment variable that holds the token. */
  envVar?: string;
}

export function mcpUrl(o: McpOptions): string {
  const q = new URLSearchParams();
  if (o.projectId) q.set("project", o.projectId);
  if (o.readOnly) q.set("read_only", "1");
  if (o.allOperations) q.set("tools", "operations");
  const qs = q.toString();
  return `${o.origin.replace(/\/+$/, "")}/mcp${qs ? `?${qs}` : ""}`;
}

export interface McpSnippet {
  /** Where it goes, in a few words. */
  where: string;
  code: string;
  /** What to do before or after, if anything. */
  note?: string;
}

export function mcpSnippet(client: McpClient, o: McpOptions): McpSnippet {
  const url = mcpUrl(o);
  const name = o.name || "kild";
  const env = o.envVar || "KILD_TOKEN";
  const json = (v: unknown) => JSON.stringify(v, null, 2);
  switch (client) {
    case "claude-code":
      return {
        where: "Run in a terminal",
        code: `claude mcp add --transport http ${name} "${url}" --header "Authorization: Bearer $${env}"`,
        note: `Set ${env} to your token first. Add --scope user to use it in every project.`,
      };
    case "claude-desktop":
      return {
        where: "claude_desktop_config.json (Settings › Developer › Edit Config)",
        code: json({ mcpServers: { [name]: { command: "npx", args: ["-y", "mcp-remote", url, "--header", "Authorization:${KILD_AUTH}"], env: { KILD_AUTH: "Bearer <your token>" } } } }),
        note: "Needs Node.js. Replace <your token>, then restart Claude Desktop.",
      };
    case "cursor":
      return {
        where: "~/.cursor/mcp.json, or .cursor/mcp.json in a project",
        code: json({ mcpServers: { [name]: { url, headers: { Authorization: `Bearer \${env:${env}}` } } } }),
        note: `Cursor reads the token from ${env} in its environment.`,
      };
    case "vscode":
      return {
        where: ".vscode/mcp.json, or MCP: Open User Configuration",
        code: json({
          inputs: [{ type: "promptString", id: `${name}-token`, description: "Kild token", password: true }],
          servers: { [name]: { type: "http", url, headers: { Authorization: `Bearer \${input:${name}-token}` } } },
        }),
        note: "VS Code asks for the token once and stores it encrypted.",
      };
    case "codex":
      return {
        where: "~/.codex/config.toml",
        code: `[mcp_servers.${name}]\nurl = "${url}"\nbearer_token_env_var = "${env}"`,
        note: `Codex reads the token from ${env}.`,
      };
  }
}

export function isMcpClient(v: unknown): v is McpClient {
  return MCP_CLIENTS.some((c) => c.value === v);
}
