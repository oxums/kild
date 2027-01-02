// Settings: every setting you may change (admins: the server's too, under
// "Server"), grouped like macOS System Settings (a sidebar of groups, inset
// cards of rows), searchable like VS Code's settings editor (every word matches
// title, description or key; matches highlighted; a pasted key, also with
// VS Code's "@id:", ranks first and lights up; the query lives in the URL).
// Every setting has a link, /settings#<key> (settings/links.ts), that opens its
// group and Advanced, scrolls to it and lights it up; ?scope=project:<id>
// edits at that scope. Changes preview live and save in the background
// (sliders debounced by ui.settings.debounce), rolling back with a toast if the
// server refuses.
import { ForgeSourcesSection } from "@/sources/ForgeSourcesSection";
import { ImportsCard } from "@/imports/ImportsCard";
import { STATUS_KEYS, StatusPageCard } from "@/statuspage/StatusPageCard";
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import {
  Activity,
  Download,
  GitBranch,
  Archive,
  SunMoon,
  Share2,
  HardDrive,
  History,
  Hammer,
  Asterisk,
  Bot,
  Box,
  Boxes,
  ChartSpline,
  Code2,
  Command,
  FlaskConical,
  FolderGit2,
  Keyboard,
  KeyRound,
  LockKeyhole,
  Laugh,
  LayoutPanelLeft,
  LayoutTemplate,
  Link2,
  ListTree,
  MessageSquare,
  MessagesSquare,
  Copy,
  Package,
  PackageSearch,
  Palette,
  Plug,
  PanelRight,
  Radio,
  RotateCcw,
  RotateCw,
  Settings2,
  ShieldAlert,
  ShieldCheck,
  Smile,
  Sparkles,
  Gpu,
  Grid3x3,
  ScrollText,
  RefreshCcwDot,
  Server,
  SlidersHorizontal,
  ChevronLeft,
  ChevronRight,
  X,
  Waypoints,
  type LucideIcon,
  Layers,
  Wrench,
} from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { Fragment, memo, useDeferredValue, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { api } from "@/api/api";
import { projectsQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { SearchInput } from "@/ui/input";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { AI_CHOICE_KEYS } from "./ai/ChoiceCards";
import { PUBLISH_KEYS, PublishingCard } from "@/publishing/PublishingCard";
import { DnsSettingsCard } from "@/dns/SettingsCard";
import { ChatSettingsCard } from "@/chat/SettingsCard";
import { AiProvidersCard } from "./ai/ProvidersCard";
import { sourceStyle, sourceTip } from "./source-style";
import { ComponentFieldRow, ComponentsSettingsCard, componentsQuery, type ComponentField } from "./components-card";
import { revealAndFlash, toCenter } from "./flash";
import { held, useWaitingRow } from "./held";
import { SettingLink } from "./SettingLink";
import { allows, findSettingKeys, parseComponentKey, parseScope, resolveInstance, settingPath, targetOf, type ScopeRef } from "./links";
import { SettingControl } from "./screen-controls";
import { ColorPreview, MotionPreview } from "./screen-previews";
import { matchWords, prepareDoc, splitQuery, type PreparedDoc, type SearchHit } from "./screen-search";
import { previewSetting, resetSetting, writeSetting } from "./screen-write";
import { GitHubSourcesSection } from "@/sources/GitHubSourcesSection";
import { SecuritySection } from "./security";
import { BackupsSettingsCard } from "@/backups/SettingsCard";
import { BuildLimitsCard } from "@/buildlimits/LimitsCard";
import { ListsCard } from "@/buildlists/ListsCard";
import { GpuSettingsCard } from "@/gpu/SettingsCard";
import { LIMIT_KEYS } from "@/buildlimits/logic";
import { LIST_KEY } from "@/buildlists/api";
import { CacheSettingsCard } from "@/cache/SettingsCard";
import { UpdatesSettingsCard } from "@/updates/SettingsCard";
import { NodesSettingsCard } from "@/nodes/SettingsCard";
import { InstancesSettingsCard } from "@/peers/SettingsCard";
import { McpSettingsCard } from "@/mcp/SettingsCard";
import { PoolCard } from "@/sandboxes/pool/PoolCard";
import { UpdatesCard } from "@/update/UpdatesCard";
import { TokensSettingsCard } from "@/tokens/SettingsCard";
import { TeamNavLink } from "@/team/TeamNavLink";
import { AuditSettingsCard } from "@/audit/SettingsCard";
import { ScanSettingsCard } from "@/scan/ScanSettingsCard";
import { DefaultsCard } from "@/access/DefaultsCard";
import { RegistriesCard } from "@/registries/RegistriesCard";
import { ChallengeProviderCard } from "@/router/ChallengeProviderCard";
import { GeoIPCard } from "@/router/GeoIPCard";
import { CONNECT_KEYS, ConnectIcon, ConnectSettingsCard } from "@/connect/ConnectCard";
import { askAll, getSetting, holdEdit, loadAnswer, releaseEdit, resolvedSetting, settingDef, sourceOf, useAllDefs, useResolvedSetting } from "./store";
import type { SettingDef } from "./types";
import { ThemePicker } from "@/theme/ThemePicker";
import { IndexesCard } from "@/components/index/IndexesCard";
import { INDEXES_KEY } from "@/components/index/indexes";
import { TemplatesCard } from "@/templates/hub/TemplatesCard";

interface GroupMeta {
  title: string;
  icon: LucideIcon;
  blurb?: string;
  /** A card above the rows; ctx is the scope the screen edits at. */
  preview?: (ctx: PreviewContext) => ReactNode;
  /** Settings the card edits in place: their rows are not listed, a search hit shows the card, and a #key link reveals the card's control (marked data-setting). */
  covers?: readonly string[];
  /** Settings listed above the card instead of below it: the switch that decides whether the rest of the page does anything. */
  first?: readonly string[];
  /** Settings of those that do nothing until another one has this value, which are not there before. */
  only?: Readonly<Record<string, readonly [key: string, value: unknown]>>;
}

interface PreviewContext {
  scope?: string;
  onScopeChange(scope: string | undefined): void;
  /** Covered settings the search or the #key link points at: the card shows and marks their controls. */
  focus?: ReadonlySet<string>;
}

const GROUPS: Record<string, GroupMeta> = {
  "ui.components": { title: "Components", icon: Box, blurb: "What Kild is built from, one of each type here. The Components page has them all; search finds their fields too.", preview: () => <ComponentsSettingsCard /> },
  update: { title: "Updates", icon: RotateCw, blurb: "Which releases this instance gets, and one-click updates with automatic rollback.", preview: () => <UpdatesCard />, covers: ["update.channel"] },
  "ui.theme": {
    title: "Appearance",
    icon: SunMoon,
    blurb: "Dark, light or high contrast, or follow the system with a dark and a light theme of your choice. Tint Kild with a colour, or pick a palette. Also in the command palette (Theme…).",
    preview: (ctx) => <ThemePicker focus={ctx.focus} />,
    covers: ["ui.theme.mode", "ui.theme.dark", "ui.theme.light", "ui.theme.color", "ui.theme.custom_color"],
  },
  AI: {
    title: "AI",
    icon: Bot,
    blurb: "The providers the assistant, coding tasks and the query writer ask, which model and effort they use here, and how many tokens they may spend. Add several providers, also of one type, each with its own base URL and key.",
    preview: (ctx) => <AiProvidersCard {...ctx} />,
    covers: AI_CHOICE_KEYS,
  },
  Networking: {
    title: "Networking",
    icon: Waypoints,
    blurb: "How Kild publishes the names it makes: through this server's router, Cloudflare Tunnel (one wildcard) or Tailscale (each name a Service). A domain or sandbox port can pick another when you add it. Connect a DNS provider (Domains and DNS) and Kild creates custom domains' records.",
    preview: (ctx) => (
      <>
        <PublishingCard {...ctx} />
        <div className="border-t border-line">
          <DnsSettingsCard />
        </div>
      </>
    ),
    covers: PUBLISH_KEYS,
  },
  "ui.cache": { title: "Build cache", icon: HardDrive, blurb: "What builds keep and for how long, clean-ups, tool caches and the pull-through cache have a page of their own.", preview: () => <CacheSettingsCard /> },
  "component.index": { title: "Component indexes", icon: PackageSearch, blurb: "Signed lists of components others publish. Browse installs from them.", preview: () => <IndexesCard />, covers: [INDEXES_KEY] },
  "ui.motion": { title: "Motion", icon: Sparkles, blurb: "How things move. Springs are Apple-style: a duration and a bounce.", preview: () => <MotionPreview /> },
  "ui.layout": { title: "Layout", icon: LayoutPanelLeft, blurb: "Size and shape of the interface." },
  "ui.export": { title: "Architecture export", icon: Share2, blurb: "Defaults of the Export architecture dialog (⇧⌘E on the canvas). The dialog remembers your last choices here." },
  "ui.color": { title: "Colours", icon: Palette, blurb: "Metric and state colours, used the same way everywhere.", preview: () => <ColorPreview /> },
  "ui.canvas": { title: "Canvas", icon: Grid3x3, blurb: "The grid, zoom, sparklines and the wires' rope physics." },
  "ui.panel": { title: "Service panel", icon: PanelRight },
  "ui.variables": { title: "Variables", icon: Asterisk },
  "ui.metrics": { title: "Metrics", icon: ChartSpline },
  "ui.icons": { title: "Icon picker", icon: Smile },
  "ui.emoji": { title: "Emoji", icon: Laugh, blurb: "Every emoji is drawn as Twemoji, the same on every system, from packs built into Kild." },
  "ui.menu": { title: "Menus", icon: ListTree, blurb: "Context menus and dropdowns." },
  "ui.feedback": { title: "Feedback", icon: MessageSquare, blurb: "Toasts, tooltips, spinners and confirmations." },
  "ui.danger": { title: "Safety", icon: ShieldAlert },
  "ui.shortcuts": { title: "Keyboard", icon: Keyboard },
  "ui.palette": { title: "Command palette", icon: Command },
  "ui.live": { title: "Live connection", icon: Radio, blurb: "The realtime socket that keeps every view current." },
  "ui.settings": { title: "This screen", icon: Settings2 },
  "ui.auth": { title: "Sign-in & setup", icon: KeyRound },
  "ui.mock": { title: "Demo data", icon: FlaskConical, blurb: "The in-browser backend used with ?mock=1." },
  Builders: {
    title: "Builds",
    icon: Hammer,
    blurb: "How much of this machine one build may use, and where builds run. Set it for the whole server here, or for one project.",
    // The lists come last: with one machine there is none, and nothing above may move when that is known.
    preview: (ctx) => (
      <>
        <BuildLimitsCard scope={ctx.scope} focus={ctx.focus} row={(def) => <Row def={def} hit={NO_HIT} scope={ctx.scope} />} />
        <ListsCard scope={ctx.scope} focus={ctx.focus} />
      </>
    ),
    covers: [...LIMIT_KEYS, LIST_KEY],
  },
  "How to fix": { title: "How to fix", icon: Wrench, blurb: "The steps under an error Kild recognises: the checks it may run on the machine, and what you can paste." },
  Coding: {
    title: "Coding tasks",
    icon: Code2,
    blurb: "Agents that change your repositories in a sandbox. Which model they ask is under AI.",
    first: ["coding.enabled", "coding.access.mode", "coding.access.instance", "coding.access.model", "coding.access.instructions"],
    only: {
      "coding.access.wait": ["coding.access.mode", "ask"],
      "coding.access.instance": ["coding.access.mode", "model"],
      "coding.access.model": ["coding.access.mode", "model"],
      "coding.access.instructions": ["coding.access.mode", "model"],
    },
  },
  "sources.github": { title: "GitHub", icon: FolderGit2, blurb: "The GitHub App everyone deploys repositories through, and your own GitHub account.", preview: () => <GitHubSourcesSection /> },
  "sources.forge": { title: "GitLab, Gitea & git", icon: GitBranch, blurb: "Sources besides GitHub: GitLab, Gitea, Forgejo and plain git with deploy keys.", preview: () => <ForgeSourcesSection /> },
  "registry.login": {
    title: "Registries",
    icon: Package,
    blurb: "Logins for private images. The nearest one that fits an image is used: the project's, then its workspace's, then this instance's. Services, builds, scans, update checks, sandboxes and functions all use them.",
    preview: (ctx) => <RegistriesCard {...ctx} />,
  },
  "ui.templates": { title: "Templates", icon: LayoutTemplate, blurb: "Your own templates. The whole workspace can deploy them from the hub.", preview: () => <TemplatesCard /> },
  Chat: {
    title: "Chat",
    icon: MessagesSquare,
    blurb: "Run Kild from Discord and Slack: the bots, their guided setup and test, and the chat accounts linked to Kild users. Which channels hear about a project is under Notifications › Settings.",
    preview: () => <ChatSettingsCard />,
  },
  "imports.api": { title: "Imports", icon: Download, blurb: "Bring a project over from Railway, Heroku or CapRover, or a Spin app.", preview: () => <ImportsCard /> },
  "statuspage.page": {
    title: "Status page",
    icon: Activity,
    blurb: "A public page with the health of your production services and platform, and the incidents you post. Names and health only, never URLs.",
    preview: ({ scope, focus }) => <StatusPageCard focus={focus} row={(def) => <Row def={def} hit={NO_HIT} scope={scope} />} />,
    covers: STATUS_KEYS,
  },
  "ui.backups": { title: "Backups", icon: Archive, blurb: "Backups, restores and instance export. Destinations and every policy are on their own page.", preview: () => <BackupsSettingsCard /> },
  "ui.travel": { title: "Time travel", icon: History, blurb: "The time line in an environment's history." },
  "ui.updates": { title: "App updates", icon: RefreshCcwDot, blurb: "New versions of deployed images and templates, on their own page.", preview: () => <UpdatesSettingsCard /> },
  Nodes: { title: "Nodes", icon: Server, blurb: "More machines for services, sandboxes, coding tasks and dev boxes, on their own page. Below: the address they connect to, how long commands and certificates last, and when one counts as unreachable.", preview: () => <NodesSettingsCard /> },
  GPUs: { title: "GPUs", icon: Gpu, blurb: "Graphics cards for services, each for one service at a time. Off until you allow them.", preview: (ctx) => <GpuSettingsCard scope={ctx.scope} /> },
  Instances: { title: "Instances", icon: Layers, blurb: "Your other Kild instances on one page of their own: how each is doing, and updating them. Below: how often they are asked, and what this server refuses from them.", preview: () => <InstancesSettingsCard /> },
  Sandboxes: { title: "Sandboxes", icon: Boxes, blurb: "Isolated machines for code you don't trust: what they start from, how big they are and how long they live. On microVMs they start from templates that booted before.", preview: (ctx) => <PoolCard scope={ctx.scope} focus={ctx.focus} />, covers: ["sandbox.pool.running"] },
  "ui.sandboxes": { title: "Sandboxes tab", icon: Boxes },
  "ui.security": { title: "Security", icon: ShieldCheck, blurb: "The master key that encrypts every secret on this instance.", preview: () => <SecuritySection /> },
  MCP: { title: "MCP server", icon: Plug, blurb: "Connect an AI agent (Claude Code, Codex, Cursor…) so that it works with Kild. Admins also choose here whether the server is on and which tools agents get.", preview: () => <McpSettingsCard /> },
  "ui.tokens": { title: "API tokens", icon: KeyRound, blurb: "Tokens for the CLI, scripts and CI, and trust rules that let GitHub Actions deploy without a stored secret, are on their own page.", preview: () => <TokensSettingsCard /> },
  "audit.retention": { title: "Audit log", icon: ScrollText, blurb: "How long audit entries are kept and how often old ones are pruned. The log itself is on its own page.", preview: () => <AuditSettingsCard /> },
  "audit.value": { title: "Audit values", icon: ScrollText },
  "audit.export": { title: "Audit export", icon: ScrollText },
  "Image scanning": {
    title: "Image scanning",
    icon: ShieldAlert,
    blurb: "Vulnerability scans of every built or pulled image with Syft and Grype, the policy that warns or blocks, and the project's ignores. Nothing downloads until scanning is on or you click.",
    preview: (ctx) => <ScanSettingsCard scope={ctx.scope} />,
    first: ["scan.enabled"],
  },
  Access: {
    title: "Service access",
    icon: LockKeyhole,
    blurb: "Who can open the services that set no access policy of their own. The nearest default applies: the project's, else its workspace's, else this instance's.",
    preview: (ctx) => <DefaultsCard {...ctx} />,
  },
  Challenge: {
    title: "Challenges",
    icon: ShieldCheck,
    blurb: "The Cap instance that checks visitors on routes with a challenge rule, how long a pass lasts, and what happens when Cap is down. The nearest scope's provider applies.",
    preview: (ctx) => <ChallengeProviderCard scope={ctx.scope} />,
  },
  GeoIP: {
    title: "GeoIP",
    icon: Waypoints,
    blurb: "The databases that turn addresses into countries and networks, for country rules and analytics. Use your own MMDB file or download DB-IP Lite; nothing downloads until you click.",
    preview: () => <GeoIPCard />,
  },
  "kild connect": {
    title: "kild connect",
    icon: ConnectIcon,
    blurb: "Join an environment's network from a laptop: its services as local ports, or a WireGuard tunnel. On per environment, with the devices connected now.",
    preview: (ctx) => <ConnectSettingsCard {...ctx} row={(def) => <Row def={def} hit={NO_HIT} scope={ctx.scope} />} />,
    covers: CONNECT_KEYS,
  },
};
/** A row drawn by a card, outside search: nothing highlighted. */
const NO_HIT: SearchHit = { score: 0, title: [], description: [], key: [], fuzzy: false };
/** The Security group's own rows (not settings), so search finds them too. */
const SECURITY_ROWS = prepareDoc({
  key: "ui.security.recovery_key",
  title: "Recovery key",
  description: "Download the master key's recovery copy again, or rotate the master key. Encryption, secrets, password.",
  group: "Security",
});
const ORDER = Object.keys(GROUPS);

// The row at the top of the settings list, kept for this tab (sessionStorage), so a reload comes back to it.
const ANCHOR = "kild.settings.anchor";
const RELEASE = ["wheel", "touchstart", "pointerdown", "keydown"] as const;
/** Calls place whenever what is in el grows, until somebody scrolls, clicks or types there or the returned function is called. */
function keepPlaced(el: HTMLElement, place: () => void, released?: () => void) {
  const ro = new ResizeObserver(place);
  const watch = () => {
    for (const c of el.children) ro.observe(c);
  };
  const mo = new MutationObserver(() => {
    watch();
    place();
  });
  watch();
  mo.observe(el, { childList: true });
  const release = () => {
    released?.();
    ro.disconnect();
    mo.disconnect();
    for (const t of RELEASE) window.removeEventListener(t, release);
  };
  for (const t of RELEASE) window.addEventListener(t, release, { passive: true });
  return release;
}
interface Anchor {
  sel: string;
  off: number;
}
function saveAnchor(el: HTMLElement) {
  const { top, bottom } = el.getBoundingClientRect();
  // The first row or section that begins in view, so that nothing that grows above it moves it; else the section around the view.
  let at: HTMLElement | undefined;
  for (const r of el.querySelectorAll<HTMLElement>("[data-setting], [data-group]")) {
    const b = r.getBoundingClientRect();
    if (b.bottom <= top) continue;
    if (b.top >= bottom) break;
    at = r;
    if (b.top >= top) break;
  }
  if (!at) return;
  const anchor = (r: HTMLElement): Anchor => {
    const { setting, group = "" } = r.dataset;
    return { sel: setting ? `[data-setting="${CSS.escape(setting)}"]` : `[data-group="${CSS.escape(group)}"]`, off: r.getBoundingClientRect().top - top };
  };
  // And its section, for as long as the row is not there after the reload: its card loads, or it was under "Show advanced".
  try {
    sessionStorage.setItem(ANCHOR, JSON.stringify([at, at.closest<HTMLElement>("[data-group]") ?? at].map(anchor)));
  } catch {
    // storage full or blocked: a reload starts at the top
  }
}

function readAnchor(): Anchor[] {
  try {
    const list = JSON.parse(sessionStorage.getItem(ANCHOR) ?? "[]") as Anchor[];
    return list.filter((a) => typeof a.sel === "string" && typeof a.off === "number");
  } catch {
    return [];
  }
}
/** The first of these places that is there now. */
function findAnchor(el: HTMLElement | null, list: Anchor[]) {
  for (const a of list) {
    const row = el?.querySelector<HTMLElement>(a.sel);
    if (row) return { row, off: a.off };
  }
}
/** Groups under "Advanced settings": fine-tuning most people never touch, every group without a card of its own, and all server groups. */
const ADVANCED = new Set(["ui.sandboxes", "ui.mock", "ui.feedback", "ui.canvas", "ui.panel", "ui.variables", "ui.icons", "ui.metrics", "ui.auth", "ui.settings", "ui.live", "ui.motion", "ui.palette", "audit.value", "audit.export", "ui.danger", "ui.menu", "ui.emoji"]);
const isAdvancedGroup = (g: string) => ADVANCED.has(g) || !GROUPS[g];
/** Groups with a card of their own (Components, Build cache, Backups…): searching their name or blurb shows the card. */
const PAGE_DOCS = Object.entries(GROUPS)
  .filter(([, m]) => m.preview)
  .map(([g, m]) => ({ g, doc: prepareDoc({ key: g, title: m.title, description: m.blurb ?? "", group: m.title }) }));
/** Server settings (admins) group by their first key segment, after the dashboard's own. */
const SERVER = "server:";
const SERVER_TITLES: Record<string, string> = { api: "API", db: "Databases", envs: "Environments", iac: "Infrastructure as code", s3: "S3 storage", sshgw: "SSH gateway", sso: "Single sign-on", cronmon: "Cron monitoring" };

function groupOf(d: SettingDef) {
  if (d.key.startsWith("sandbox.")) return "Sandboxes";
  if (d.key.startsWith("component.index.")) return "component.index";
  if (d.key.startsWith("templates.")) return "ui.templates";
  const g = d.group || d.key.split(".").slice(0, 2).join(".");
  return GROUPS[g] || d.client ? g : SERVER + d.key.split(".")[0];
}
function metaOf(g: string): GroupMeta {
  if (GROUPS[g]) return GROUPS[g];
  if (g.startsWith(SERVER)) {
    const s = g.slice(SERVER.length);
    return { title: SERVER_TITLES[s] ?? s.charAt(0).toUpperCase() + s.slice(1), icon: Server };
  }
  const last = g.split(".").at(-1) ?? g;
  return { title: last.charAt(0).toUpperCase() + last.slice(1).replace(/_/g, " "), icon: Activity };
}
const docs = new WeakMap<SettingDef, PreparedDoc>();
/** What the search reads of a setting, lowercased once and only when somebody searches: there are thousands. */
function docOf(d: SettingDef): PreparedDoc {
  let doc = docs.get(d);
  if (!doc) docs.set(d, (doc = prepareDoc({ key: d.key, title: d.title, description: d.description ?? "", group: metaOf(groupOf(d)).title })));
  return doc;
}
const rank = (g: string) => (ORDER.includes(g) ? ORDER.indexOf(g) : g.startsWith(SERVER) ? 200 : 99);

function chainOf(s: ScopeRef | undefined) {
  if (!s?.id) return {};
  return s.scope === "workspace" ? { workspaceId: s.id } : s.scope === "project" ? { projectId: s.id } : s.scope === "environment" ? { environmentId: s.id } : {};
}

/**
 * Loads every setting the caller may see and its value (with the linked scope's overrides).
 * Never from the query cache (gcTime 0): writes and live events change the store, not the
 * cached list, so a cached list loaded on the way back to Settings put old values over them.
 */
export function useServerSettings(scope: ScopeRef | undefined) {
  const chain = chainOf(scope);
  const q = useQuery({ queryKey: ["settings", "all", chain], queryFn: () => (scope?.id ? api.settings({ all: true, ...chain }) : askAll()), gcTime: 0 });
  useEffect(() => {
    if (q.data) loadAnswer(q.data);
  }, [q.data]);
  const { error, refetch } = q;
  useEffect(() => {
    if (error) toast({ title: "Couldn't load what the settings are set to", description: errorText(error), tone: "danger", action: { label: "Try again", onClick: () => void refetch() } });
  }, [error, refetch]);
  return q.isFetched;
}

/** The scope a ?scope= link edits at, with a way back to your own settings. */
function ScopeChip({ scope, onClear }: { scope: ScopeRef; onClear(): void }) {
  const spring = useSpring("bouncy");
  const p = useQuery(projectsQuery).data;
  const name =
    scope.scope === "project" ? p?.projects.find((x) => x.id === scope.id)?.name : scope.scope === "environment" ? p?.environments.find((x) => x.id === scope.id)?.name : undefined;
  const label = scope.scope === "instance" ? "the whole instance" : `${scope.scope} ${name ?? scope.id}`;
  return (
    <motion.span
      initial={{ opacity: 0, scale: 0.9 }}
      animate={{ opacity: 1, scale: 1 }}
      transition={spring}
      className="inline-flex h-6 items-center gap-1 self-center rounded-full bg-accent/12 pr-0.5 pl-2.5 text-xs text-accent"
    >
      Editing for {label}
      <Tip content="Back to your own settings">
        <button type="button" aria-label="Back to your own settings" onClick={onClear} className="grid size-5 place-items-center rounded-full transition-[background-color,scale] duration-150 hover:bg-accent/15 active:scale-90">
          <X size={12} />
        </button>
      </Tip>
    </motion.span>
  );
}

export function SettingsScreen({
  query,
  onQueryChange,
  section,
  scope,
  target,
  onScopeChange,
}: {
  query: string;
  /** keepHash: the linked setting stays in the URL (the deep link clearing a query that hides it). */
  onQueryChange(q: string, keepHash?: boolean): void;
  section?: string;
  /** ?scope=: "instance", or "<workspace|project|environment>:<id>". */
  scope?: string;
  /** The URL hash: a setting key or "<instance>:<field>". */
  target?: string;
  onScopeChange(scope: string | undefined): void;
}) {
  const scopeRef = parseScope(scope);
  const loaded = useServerSettings(scopeRef);
  const navigate = useNavigate();
  const scroller = useRef<HTMLDivElement>(null);
  const unhold = useRef<(() => void) | undefined>(undefined); // lets go of the row a link led to
  // What somebody was led to here (a link, a reload), until they move on: the cards above and below arrive around it.
  const stay = useRef<Anchor[]>(null);
  if (stay.current === null) stay.current = section ? [{ sel: `[data-group="${CSS.escape(section)}"]`, off: 16 }] : target ? [{ sel: `[data-setting="${CSS.escape(target)}"]`, off: 0 }] : readAnchor();
  useLayoutEffect(() => inOrder(scroller.current, () => findAnchor(scroller.current, stay.current ?? [])?.row), []);
  const search = useRef<HTMLInputElement>(null);
  // Search is focused on arrival and by ⌘F, like the macOS and VS Code settings.
  useEffect(() => {
    search.current?.focus();
    const onKey = (e: KeyboardEvent) => {
      if (e.key.toLowerCase() === "f" && (e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey) {
        e.preventDefault();
        search.current?.select();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);
  const [active, setActive] = useState(ORDER[0]!);
  const navSpring = useSpring("snappy");
  const [advanced, setAdvanced] = useState<Set<string>>(() => new Set());
  // The sidebar shows the main groups or, as a subview, the advanced ones; a search spans both.
  const [view, setView] = useState<"main" | "advanced">("main");
  // Typing updates the field at once; filtering ~400 rows renders at lower priority
  // and is dropped when the next keystroke lands (React's useDeferredValue).
  const deferred = useDeferredValue(query);
  const searching = deferred.trim().length > 0;

  // A scoped link (?scope=project:…) lists only what can be set there, like VS Code's Workspace tab.
  const defs = useAllDefs();
  const index = useMemo(
    () =>
      defs.filter((d) => !scope || allows(d, parseScope(scope)?.scope ?? "instance")),
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/memo-dependencies -- scope is scopeRef's source
    [defs, scope],
  );
  // Component config fields, searchable as "<instance>:<field>" (and by component name, c/container).
  const comps = useQuery({ ...componentsQuery, enabled: !scopeRef });
  const compIndex = useMemo(
    () =>
      (comps.data ?? []).flatMap((c) =>
        Object.entries(c.configSchema.properties ?? {}).map(([field, schema]) => ({
          f: { c, field, schema } satisfies ComponentField,
          doc: prepareDoc({ key: `${c.id}:${field}`, title: schema.title ?? field, description: schema.description ?? "", group: `components ${c.name} ${c.component} ${c.component}:${field}` }),
        })),
      ),
    [comps.data],
  );
  const { groups, ordered, securityHit, pageHits, compHits, exactKey } = useMemo(() => {
    const words = splitQuery(deferred);
    const groups = new Map<string, { def: SettingDef; hit: SearchHit }[]>();
    const hits: { def: SettingDef; hit: SearchHit }[] = [];
    for (const def of index) {
      const hit = words.length ? matchWords(docOf(def), words) : NO_HIT;
      if (hit) hits.push({ def, hit });
    }
    const compAll = words.length
      ? compIndex.flatMap((x) => {
          const hit = matchWords(x.doc, words);
          return hit ? [{ ...x, hit }] : [];
        })
      : [];
    // Typo-forgiving matches only when nothing matches for real; otherwise they are noise.
    const exact = hits.some((h) => !h.hit.fuzzy) || compAll.some((h) => !h.hit.fuzzy);
    const exactHit = hits.find((h) => h.hit.exact);
    // A pasted key goes first: its group leads and it leads its group.
    if (exactHit) hits.sort((a, b) => Number(!!b.hit.exact) - Number(!!a.hit.exact));
    for (const h of hits) {
      if (exact && h.hit.fuzzy) continue;
      const g = groupOf(h.def);
      const list = groups.get(g);
      if (list) list.push(h);
      else groups.set(g, [h]);
    }
    const compHits = compAll.filter((h) => !exact || !h.hit.fuzzy).sort((a, b) => Number(!!b.hit.exact) - Number(!!a.hit.exact));
    if (compHits.length && !groups.has("ui.components")) groups.set("ui.components", []);
    const securityHit = words.length > 0 && !!matchWords(SECURITY_ROWS, words);
    const pageHits = new Set<string>();
    if (words.length && !scopeRef)
      for (const { g, doc } of PAGE_DOCS) {
        const hit = matchWords(doc, words);
        if (hit && (!exact || !hit.fuzzy)) pageHits.add(g);
      }
    for (const g of pageHits) if (!groups.has(g)) groups.set(g, []);
    if ((securityHit || !words.length) && !scopeRef && !groups.has("ui.security")) groups.set("ui.security", []);
    // Chat's server settings are admins' only, but everyone manages their linked chat accounts there.
    if (!words.length && !scopeRef && !groups.has("Chat")) groups.set("Chat", []);
    // Likewise imports: whoever may edit an environment imports into it.
    if (!words.length && !scopeRef && !groups.has("imports.api")) groups.set("imports.api", []);
    // Likewise the MCP server: everyone connects their own agent.
    if (!words.length && !scopeRef && !groups.has("MCP")) groups.set("MCP", []);
    // Likewise the default access policies: workspace and project managers set theirs, at any scope.
    if (!words.length && !groups.has("Access")) groups.set("Access", []);
    // Likewise registry logins: a project may have its own.
    if (!words.length && !groups.has("registry.login")) groups.set("registry.login", []);
    // A group named outright ("components", "build cache") leads; then a pasted key's group.
    const named = [...pageHits].find((g) => metaOf(g).title.toLowerCase() === words.join(" ").toLowerCase());
    const first = named ?? (exactHit ? groupOf(exactHit.def) : compHits[0]?.hit.exact ? "ui.components" : undefined);
    const ordered = [...groups.keys()].sort((a, b) => Number(b === first) - Number(a === first) || rank(a) - rank(b) || a.localeCompare(b));
    return { groups, ordered, securityHit, pageHits, compHits, exactKey: exactHit?.def.key ?? (compHits[0]?.hit.exact ? compHits[0].doc.key : undefined) };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/memo-dependencies -- scopeRef follows index (both from scope)
  }, [index, compIndex, deferred]);
  const shown = searching ? ordered : ordered.filter((g) => isAdvancedGroup(g) === (view === "advanced"));
  const total = [...groups.values()].reduce((n, l) => n + l.length, 0) + (securityHit ? 1 : 0) + compHits.length + [...pageHits].filter((g) => g !== "ui.security").length;

  const onScroll = () => {
    const el = scroller.current;
    if (!el) return;
    if (!pinned.current) saveAnchor(el);
    let cur = shown[0] ?? "";
    for (const g of shown) {
      const s = el.querySelector<HTMLElement>(`[data-group="${g}"]`);
      if (s && s.offsetTop - 80 <= el.scrollTop) cur = g;
    }
    if (cur !== active) setActive(cur);
  };
  const jump = (g: string) => {
    unhold.current?.();
    const el = scroller.current;
    const s = el?.querySelector<HTMLElement>(`[data-group="${g}"]`);
    if (el && s) el.scrollTo({ top: s.offsetTop - 16, behavior: "smooth" });
    setActive(g);
  };
  // A reload lands on the row that was at the top, not on the old offset: the router restores the
  // pixel offset before the cards above have their data, and they grow under it. The row is kept
  // in place while the page fills in, until you scroll, click or type. The same for the group a link names.
  const pinned = useRef(false);
  useEffect(() => {
    const el = scroller.current;
    const list = section ? [{ sel: `[data-group="${CSS.escape(section)}"]`, off: 16 }] : readAnchor();
    if (!el || !list.length || target) return;
    pinned.current = true;
    const place = () => {
      const a = findAnchor(el, list);
      if (a) el.scrollTop += a.row.getBoundingClientRect().top - el.getBoundingClientRect().top - a.off;
    };
    place();
    return keepPlaced(el, place, () => {
      pinned.current = false;
      stay.current = [];
    });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once, on arrival
  }, []);

  // ?section=<group>: scroll to it and light it up briefly (links from GitHub's return page, toasts, docs).
  const [flash, setFlash] = useState<string | null>(null);
  const [flashFor, setFlashFor] = useState<string | undefined>(undefined);
  if (section !== flashFor) {
    setFlashFor(section);
    setFlash(section ?? null);
    if (section) setView(isAdvancedGroup(section) ? "advanced" : "main");
  }
  useEffect(() => {
    if (!section) return;
    const raf = requestAnimationFrame(() => jump(section));
    const t = setTimeout(() => setFlash(null), getSetting("ui.sources.highlight_duration"));
    return () => {
      cancelAnimationFrame(raf);
      clearTimeout(t);
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once per deep link; jump reads the latest layout
  }, [section]);

  // #<key>: make the row visible (scope, query, Advanced), then reveal it once it is rendered.
  const handled = useRef<string | undefined>(undefined);
  const reveal = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (!target) {
      handled.current = undefined;
      return;
    }
    if (handled.current === target) return;
    const comp = parseComponentKey(target);
    if (comp) {
      if (!comps.isFetched) return;
      handled.current = target;
      const inst = resolveInstance(comps.data ?? [], comp.instance);
      if (inst) void navigate({ to: "/components/$id", params: { id: inst.id }, hash: comp.field, replace: true });
      else
        toast({
          title: `No component “${comp.instance}”`,
          description: comps.isError ? "Only admins can see components; ask one to open this link." : "It may have been removed or renamed. The Components section below lists the ones mounted now.",
          tone: "danger",
        });
      return;
    }
    const def = settingDef(target);
    if (!def) {
      if (!loaded) return; // server settings may still be on their way
      handled.current = target;
      toast({
        title: `No setting called ${target}`,
        description: "It may have been renamed or removed, or only admins can change it. The search shows the closest matches.",
        tone: "danger",
      });
      onQueryChange(target.split(".").at(-1) ?? target);
      return;
    }
    handled.current = target;
    if (scopeRef && !allows(def, scopeRef.scope)) onScopeChange(undefined);
    if (query.trim() && !matchWords(docOf(def), splitQuery(query)))
      onQueryChange("", true);
    // The link is an outside event (URL, async defs): opening Advanced here, once per link, is the sync.
    // oxlint-disable-next-line react/set-state-in-effect
    if (def.advanced) setAdvanced((s) => (s.has(groupOf(def)) ? s : new Set(s).add(groupOf(def))));
    // oxlint-disable-next-line react/set-state-in-effect
    setView(isAdvancedGroup(groupOf(def)) ? "advanced" : "main");
    // oxlint-disable-next-line react/set-state-in-effect
    setActive(groupOf(def));
    reveal.current = def.key;
    // Runs again as defs and components arrive; handled keeps it to once per link. Keyed on defs, not the
    // settings version: that re-rendered this whole screen on every setting change (a theme switch felt laggy).
    // oxlint-disable-next-line react/exhaustive-effect-dependencies -- defs is the store's change signal for settingDef()
  }, [target, defs, loaded, comps.isFetched, comps.data, comps.isError, navigate, onQueryChange, onScopeChange, query, scopeRef]);
  // After every render until the row exists (the query clears and Advanced opens a render or two later).
  useEffect(() => {
    const key = reveal.current;
    const find = () => scroller.current?.querySelector<HTMLElement>(`[data-setting="${CSS.escape(key ?? "")}"]`);
    const el = key && find();
    if (!el) return;
    reveal.current = undefined;
    requestAnimationFrame(() => {
      const control = document.getElementById(`setting-${key}`);
      revealAndFlash(el, control && !control.matches(":disabled") ? control : el); // a waiting row hands the focus on (useWaitingRow)
      unhold.current?.();
      // The cards above may still be loading, and would push the row out of view again. Found anew: its own card may be a placeholder now.
      if (scroller.current)
        unhold.current = keepPlaced(
          scroller.current,
          () => {
            const now = find();
            if (now) toCenter(now);
          },
          () => (stay.current = []),
        );
    });
  });
  useEffect(() => () => unhold.current?.(), []);
  // A pasted key lights its row up (search keeps the keyboard; Enter moves it to the row).
  useEffect(() => {
    const el = exactKey && scroller.current?.querySelector<HTMLElement>(`[data-setting="${CSS.escape(exactKey)}"]`);
    if (el) revealAndFlash(el);
  }, [exactKey]);

  return (
    <div className="mx-auto flex h-full max-w-5xl gap-8 px-2 pt-4">
      <nav aria-label="Setting groups" className="flex w-52 shrink-0 flex-col gap-3">
        <SearchInput
          ref={search}
          value={query}
          onChange={onQueryChange}
          placeholder="Search settings"
          shortcut={["mod", "f"]}
          onKeyDown={(e) => {
            if (e.key !== "Enter") return;
            const exact = exactKey && document.getElementById(`setting-${exactKey}`);
            const row = exactKey && scroller.current?.querySelector<HTMLElement>(`[data-setting="${CSS.escape(exactKey)}"]`);
            if (exact) exact.focus();
            else if (row) row.focus();
            else if (shown[0]) jump(shown[0]);
          }}
        />
        <AnimatePresence mode="popLayout" initial={false}>
        <motion.ul
          key={searching ? "all" : view}
          initial={{ opacity: 0, x: view === "advanced" ? 24 : -24 }}
          animate={{ opacity: 1, x: 0 }}
          exit={{ opacity: 0, x: view === "advanced" ? -24 : 24 }}
          transition={navSpring}
          className="flex min-h-0 flex-1 flex-col gap-px overflow-y-auto pb-6"
        >
          {shown.map((g, i) => {
            const m = metaOf(g);
            const on = active === g;
            const serverStart = g.startsWith(SERVER) && !shown[i - 1]?.startsWith(SERVER);
            return (
              <li key={g}>
                {serverStart && (
                  <Tip content="This instance's own settings. Only admins see them; changes apply to everyone." side="right">
                    <div className="mt-3 mb-1 px-2 text-2xs font-medium tracking-wide text-fg-subtle uppercase">Server</div>
                  </Tip>
                )}
                <button
                  type="button"
                  onClick={() => jump(g)}
                  aria-current={on || undefined}
                  className={cn(
                    "relative flex h-8 w-full items-center gap-2.5 rounded-sm px-2 text-[13px] transition-colors duration-150",
                    on ? "text-fg" : "text-fg-muted hover:bg-tint/[0.04] hover:text-fg",
                  )}
                >
                  {on && <motion.span layoutId="settings-nav" className="absolute inset-0 rounded-sm bg-tint/[0.07]" transition={{ type: "spring", duration: 0.3, bounce: 0.15 }} />}
                  <span className="relative grid size-5 place-items-center rounded-[6px] bg-surface-3 text-fg-muted">
                    <m.icon size={12} strokeWidth={2} />
                  </span>
                  <span className="relative flex-1 truncate text-left">{m.title}</span>
                  {searching && <span className="relative text-2xs text-fg-subtle tabular">{groups.get(g)?.length}</span>}
                </button>
              </li>
            );
          })}
        </motion.ul>
        </AnimatePresence>
        {view === "main" ? (
          <div className="flex flex-col gap-px">
            <button
              type="button"
              onClick={() => {
                setView("advanced");
                scroller.current?.scrollTo({ top: 0 });
              }}
              className="k-ring group relative flex h-8 w-full shrink-0 items-center gap-2.5 rounded-sm px-2 text-[13px] text-fg-muted transition-[color,background-color,scale] duration-150 hover:bg-tint/[0.04] hover:text-fg active:scale-[0.98]"
            >
              <span className="grid size-5 place-items-center rounded-[6px] bg-surface-3 text-fg-muted">
                <SlidersHorizontal size={12} strokeWidth={2} />
              </span>
              <span className="flex-1 truncate text-left">Advanced settings</span>
              <ChevronRight size={13} className="text-fg-subtle transition-transform duration-200 ease-out group-hover:translate-x-0.5" aria-hidden />
            </button>
            <TeamNavLink />
          </div>
        ) : (
          <button
            type="button"
            onClick={() => {
              setView("main");
              scroller.current?.scrollTo({ top: 0 });
            }}
            className="k-ring group relative flex h-8 w-full shrink-0 items-center gap-2.5 rounded-sm px-2 text-[13px] text-fg-muted transition-[color,background-color,scale] duration-150 hover:bg-tint/[0.04] hover:text-fg active:scale-[0.98]"
          >
            <ChevronLeft size={14} className="text-fg-subtle transition-transform duration-200 ease-out group-hover:-translate-x-0.5" aria-hidden />
            <span className="flex-1 truncate text-left">Back</span>
          </button>
        )}
      </nav>

      {/* relative: the hidden texts for screen readers (absolute) stay in here, or the page itself gets as tall as all settings. */}
      <div ref={scroller} onScroll={onScroll} aria-busy={query !== deferred} className="relative min-w-0 flex-1 overflow-y-auto pb-24" style={{ scrollbarGutter: "stable" }}>
        <div className="mb-5 flex items-baseline justify-between gap-3">
          <h1 className="font-display text-2xl font-semibold">Settings</h1>
          {scopeRef && <ScopeChip scope={scopeRef} onClear={() => onScopeChange(undefined)} />}
          <span className="flex-1" />
          <span className="text-xs text-fg-subtle tabular">
            {searching ? `${total} ${total === 1 ? "result" : "results"}` : ""}
          </span>
        </div>
        {shown.length === 0 ? (
          <EmptyState
            icon={Settings2}
            title={scopeRef && !searching ? `Nothing can be set for this ${scopeRef.scope}` : `No settings match “${deferred}”`}
            body={scopeRef && !searching ? "Its settings apply to the whole instance or to you. Clear the scope to see them." : "Try a shorter word, a key like ui.motion.speed, or part of one like progress_interval."}
          />
        ) : (
          shown.map((g) => {
            const m = metaOf(g);
            const all = groups.get(g)!;
            // Settings the card edits in place are not listed again; a search hit on one shows the card instead.
            const coveredHits = m.covers ? all.filter((r) => m.covers!.includes(r.def.key)) : [];
            const rows = coveredHits.length ? all.filter((r) => !m.covers!.includes(r.def.key)) : all;
            const focus = new Set(searching ? coveredHits.map((r) => r.def.key) : []);
            if (target && m.covers?.includes(target)) focus.add(target);
            const lead = searching || !m.first ? [] : m.first.flatMap((k) => rows.filter((r) => r.def.key === k));
            const basic = searching ? rows : rows.filter((r) => !r.def.advanced && !lead.includes(r));
            const adv = searching ? [] : rows.filter((r) => r.def.advanced);
            const showAdv = advanced.has(g);
            return (
              <section
                key={g}
                data-group={g}
                className={cn(
                  "mb-8 scroll-mt-4 rounded-xl transition-[box-shadow,background-color] duration-700 ease-out",
                  flash === g && "bg-accent/[0.05] shadow-[0_0_0_8px_color-mix(in_oklab,var(--color-accent),transparent_90%)]",
                )}
              >
                <header className="mb-2 flex items-center gap-2.5">
                  <span className="grid size-6 place-items-center rounded-[7px] bg-surface-3 text-fg">
                    <m.icon size={13} strokeWidth={2} />
                  </span>
                  <h2 className="text-[15px] font-medium">{m.title}</h2>
                </header>
                {m.blurb && !searching && <p className="mb-3 text-xs text-fg-subtle">{m.blurb}</p>}
                {/* Only advanced settings, folded away: no card, instead of a card without a height. */}
                <div className="overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)] [&:not(:has(>:not(:empty)))]:hidden">
                  {lead.map((r) => (
                    <Once key={r.def.key} on={target === r.def.key ? undefined : m.only?.[r.def.key]}>
                      <div className="border-b border-line">
                        <Row def={r.def} hit={r.hit} scope={scope} />
                      </div>
                    </Once>
                  ))}
                  {m.preview && (!searching || (g === "ui.security" && securityHit) || pageHits.has(g) || coveredHits.length > 0) && (
                    <div className={cn("empty:hidden", (basic.length > 0 || (adv.length > 0 && showAdv)) && "border-b border-line")}>{m.preview({ scope, onScopeChange, focus })}</div>
                  )}
                  {basic.map((r, i) => (
                    <Fragment key={r.def.key}>
                      {i > 0 && <div className="mx-4 h-px bg-line" />}
                      <Row def={r.def} hit={r.hit} scope={scope} />
                    </Fragment>
                  ))}
                  {g === "ui.components" &&
                    compHits.map((h, i) => (
                      <Fragment key={h.doc.key}>
                        {(i > 0 || basic.length > 0) && <div className="mx-4 h-px bg-line" />}
                        <ComponentFieldRow
                          f={h.f}
                          title={<Marked text={h.doc.title} at={h.hit.title} />}
                          description={h.doc.description && <Marked text={h.doc.description} at={h.hit.description} />}
                          keyText={<Marked text={h.doc.key} at={h.hit.key} />}
                        />
                      </Fragment>
                    ))}
                  <AdvancedRows rows={adv} open={showAdv} hasBasic={basic.length > 0} scope={scope} />
                </div>
                {adv.length > 0 && (
                  <button
                    type="button"
                    aria-expanded={showAdv}
                    onClick={() =>
                      setAdvanced((s) => {
                        const n = new Set(s);
                        if (n.has(g)) n.delete(g);
                        else n.add(g);
                        return n;
                      })
                    }
                    className="mt-1.5 ml-1 text-xs text-fg-subtle transition-colors hover:text-fg"
                  >
                    {showAdv ? "Hide advanced" : `Show advanced (${adv.length})`}
                  </button>
                )}
              </section>
            );
          })
        )}
      </div>
    </div>
  );
}

/** Opens once the setting on[0] has the value on[1]; without on it is always there. */
function Once({ on, children }: { on?: readonly [key: string, value: unknown]; children: ReactNode }) {
  const spring = useSpring("gentle");
  const r = useResolvedSetting(on?.[0] ?? "");
  return (
    <AnimatePresence initial={false}>
      {(!on || r?.value === on[1]) && (
        <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          {children}
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function AdvancedRows({ rows, open, hasBasic, scope }: { rows: { def: SettingDef; hit: SearchHit }[]; open: boolean; hasBasic: boolean; scope?: string }) {
  const spring = useSpring("gentle");
  return (
    <AnimatePresence initial={false}>
      {open && rows.length > 0 && (
        <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          {rows.map((r, i) => (
            <Fragment key={r.def.key}>
              {(i > 0 || hasBasic) && <div className="mx-4 h-px bg-line" />}
              <Row def={r.def} hit={r.hit} scope={scope} />
            </Fragment>
          ))}
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** Highlights matched character positions. */
function Marked({ text, at }: { text: string; at: number[] }) {
  if (!at.length) return <>{text}</>;
  const set = new Set(at);
  const parts: ReactNode[] = [];
  let run = "";
  let on = false;
  const flush = (k: number) => {
    if (!run) return;
    parts.push(on ? <mark key={k} className="rounded-[2px] bg-accent/30 text-fg">{run}</mark> : run);
    run = "";
  };
  for (let i = 0; i < text.length; i++) {
    const m = set.has(i);
    if (m !== on) {
      flush(i);
      on = m;
    }
    run += text[i];
  }
  flush(text.length);
  return <>{parts}</>;
}

/** A description: search matches highlighted, other settings it names as links (not its own key). */
function MarkedLinks({ text, at, self }: { text: string; at: number[]; self: string }) {
  const defs = useAllDefs(); // keys become links when server defs arrive
  const parts = findSettingKeys(text, (k) => k !== self && defs.some((d) => d.key === k));
  const starts = parts.map((_, i) => parts.slice(0, i).reduce((n, p) => n + (typeof p === "string" ? p : p.key).length, 0));
  return (
    <>
      {parts.map((p, i) =>
        typeof p === "string" ? (
          <Marked key={i} text={p} at={at.filter((x) => x >= starts[i]! && x < starts[i]! + p.length).map((x) => x - starts[i]!)} />
        ) : (
          <SettingLink key={i} k={p.key} />
        ),
      )}
    </>
  );
}

// Debounced saves per key, remembering the value before the first preview so
// a failure rolls back to it.
const pending = new Map<string, { timer: ReturnType<typeof setTimeout>; prev: ReturnType<typeof resolvedSetting> }>();

// A dangerous setting confirms once per gesture: the first change of a drag, press or
// keyboard step asks; the rest of the gesture (until its debounced save) reuses the answer.
// Nothing is previewed before the answer, so a cancel leaves the control where it was.
const approvals = new Map<string, Promise<boolean>>();

function approve(def: SettingDef): Promise<boolean> {
  let p = approvals.get(def.key);
  if (!p) {
    p = confirm({
      title: `Change “${def.title}”?`,
      body: def.description || "This setting affects safety checks.",
      confirmLabel: "Change it",
      danger: true,
    });
    approvals.set(def.key, p);
    void p.then((ok) => ok || approvals.delete(def.key));
  }
  return p;
}

async function change(def: SettingDef, value: unknown, at: ScopeRef, debounce?: boolean) {
  if (def.dangerous) {
    if (!(await approve(def))) return;
    if (!debounce) approvals.delete(def.key);
  }
  if (!debounce) {
    const p = pending.get(def.key);
    if (p) clearTimeout(p.timer);
    pending.delete(def.key);
    void writeSetting(def.key, value, p?.prev ?? resolvedSetting(def.key), at, !!def.dangerous);
    if (p) releaseEdit(def.key);
    return;
  }
  const p = pending.get(def.key);
  const prev = p ? p.prev : resolvedSetting(def.key);
  if (p) clearTimeout(p.timer);
  else holdEdit(def.key, prev);
  previewSetting(def.key, value, at);
  pending.set(def.key, {
    prev,
    timer: setTimeout(() => {
      pending.delete(def.key);
      approvals.delete(def.key); // the gesture is over: the next one asks again
      void writeSetting(def.key, value, prev, at, !!def.dangerous);
      releaseEdit(def.key);
    }, getSetting("ui.settings.debounce")),
  });
}


/** Back to the default. A change that waits for its save is dropped: it would come after the reset. */
function reset(def: SettingDef, at: ScopeRef) {
  const p = pending.get(def.key);
  if (p) clearTimeout(p.timer);
  pending.delete(def.key);
  approvals.delete(def.key);
  void resetSetting(def.key, at);
  if (p) releaseEdit(def.key);
}

/** The size of a setting's control where the kind alone tells it, so a waiting row needs no control; "" for the others. */
function boxOf(def: SettingDef): string {
  if (def.widget && def.kind === "string") return "";
  if (def.kind === "bool") return "h-[18px] w-[30px] rounded-full";
  if (def.kind === "string") return "h-7 w-56";
  if (def.widget === "hosts") return "h-7 w-26 rounded-sm";
  return (def.kind === "int" || def.kind === "float" || def.kind === "duration") && def.min !== undefined && !def.widget ? "h-7 w-72" : "";
}

// Memoised: a row re-renders only when its own hit changes; its value comes from useResolvedSetting.
// scope is the raw ?scope= string, so memo compares it by value.
const Row = memo(function Row({ def, hit, scope }: { def: SettingDef; hit: SearchHit; scope?: string }) {
  const r = useResolvedSetting(def.key);
  const [row, waiting] = useWaitingRow(def.key);
  const box = waiting && boxOf(def);
  const value = r?.value !== undefined ? r.value : def.default;
  const id = `setting-${def.key}`;
  const linked = parseScope(scope);
  const at = targetOf(def, linked);
  // Reset removes the override at the scope this row edits (yours, the instance's or the linked scope's).
  const overridden = r?.source === "override" && r.ref?.scope === at.scope && (!at.id || r.ref.id === at.id);
  const link = location.origin + settingPath(def.key, at === linked ? scope : undefined);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Reset to default", icon: RotateCcw, disabled: overridden ? false : "Already the default", onSelect: () => reset(def, at) },
    { kind: "separator" },
    { kind: "item", label: "Copy key", icon: Copy, onSelect: () => void copy(def.key, "key") },
    { kind: "item", label: "Copy value", icon: Copy, disabled: waiting && "Not loaded yet", onSelect: () => void copy(JSON.stringify(value), "value") },
    { kind: "item", label: "Copy link to this setting", icon: Link2, onSelect: () => void copy(link, "link") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; reset and copy are also buttons or keys
    <div ref={row} onContextMenu={menu} data-setting={def.key} tabIndex={-1} className="group/row flex min-h-14 items-center gap-6 px-4 py-2.5 outline-none">
      <div className="min-w-0 flex-1">
        <label htmlFor={id} className="flex items-center gap-2 text-[13px] text-fg">
          <span>
            <Marked text={def.title} at={hit.title} />
          </span>
          {def.restart && (
            <Tip content="Takes effect after a reload">
              <button type="button" onClick={() => location.reload()} aria-label="Reload to apply" className="text-fg-subtle hover:text-fg">
                <RotateCw size={11} />
              </button>
            </Tip>
          )}
        </label>
        {def.description && (
          <p className="mt-0.5 text-xs text-pretty text-fg-subtle">
            <MarkedLinks text={def.description} at={hit.description} self={def.key} />
          </p>
        )}
        <p className={cn("mt-0.5 font-mono text-[10px] text-fg-faint transition-opacity duration-150", !hit.key.length && "opacity-0 group-hover/row:opacity-100")}>
          <Marked text={def.key} at={hit.key} />
        </p>
      </div>
      {box ? (
        <div className="flex shrink-0 items-center gap-2">
          <span className={sourceWidth(at.scope)} />
          <span aria-busy className={cn(held, box)} />
        </div>
      ) : (
        <RowControl def={def} r={r} value={value} scope={scope} at={at} overridden={overridden} waiting={waiting} />
      )}
    </div>
  );
});

const sourceWidth = (scope: string) => (scope === "environment" ? "min-w-19" : "min-w-16");

/**
 * The right half of a row: reset, source and control. Only made once the value is known where boxOf
 * says how wide it gets: most of what a row costs is in here, and the page has hundreds of them.
 */
function RowControl({ def, r, value, scope, at, overridden, waiting }: { def: SettingDef; r: ReturnType<typeof useResolvedSetting>; value: unknown; scope?: string; at: ScopeRef; overridden: boolean; waiting: boolean }) {
  const spring = useSpring("bouncy");
  const source = sourceOf(r);
  const locked = r?.locked;
  return (
    // The reset button is in the gap and the source as wide as it gets: a change never wraps the text anew, which would move a slider under the pointer.
    <div className="relative flex shrink-0 items-center gap-2">
      <AnimatePresence initial={false}>
        {overridden && !locked && (
          <motion.span className="absolute right-full" initial={{ opacity: 0, scale: 0.6 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.6 }} transition={spring}>
            <Tip content="Reset to default">
              <button
                type="button"
                aria-label={`Reset ${def.title}`}
                onClick={() => reset(def, at)}
                className="grid size-6 place-items-center rounded-full text-fg-subtle transition-[color,background-color,scale] duration-150 hover:bg-tint/[0.06] hover:text-fg active:scale-90"
              >
                <RotateCcw size={12} />
              </button>
            </Tip>
          </motion.span>
        )}
      </AnimatePresence>
      <span className={cn("flex justify-end", sourceWidth(at.scope))}>
        {!waiting && (
          <Tip content={locked ? `Locked: ${locked}` : at.scope === "user" ? sourceTip[source] : `${sourceTip[source]}. Changes here apply ${at.scope === "instance" ? "to everyone on this instance" : `to this ${at.scope}`}.`}>
            <span className={cn("rounded-full px-1.5 text-[10px] leading-4 font-medium transition-colors duration-200", sourceStyle[source])}>{locked ? "locked" : source}</span>
          </Tip>
        )}
      </span>
      <fieldset disabled={!!locked || waiting} aria-busy={waiting || undefined} className={cn("flex min-w-0 items-center", waiting && held, (def.kind === "int" || def.kind === "float" || def.kind === "duration") && def.min !== undefined && "w-72")}>
        <SettingControl id={`setting-${def.key}`} def={def} value={value} scope={scope} onChange={(v, o) => void change(def, v, at, o?.debounce)} />
      </fieldset>
    </div>
  );
}
