// Connecting an agent from the command palette: the page, and one action per
// agent by its name. Imported once by shell/actions.ts; the page loads lazily.
import { Bot } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { router } from "@/app/router";
import { CLIENTS, type ClientId } from "./clients";
import { clientIcon } from "./logos";

/**
 * The page with this agent open and in view. Already there, the project picked
 * on it stays: the one last visited would quietly change what a token is for.
 */
async function open(projectId?: string | null, client?: ClientId) {
  const { pathname, search } = router.state.location;
  const project = pathname === "/settings/mcp" ? (search as { project?: string }).project : projectId || undefined;
  await router.navigate({ to: "/settings/mcp", search: { client, project } });
  if (client) document.getElementById(`mcp-${client}`)?.scrollIntoView({ block: "nearest" });
}

registerActions([
  {
    id: "nav.mcp",
    title: "Connect an AI agent",
    group: "Navigate",
    icon: Bot,
    keywords: ["mcp", "mcp server", "model context protocol", "agent", "tools", "claude", "codex", "cursor", "copilot"],
    run: (c) => void open(c.projectId),
  },
  ...CLIENTS.filter((c) => c.id !== "other").map((c) => ({
    id: `mcp.connect.${c.id}`,
    title: `Connect ${c.label} to Kild`,
    group: "AI agents",
    icon: clientIcon(c),
    keywords: ["mcp", "agent", ...(c.words?.split(" ") ?? [])],
    run: (ctx: { projectId?: string | null }) => void open(ctx.projectId, c.id),
  })),
]);
