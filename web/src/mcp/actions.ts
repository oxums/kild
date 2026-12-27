// Connecting an agent from the command palette: the page, and one action per
// agent by its name. Imported once by shell/actions.ts; the page loads lazily.
import { Bot } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { router } from "@/app/router";
import { CLIENTS } from "./clients";
import { clientIcon } from "./logos";

registerActions([
  {
    id: "nav.mcp",
    title: "Connect an AI agent",
    group: "Navigate",
    icon: Bot,
    keywords: ["mcp", "mcp server", "model context protocol", "agent", "tools", "claude", "codex", "cursor", "copilot"],
    run: (c) => void router.navigate({ to: "/settings/mcp", search: { project: c.projectId || undefined } }),
  },
  ...CLIENTS.filter((c) => c.id !== "other").map((c) => ({
    id: `mcp.connect.${c.id}`,
    title: `Connect ${c.label} to Kild`,
    group: "AI agents",
    icon: clientIcon(c),
    keywords: ["mcp", "agent", ...(c.words?.split(" ") ?? [])],
    run: (ctx: { projectId?: string | null }) => void router.navigate({ to: "/settings/mcp", search: { client: c.id, project: ctx.projectId || undefined } }),
  })),
]);
