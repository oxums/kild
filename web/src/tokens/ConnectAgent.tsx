// Connect an AI agent to Kild's MCP server (D157): pick the client, narrow the
// connection (a project, read only, every operation), copy the ready config.
// Patterns: Supabase's and Sentry's MCP connect pages (client tabs, URL
// options as toggles, one copyable block); the token stays out of the snippet
// (an env var or the client's own secret prompt).
import { useQuery } from "@tanstack/react-query";
import { Copy, Link, Plus } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { projectsQuery } from "@/api/queries";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { isMcpClient, MCP_CLIENTS, mcpSnippet, mcpUrl, type McpClient } from "./mcp";
import { CodeBlock } from "./parts";

const ALL = "*";

export function ConnectAgent({ onNewToken }: { onNewToken(): void }) {
  const dir = useQuery(projectsQuery).data;
  const first = useSetting("ui.tokens.mcp_client");
  const name = useSetting("ui.tokens.mcp_name");
  const envVar = useSetting("ui.tokens.mcp_env_var");
  const [client, setClient] = useState<McpClient>(isMcpClient(first) ? first : "claude-code");
  const [project, setProject] = useState(ALL);
  const [readOnly, setReadOnly] = useState(false);
  const [allOperations, setAllOperations] = useState(false);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const opts = { origin: window.location.origin, projectId: project === ALL ? undefined : project, readOnly, allOperations, name, envVar };
  const snip = mcpSnippet(client, opts);
  const label = MCP_CLIENTS.find((c) => c.value === client)?.label ?? client;
  const menu = useContextMenu((): MenuEntry[] => [
    { kind: "item", label: `Copy ${label} configuration`, icon: Copy, onSelect: () => void copy(snip.code, `${label} configuration`) },
    { kind: "item", label: "Copy endpoint URL", icon: Link, onSelect: () => void copy(mcpUrl(opts), "MCP endpoint URL") },
    { kind: "separator" },
    { kind: "item", label: "New token for the agent…", icon: Plus, onSelect: onNewToken },
  ]);

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button
    <div onContextMenu={menu} className="overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2 border-b border-line px-4 py-2.5">
        <Segmented<McpClient> value={client} onChange={setClient} size="sm" aria-label="Agent" items={MCP_CLIENTS} />
        <span className="flex-1" />
        <Select
          value={project}
          onChange={setProject}
          aria-label="Project"
          className="min-w-36"
          items={[{ value: ALL, label: "All projects" }, ...(dir?.projects ?? []).map((p) => ({ value: p.id, label: p.name }))]}
        />
        <Tip content="The agent only reads: no tool that stages, applies or deletes.">
          {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
          <label className="flex cursor-pointer items-center gap-1.5 text-xs text-fg-muted select-none">
            <Switch checked={readOnly} onCheckedChange={setReadOnly} aria-label="Read only" />
            Read only
          </label>
        </Tip>
        <Tip content="Every API operation as its own tool (about 160) instead of the short set with search. Uses much more of the agent's context.">
          {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
          <label className="flex cursor-pointer items-center gap-1.5 text-xs text-fg-muted select-none">
            <Switch checked={allOperations} onCheckedChange={setAllOperations} aria-label="Every operation as a tool" />
            Every operation
          </label>
        </Tip>
      </div>
      <motion.div layout="size" transition={spring} className="px-4 py-3">
        <AnimatePresence mode="popLayout" initial={false}>
          <motion.div
            key={client}
            initial={{ opacity: 0, y: reduce ? 0 : 4, filter: reduce ? "none" : "blur(2px)" }}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            exit={{ opacity: 0, y: reduce ? 0 : -4, filter: reduce ? "none" : "blur(2px)", transition: { duration: 0.1 } }}
            transition={spring}
          >
            <p className="mb-2 text-xs text-fg">{snip.where}</p>
            <CodeBlock code={snip.code} what={`${label} configuration`} maxHeight={320} />
            {snip.note && <p className="mt-2 text-2xs text-pretty text-fg-subtle">{snip.note}</p>}
          </motion.div>
        </AnimatePresence>
      </motion.div>
    </div>
  );
}
