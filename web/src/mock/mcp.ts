// GET /v1/mcp in the mock (?mock=1): the server's curated list, shortened, and
// the settings an admin sees above it (core/api/ops_mcp.go).
import type { McpApi, McpInfo } from "@/mcp/api";
import { resolvedSetting } from "@/settings/store";
import type { SettingDef } from "@/settings/types";

const READS: [string, string][] = [
  ["list-projects", "List projects"],
  ["list-environments", "List a project's environments"],
  ["get-environment-view", "Get an environment's services and their state"],
  ["list-environment-deployments", "List an environment's deployments"],
  ["get-deployment", "Get a deployment"],
  ["resource-logs", "Read a service's logs"],
  ["search-project-logs", "Search a project's logs"],
  ["query-telemetry", "Query logs, metrics and traces"],
  ["resource-variables", "List a service's variables"],
  ["explain-error", "Explain an error"],
  ["search-operations", "Find an API operation"],
  ["check-deployment", "Check a deployment"],
];
const RISKY = ["discard-change", "apply-changeset", "rollback-deployment", "call-operation"];
const WRITES: [string, string][] = [
  ["stage-change", "Stage a change"],
  ["discard-change", "Discard a staged change"],
  ["apply-changeset", "Apply the staged changes"],
  ["deploy-template", "Deploy a template"],
  ["redeploy-resource", "Redeploy a service"],
  ["rollback-deployment", "Roll back to a deployment"],
  ["call-operation", "Call an API operation"],
];

const base = { group: "MCP", client: false };
export const mcpMockDefs: SettingDef[] = [
  { ...base, scopes: ["instance"], key: "mcp.enabled", kind: "bool", default: true, title: "MCP server", description: "Kild's API as MCP tools at /mcp, for Claude Code, Claude Desktop and other agents. Callers use a Kild token; its scopes decide what the tools may do." },
  { ...base, scopes: ["instance"], key: "mcp.tools.mode", kind: "enum", default: "curated", options: ["curated", "operations"], title: "Tool set", description: "curated: a short list with a search that reaches every other operation. operations: every API operation as its own tool." },
];

export function mockMcp(): McpApi {
  return {
    info: async ({ allOperations, readOnly }): Promise<McpInfo> => {
      await new Promise((r) => setTimeout(r, 150));
      const tools = [...READS.map(([name, title]) => ({ name, title, readOnly: true, destructive: false })), ...(readOnly ? [{ name: "call-operation", title: "Call an API operation", readOnly: true, destructive: false }] : WRITES.map(([name, title]) => ({ name, title, readOnly: false, destructive: RISKY.includes(name) })))];
      const operations = readOnly ? 75 : 178;
      return {
        enabled: resolvedSetting("mcp.enabled")?.value !== false,
        publicUrl: "",
        mode: allOperations ? "operations" : "curated",
        tools: allOperations ? Array.from({ length: operations }, (_, i) => tools[i] ?? { name: `operation-${i}`, title: `Operation ${i}`, readOnly: readOnly || i % 2 === 0, destructive: false }) : tools,
        operations,
      };
    },
  };
}
