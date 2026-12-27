// GET /v1/mcp: whether /mcp is on, the address agents reach it at, and the
// tools a connection with these choices gets.
import { useQuery } from "@tanstack/react-query";
import { getMcpInfo } from "@/gen/api";
import type { McpInfo } from "@/gen/api";
import { backendOf, o } from "@/traces/http";

export type { McpInfo };
export interface McpChoices {
  allOperations: boolean;
  readOnly: boolean;
}

const live = {
  // Without "every operation" the endpoint gets no tools=, so mcp.tools.mode decides, here too.
  info: (c: McpChoices): Promise<McpInfo> => getMcpInfo({ ...o, query: { tools: c.allOperations ? "operations" : undefined, readOnly: c.readOnly } }).then((r) => r.data),
};
export type McpApi = typeof live;
export const { api: mcpApi, setOverride: setMcpApi } = backendOf<McpApi>(live, () => import("@/mock/mcp").then((m) => m.mockMcp()));

export const mcpKey = ["mcp", "info"] as const;
export const useMcpInfo = (c: McpChoices) => useQuery({ queryKey: [...mcpKey, c.allOperations, c.readOnly], queryFn: () => mcpApi.info(c), placeholderData: (was) => was });
