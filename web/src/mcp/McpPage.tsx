// Settings, Connect an AI agent (D394): one row per agent with its logo and its
// fastest way in on the row itself, and below it, opened, the four steps with
// what to do and a line that turns green when the agent has connected.
//
// Research: Supabase's MCP page (pick the project and the client; the address
// carries the choices), Sentry's (scope it to one project), Clerk's and Neon's
// installers (one command per agent), and Sentry's agent setup guide ("setup
// isn't done until a real event has reached Sentry and the user has seen it"),
// so the last step waits for the token's first use instead of ending at the
// copy. Rows open on their own and never close each other: closing one above
// would move the button under the pointer.
import { useQuery } from "@tanstack/react-query";
import { ArrowLeft, CloudOff, FolderX, LockOpen, PowerOff, ShieldAlert, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useState, type ReactNode } from "react";
import { projectsQuery } from "@/api/queries";
import { setAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { mcpRoute } from "@/app/router";
import { DocsLink } from "@/forms/widgets/common";
import { CA_FILE, isInternalHost, useLocalCa } from "@/forms/widgets/local-ca";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useIsAdmin } from "@/nodes/queries";
import { writeSetting } from "@/settings/screen-write";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { ProblemCard, problemOf } from "@/tokens/parts";
import { useTokensLive } from "@/tokens/queries";
import { Button, buttonVariants, IconButton } from "@/ui/button";
import { Disclosure } from "@/ui/disclosure";
import { FitSegmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { mcpKey, useMcpInfo, type McpInfo } from "./api";
import { ClientRow, type Choices } from "./ClientRow";
import { ACCESS, CLIENTS, endpointOrigin, isClient, reach, safeEnvVar, safeName, SYSTEMS, systemGuess, type Access, type ClientId, type System } from "./clients";

export const GUIDE = "../site/src/content/docs/guides/connect-an-ai-agent.mdx";
const LAST_CLIENT = "kild.mcp.client";
const ALL = "*";
const card = "overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]";

const lastClient = () => {
  try {
    return localStorage.getItem(LAST_CLIENT);
  } catch {
    return null; // storage is blocked: the setting's client is first
  }
};

export function McpPage() {
  const search = mcpRoute.useSearch();
  const navigate = mcpRoute.useNavigate();
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  useTokensLive();
  const dir = useQuery(projectsQuery).data;
  const setting = useSetting("ui.tokens.mcp_client");
  const name = safeName(useSetting("ui.tokens.mcp_name"));
  const envVar = safeEnvVar(useSetting("ui.tokens.mcp_env_var"));
  const startAccess = useSetting("ui.tokens.mcp_access");
  const [system, setSystem] = useState<System>(() => systemGuess());
  const [picked, setAccess] = useState<Access>();
  const access = picked ?? startAccess;
  const [allOperations, setAllOperations] = useState(false);
  const found = dir?.projects.find((p) => p.id === search.project);
  // Until the list is here the address is taken at its word: a token must not end up wider than asked.
  const project = found ?? (search.project && !dir ? { id: search.project, name: search.project } : undefined);
  const q = useMcpInfo({ allOperations, readOnly: access === "read" });

  // The asked for or last used one leads and is open. Decided once: rows never move while the page is used.
  const [first] = useState<ClientId>(() => [search.client, lastClient(), setting].find(isClient) ?? "claude-code");
  const list = useMemo(() => [...CLIENTS].sort((a, b) => Number(b.id === first) - Number(a.id === first)), [first]);
  const [open, setOpen] = useState<ReadonlySet<ClientId>>(() => new Set([first]));
  // The palette while the page is open: its client opens (actions.ts brings it into view).
  const [asked, setAsked] = useState(search.client);
  if (search.client !== asked) {
    setAsked(search.client);
    if (isClient(search.client) && !open.has(search.client)) setOpen(new Set([...open, search.client]));
  }

  const toggle = (id: ClientId, on: boolean) => {
    const next = new Set(open);
    if (on) next.add(id);
    else next.delete(id);
    setOpen(next);
    // A closed row leaves the address, so that asking for it again opens it.
    if (!on) return void navigate({ search: (s) => ({ ...s, client: s.client === id ? undefined : s.client }), replace: true });
    try {
      localStorage.setItem(LAST_CLIENT, id);
    } catch {
      // storage is blocked: the choice lasts for this visit
    }
    void navigate({ search: (s) => ({ ...s, client: id }), replace: true });
  };

  const origin = endpointOrigin(location.origin, q.data?.publicUrl);
  // mcp.tools.mode gives everybody every operation already; what was kept from before a switch does not say so.
  const always = !allOperations && !q.isPlaceholderData && q.data?.mode === "operations";
  const choices: Choices = { origin, system, project, access, allOperations, name, envVar, toolsOff: q.data?.enabled === false };

  return (
    // The app is desktop only (D30) and scrolls sideways below 800 px; this page stays inside the window there.
    <div className="mx-auto h-full max-w-4xl overflow-y-auto px-2 pt-4 pb-24 max-[800px]:mx-0 max-[800px]:max-w-[calc(100vw-2.5rem)]" style={{ scrollbarGutter: "stable" }}>
      <div className="mb-3 flex items-center gap-3">
        <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
        <h1 className="min-w-0 flex-1 truncate font-display text-2xl font-semibold">Connect an AI agent</h1>
        <DocsLink href={GUIDE} className="text-xs">
          Guide
        </DocsLink>
      </div>
      <p className="mb-4 max-w-2xl text-xs text-pretty text-fg-subtle">
        Your agent works with Kild through its MCP server: it sees your projects, reads logs and metrics, finds out why a deployment failed, and prepares changes for you. Pick the agent you use.
      </p>

      <Notices info={q.data} origin={origin} lost={dir && !found ? search.project : undefined} />

      <section aria-label="What the agent gets" className={cn(card, "mb-4")}>
        <div className="grid gap-x-6 gap-y-3 px-4 py-3 sm:grid-cols-2">
          <Choice label="Project">
            <Select
              value={project?.id ?? ALL}
              onChange={(v) => void navigate({ search: (s) => ({ ...s, project: v === ALL ? undefined : v }), replace: true })}
              aria-label="Project"
              className="w-full"
              items={[{ value: ALL, label: "All your projects" }, ...(dir?.projects ?? []).map((p) => ({ value: p.id, label: p.name }))]}
            />
          </Choice>
          <Choice label="Your system">
            <FitSegmented<System> value={system} onChange={setSystem} aria-label="Your system" items={SYSTEMS} />
          </Choice>
          <Choice label="It may">
            <FitSegmented<Access> value={access} onChange={setAccess} aria-label="What it may do" items={ACCESS} />
            {/* All hints share one cell: the tallest sets the height, so switching never shifts. */}
            <div className="grid text-xs text-fg-subtle">
              {ACCESS.map((a) => (
                <p key={a.value} aria-hidden={a.value !== access} className={cn("col-start-1 row-start-1 text-pretty transition-[opacity,filter] duration-200", a.value === access ? "opacity-100" : "opacity-0 blur-[2px]")}>
                  {a.hint}
                </p>
              ))}
            </div>
          </Choice>
          <Choice label="Tools">
            <Tip content={always ? "On for every agent: mcp.tools.mode is operations." : "Every operation it can reach as a tool of its own instead of the short list with a search. It fills much more of the agent's context."}>
              {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
              <label className={cn("flex h-8 w-fit items-center gap-2 text-[13px] text-fg select-none", !always && "cursor-pointer")}>
                <Switch checked={allOperations || always} disabled={always} onCheckedChange={setAllOperations} aria-label="Every operation as a tool" />
                Every operation as a tool
              </label>
            </Tip>
            <Tools info={q.data} access={access} error={q.error} onRetry={() => void q.refetch()} />
          </Choice>
        </div>
      </section>

      <ul className={cn(card, "divide-y divide-line")} aria-label="Agents">
        {list.map((c) => (
          <ClientRow key={c.id} client={c} open={open.has(c.id)} onOpen={(on) => toggle(c.id, on)} choices={choices} />
        ))}
      </ul>
    </div>
  );
}

function Choice({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <span className="text-xs font-medium text-fg-muted">{label}</span>
      {children}
    </div>
  );
}

/** How many tools these choices give and, opened, which: the server's own list. */
function Tools({ info, access, error, onRetry }: { info: McpInfo | undefined; access: Access; error: unknown; onRetry(): void }) {
  if (error && !info) return <ProblemCard problem={problemOf(error)} actions={<Button size="xs" onClick={onRetry}>Try again</Button>} />;
  if (!info) return <Skeleton className="h-4 w-52 rounded-xs" />;
  const more = info.operations - info.tools.length;
  return (
    <Disclosure label={`${info.tools.length} tools${info.mode === "curated" && more > 0 ? `, and ${info.operations} operations it can search` : ""}`}>
      <ul className="flex max-h-[210px] flex-col overflow-y-auto overscroll-contain" aria-label="Tools">
        {info.tools.map((t) => (
          <li key={t.name} className="flex min-w-0 items-center gap-2 py-0.5">
            <span className={cn("size-1.5 shrink-0 rounded-full", t.readOnly ? "bg-live" : "bg-building")} aria-hidden />
            <span className="min-w-0 flex-1 truncate text-fg-muted">{t.title}</span>
            <span className="shrink-0 text-2xs text-fg-subtle">{t.readOnly ? "reads" : "changes"}</span>
          </li>
        ))}
      </ul>
      {access !== "read" && <p className="text-2xs text-pretty text-fg-subtle">{access === "stage" ? "The token refuses the ones that make something live, such as applying changes or rolling back." : "Deleting asks the agent to confirm with you first."}</p>}
    </Disclosure>
  );
}

// ---------------------------------------------------------------- what stands in the way

function Notices({ info, origin, lost }: { info: McpInfo | undefined; origin: string; lost?: string }) {
  const admin = useIsAdmin();
  const https = origin.startsWith("https:");
  const ca = useLocalCa(https).data;
  const host = new URL(origin).hostname;
  const where = reach(origin);
  const items: { key: string; icon: LucideIcon; tone: "warn" | "quiet"; title: string; body: string; action?: ReactNode }[] = [];
  if (lost)
    items.push({ key: "lost", icon: FolderX, tone: "warn", title: "The project in this address wasn't found", body: `${lost} was deleted, or you can't see it. So the agent gets all your projects: choose the one it is for under Project first.` });
  if (info && !info.enabled)
    items.push({
      key: "off",
      icon: PowerOff,
      tone: "warn",
      title: "The MCP server is turned off",
      body: admin ? "Agents get a 404 until it is on (mcp.enabled). It only lets in requests with a valid Kild token." : "Agents get a 404 until an admin turns it on: Settings › MCP server, or kild config set mcp.enabled true.",
      action: admin && (
        <Button size="sm" variant="primary" onClick={async () => (await writeSetting("mcp.enabled", true, undefined, { scope: "instance" })) && queryClient.invalidateQueries({ queryKey: mcpKey })}>
          Turn on
        </Button>
      ),
    });
  if (!https && where !== "loopback")
    items.push({ key: "http", icon: LockOpen, tone: "warn", title: "The address is not encrypted", body: `${origin} is plain http: the token can be read on the way. Give Kild an https address (server.public_url) and connect with that one, or do this only on a network you trust.` });
  if (https && isInternalHost(host, ca))
    items.push({
      key: "ca",
      icon: ShieldAlert,
      tone: "warn",
      title: "Your agent may not trust this address",
      body: `${host} has a certificate from Kild's own authority. Trust it on this computer, and start agents that run on Node.js with NODE_EXTRA_CA_CERTS set to the downloaded file.`,
      action: (
        <>
          <DocsLink href={`${GUIDE}#certificate-errors`}>How</DocsLink>
          <a href={ca!.certificateUrl} download={CA_FILE} className={buttonVariants({ size: "sm" })}>
            Download certificate
          </a>
        </>
      ),
    });
  if (where !== "unknown")
    items.push({
      key: "near",
      icon: CloudOff,
      tone: "quiet",
      title: where === "loopback" ? "For agents on this computer" : "For agents on your network",
      body: `${host} can't be reached from outside, so an agent that runs in the cloud can't connect.`,
    });
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <AnimatePresence initial={false}>
      {items.map((n) => (
        <motion.div key={n.key} initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0, transition: { duration: reduce ? 0 : 0.18 } }} transition={spring} className="overflow-hidden">
          <div
            role={n.tone === "warn" ? "alert" : "note"}
            className={cn(
              "m-px mb-3 flex flex-wrap items-center gap-x-3 gap-y-2 rounded-lg px-4 py-2.5 text-xs",
              n.tone === "warn" ? "bg-warning/10 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]" : "bg-surface shadow-[0_0_0_1px_var(--color-line)]",
            )}
          >
            <n.icon size={15} aria-hidden className={cn("shrink-0", n.tone === "warn" ? "text-warning" : "text-fg-subtle")} />
            <div className="min-w-0 flex-1 basis-60">
              <p className="font-medium text-fg">{n.title}</p>
              <p className="text-pretty text-fg-muted">
                <SettingText text={n.body} />
              </p>
            </div>
            {n.action}
          </div>
        </motion.div>
      ))}
    </AnimatePresence>
  );
}

