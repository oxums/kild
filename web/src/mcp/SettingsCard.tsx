// The MCP server entry on the Settings screen: the agents that connected, and
// the way into Settings, Connect an AI agent. The mcp.* settings list under it.
import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import { tokenState } from "@/tokens/logic";
import { useNow } from "@/tokens/parts";
import { useTokens } from "@/tokens/queries";
import { buttonVariants } from "@/ui/button";
import { CLIENTS, isTokenOf } from "./clients";
import { ClientLogo } from "./logos";

export function McpSettingsCard() {
  const now = useNow();
  const tokens = useTokens().data?.filter((t) => t.lastUsedAt && tokenState(t, now) === "active");
  const connected = CLIENTS.filter((c) => tokens?.some((t) => isTokenOf(c, t.name)));
  return (
    <div className="flex items-center gap-3 px-4 py-3">
      <span className="flex min-h-5 min-w-0 flex-1 items-center gap-2 text-xs text-pretty text-fg-subtle">
        {connected.length > 0 && (
          <span className="flex shrink-0 items-center gap-1.5">
            {connected.map((c) => (
              <ClientLogo key={c.id} client={c} size={16} />
            ))}
          </span>
        )}
        <span className="min-w-0">{connected.length ? `${connected.map((c) => c.label).join(", ")} connected with your tokens.` : "Claude Code, Codex, Cursor, VS Code and others, with one command or one click."}</span>
      </span>
      <Link to="/settings/mcp" className={buttonVariants({ size: "sm" })}>
        Connect an agent <ChevronRight size={14} />
      </Link>
    </div>
  );
}
