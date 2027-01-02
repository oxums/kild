// Routes. Every view has a URL (docs/12-ui-ux.md principle 5): the selected
// node, the panel tab and the viewport live in the canvas route's search params,
// the settings query in /settings?q=.
import {
  createRootRouteWithContext,
  createRoute,
  createRouter,
  lazyRouteComponent,
  Outlet,
  redirect,
} from "@tanstack/react-router";
import type { QueryClient } from "@tanstack/react-query";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { parseSearch as parseAuditSearch } from "@/audit/logic";
import { parseSearch as parseErrorsSearch } from "@/issues/logic";
import { parseSearch as parseWorkflowsSearch } from "@/workflows/logic";
import { CanvasPage } from "@/shell/CanvasPage";
import { AppShell } from "@/shell/AppShell";
import { afterSignIn } from "@/team/logic";
import { ssoOptionsQuery } from "@/team/queries";
import { RootLayout } from "@/shell/RootLayout";
import { NotFound } from "@/shell/NotFound";
import { PageCrash } from "@/shell/PageCrash";
import { lastLocation } from "./last";
import { ensureAllDefs, getSetting, showServerDefs } from "@/settings/store";
import { queryClient } from "./queryClient";

/** A panel tab's id. Each panel checks it against the tabs it shows and falls back to its first,
 *  so the URL keeps any well-formed id: a list here went stale every time a panel gained a tab. */
export type PanelTab = string;
const panelTab = (v: unknown) => (typeof v === "string" && /^[a-z][a-z0-9-]{0,31}$/.test(v) ? v : undefined);

export interface CanvasSearch {
  /** Selected resource ids, comma-separated. */
  sel?: string;
  tab?: PanelTab;
  /** The tab inside that tab (app/sub-tab.ts). */
  sub?: string;
  /** Viewport "x,y,zoom". */
  vp?: string;
  /** Open deployment page (its id) and log tab: "dep_…" or "dep_…:runtime". */
  dep?: string;
  /** The open log view's filter (logs/filter.ts encodeFilter). */
  logs?: string;
}

const str = (v: unknown) => (typeof v === "string" && v !== "" ? v : undefined);

const rootRoute = createRootRouteWithContext<{ queryClient: QueryClient }>()({
  component: RootLayout,
  notFoundComponent: NotFound,
});

const signInRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/signin",
  // Already signed in: straight to the app. Asks the server (not the cache), so an expired or revoked cookie still gets the form.
  // again: another instance that signs people in through this one wants a recent sign-in, so the form is there all the same.
  validateSearch: (s: Record<string, unknown>): { next?: string; sso_error?: string; via?: string; again?: true } => ({ next: str(s.next), sso_error: str(s.sso_error), via: str(s.via), again: s.again === true || s.again === "true" ? true : undefined }),
  beforeLoad: async ({ context, search }) => {
    const ways = context.queryClient.ensureQueryData(ssoOptionsQuery).catch(() => null);
    const session = await context.queryClient.fetchQuery({ ...sessionQuery, staleTime: 0 }).catch(() => null);
    if (session && !session.recoveryKeyPending && !search.again) {
      const next = afterSignIn(search.next);
      throw redirect({ href: next, reloadDocument: next.startsWith("/v1/") }); // those are pages of the server
    }
    // The button of the main instance is above the form at first paint. The form does not wait long for it: then it comes below.
    await Promise.race([ways, new Promise((r) => setTimeout(r, getSetting("ui.feedback.spinner_delay")))]);
  },
  component: lazyRouteComponent(() => import("@/screens/SignIn"), "SignInScreen"),
});

/** Back from the main instance, which said who somebody is over there: they prove which account here is theirs. */
const connectRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/signin/connect",
  component: lazyRouteComponent(() => import("@/peers/signin/ConnectPage"), "ConnectPage"),
});

export const setupRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/setup",
  validateSearch: (s: Record<string, unknown>): { token?: string } => ({ token: str(s.token) }),
  component: lazyRouteComponent(() => import("@/shell/routePages"), "SetupRoute"),
});

/** Redirects to /setup (no owner yet, or the recovery key unsaved) or /signin when there is no session. */
async function requireSession({ context, location }: { context: { queryClient: QueryClient }; location: { href: string } }) {
  const session = await context.queryClient.ensureQueryData(sessionQuery);
  if (!session) {
    const status = await import("@/api/api").then((m) => m.api.setupStatus()).catch(() => ({ setupComplete: true }));
    if (!status.setupComplete) throw redirect({ to: "/setup", search: {} });
    const next = afterSignIn(location.href);
    throw redirect({ to: "/signin", search: next === "/" ? {} : { next } });
  }
  // The owner hasn't saved the master key's recovery copy yet: that step comes before anything else.
  if (session.recoveryKeyPending) throw redirect({ to: "/setup", search: {} });
}

/** Signed-in area. */
const appRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: "app",
  beforeLoad: requireSession,
  component: AppShell,
});

/** Signed in, without the app's chrome: full-page views opened in a tab of their own. */
const bareRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: "bare",
  beforeLoad: requireSession,
});

// A sandbox's terminal filling the tab (its terminal's Open in a new tab); session: the session to attach to.
export const sandboxTerminalRoute = createRoute({
  getParentRoute: () => bareRoute,
  path: "/p/$projectId/e/$envId/sandboxes/$sandboxId/terminal",
  validateSearch: (s: Record<string, unknown>): { session?: string } => ({ session: str(s.session) }),
  component: lazyRouteComponent(() => import("@/shell/routePages"), "SandboxTerminalRoute"),
});

// A service's terminal filling the tab: where a claimed guest session goes on (D402).
export const serviceTerminalRoute = createRoute({
  getParentRoute: () => bareRoute,
  path: "/p/$projectId/e/$envId/services/$resourceId/terminal",
  validateSearch: (s: Record<string, unknown>): { session?: string } => ({ session: str(s.session) }),
  component: lazyRouteComponent(() => import("@/shell/routePages"), "ServiceTerminalRoute"),
});

// The screen of a virtual machine filling the tab (its console's Open display, D396).
export const vmDisplayRoute = createRoute({
  getParentRoute: () => bareRoute,
  path: "/p/$projectId/vm/$vmId/display",
  component: lazyRouteComponent(() => import("@/vm/display/DisplayPage"), "VmDisplayRoute"),
});

const indexRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/",
  beforeLoad: async ({ context }) => {
    const { projects, environments } = await context.queryClient.ensureQueryData(projectsQuery);
    if (!projects.length) throw redirect({ to: "/new" });
    const last = lastLocation();
    const project = projects.find((p) => p.id === last.projectId) ?? projects[0]!;
    const envs = environments.filter((e) => e.projectId === project.id);
    const env = envs.find((e) => e.id === last.envByProject[project.id]) ?? envs[0];
    if (!env) throw redirect({ to: "/new" });
    throw redirect({ to: "/p/$projectId/e/$envId", params: { projectId: project.id, envId: env.id } });
  },
});

const newProjectRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/new",
  component: lazyRouteComponent(() => import("@/screens/CreateProject"), "CreateProjectScreen"),
});

export const canvasRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/e/$envId",
  validateSearch: (s: Record<string, unknown>): CanvasSearch => ({
    sel: str(s.sel),
    tab: panelTab(s.tab),
    sub: panelTab(s.sub),
    vp: str(s.vp),
    dep: str(s.dep),
    logs: str(s.logs),
  }),
  component: CanvasPage,
});

export interface MetricsSearch {
  section?: "dashboards";
  q?: string;
  range?: string;
  viz?: string;
  /** The part of the time zoomed into, in ms. */
  from?: number;
  to?: number;
  /** Right-sizing: a service whose suggestions open (the card's chip, D214). */
  svc?: string;
}

const ms = (v: unknown) => (typeof v === "number" && Number.isSafeInteger(v) && v > 0 ? v : undefined);

export const metricsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/e/$envId/metrics",
  // q, range, viz: the query explorer's query, so a link opens the same chart
  validateSearch: (s: Record<string, unknown>): MetricsSearch => ({ ...(s.section === "dashboards" ? { section: "dashboards" as const } : {}), q: str(s.q), range: str(s.range), viz: str(s.viz), from: ms(s.from), to: ms(s.to), svc: str(s.svc) }),
  component: lazyRouteComponent(() => import("@/shell/routePages"), "MetricsRoute"),
});

export const sandboxesRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/e/$envId/sandboxes",
  // sb: the open sandbox; pane: its view (default ui.sandboxes.default_tab). Not "tab": that is the canvas panel's.
  // new: New sandbox is open, with node picked (Settings, Nodes).
  validateSearch: (s: Record<string, unknown>): { sb?: string; pane?: "terminal" | "run" | "info" | "ports" | "metrics"; new?: true; node?: string } => ({
    sb: str(s.sb),
    pane: s.pane === "terminal" || s.pane === "run" || s.pane === "info" || s.pane === "ports" || s.pane === "metrics" ? s.pane : undefined,
    new: s.new === true || s.new === "true" ? true : undefined,
    node: str(s.node),
  }),
  component: lazyRouteComponent(() => import("@/shell/routePages"), "SandboxesRoute"),
});

// Coding tasks (D107): task: the open task; new: the New task dialog is open; again: the task whose words it begins with.
export const codingRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/e/$envId/coding",
  validateSearch: (s: Record<string, unknown>): { task?: string; new?: true; again?: string } => ({ task: str(s.task), new: s.new === true || s.new === "true" ? true : undefined, again: str(s.again) }),
  component: lazyRouteComponent(() => import("@/coding/CodingRoute"), "CodingRoute"),
});

// Dev boxes (D212, D291): box: the open one; pane: its view; new: New dev box; prebuilds: the Prebuilds sheet; git: the Git credentials sheet (D306), with gitHost prefilled; who: whose are listed (default ui.devboxes.owner_filter).
export const devboxesRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/devboxes",
  validateSearch: (s: Record<string, unknown>): { box?: string; pane?: "overview" | "shell"; new?: true; prebuilds?: true; git?: true; gitHost?: string; who?: "mine" | "all" } => ({
    box: str(s.box),
    pane: s.pane === "overview" || s.pane === "shell" ? s.pane : undefined,
    new: s.new === true || s.new === "true" ? true : undefined,
    prebuilds: s.prebuilds === true || s.prebuilds === "true" ? true : undefined,
    git: s.git === true || s.git === "true" ? true : undefined,
    gitHost: str(s.gitHost),
    who: s.who === "mine" || s.who === "all" ? s.who : undefined,
  }),
  component: lazyRouteComponent(() => import("@/devboxes/DevboxesPage"), "DevboxesRoute"),
});

export const settingsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/settings",
  // section: a group to scroll to and highlight, e.g. sources.github (GitHub's return page).
  // #<key> opens one setting (settings/links.ts); scope: edit at "instance" or "project:<id>" (also workspace, environment).
  // login: opens the registry login sheet for this host or image (src/registries).
  validateSearch: (s: Record<string, unknown>): { q?: string; section?: string; scope?: string; login?: string } => ({ q: str(s.q), section: str(s.section), scope: str(s.scope), login: str(s.login) }),
  // Next to the page's own chunk, not after it: the definitions it draws, and the server's answer with the values.
  loader: ({ context, location }) => {
    const role = context.queryClient.getQueryData(sessionQuery.queryKey)?.user.role;
    if (!(location.search as { scope?: string }).scope) void ensureAllDefs(); // a scope has values of its own
    return showServerDefs(role === "owner" || role === "admin").catch(() => {}); // the page's chunk fails the same way, and says so
  },
  shouldReload: false, // not on every letter of a search
  component: lazyRouteComponent(() => import("@/shell/SettingsPage"), "SettingsPage"),
});

const componentsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/components",
  component: lazyRouteComponent(() => import("@/screens/Components"), "ComponentsScreen"),
});

/** Install components others publish (web/src/components/index, D362). id, index, tab: the open one; the rest: the list's search and filters. */
export const componentIndexRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/components/browse",
  validateSearch: (s: Record<string, unknown>): { q?: string; view?: "installed" | "updates"; kind?: string; trust?: string; id?: string; index?: string; tab?: string } => ({ q: str(s.q), view: s.view === "installed" || s.view === "updates" ? s.view : undefined, kind: str(s.kind), trust: str(s.trust), id: str(s.id), index: str(s.index), tab: str(s.tab) }),
  component: lazyRouteComponent(() => import("@/components/index/BrowsePage"), "BrowsePage"),
});

export const componentRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/components/$id",
  component: lazyRouteComponent(() => import("@/shell/routePages"), "ComponentRoute"),
});

export const notificationsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/notifications",
  validateSearch: (s: Record<string, unknown>): { tab?: "settings" } => ({ tab: s.tab === "settings" ? "settings" : undefined }),
  component: lazyRouteComponent(() => import("@/notify/NotificationsPage"), "NotificationsPage"),
});

export const backupsSettingsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/settings/backups",
  // new: open the Add destination or Export instance dialog (palette, policy editor); env: the policies' environment.
  validateSearch: (s: Record<string, unknown>): { new?: "export" | "destination"; env?: string } => ({ new: s.new === "export" || s.new === "destination" ? s.new : undefined, env: str(s.env) }),
  component: lazyRouteComponent(() => import("@/backups/BackupsPage"), "BackupsPage"),
});

/** A project's webhooks (web/src/notify/webhooks). webhook: the selected one (notification links use it); delivery: the open delivery; status, type: log filters. */
export interface WebhooksSearch {
  webhook?: string;
  delivery?: string;
  status?: "pending" | "retrying" | "succeeded" | "failed";
  type?: string;
}

export const webhooksRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/webhooks",
  validateSearch: (s: Record<string, unknown>): WebhooksSearch => ({
    webhook: str(s.webhook),
    delivery: str(s.delivery),
    status: ["pending", "retrying", "succeeded", "failed"].includes(s.status as string) ? (s.status as WebhooksSearch["status"]) : undefined,
    type: str(s.type),
  }),
  component: lazyRouteComponent(() => import("@/notify/webhooks/WebhooksPage"), "WebhooksPage"),
});

/** A project's automations (web/src/automations, D354). automation: the open one (notifications link here); run: one of its runs; new: the editor is open, for that automation, or for a new one from a starting point's id. */
export const automationsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/automations",
  validateSearch: (s: Record<string, unknown>): { automation?: string; run?: string; new?: true | string } => ({ automation: str(s.automation), run: str(s.run), new: s.new === true || str(s.new) }),
  component: lazyRouteComponent(() => import("@/automations/AutomationsPage"), "AutomationsPage"),
});

export const errorsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/errors",
  validateSearch: parseErrorsSearch,
  component: lazyRouteComponent(() => import("@/issues/ErrorsPage"), "ErrorsPage"),
});

/** Durable workflows and their runs (web/src/workflows, D380). run: the open one (notifications link here); start: asks what to start. */
export const workflowsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/workflows",
  validateSearch: parseWorkflowsSearch,
  component: lazyRouteComponent(() => import("@/workflows/WorkflowsPage"), "WorkflowsPage"),
});

/** Automatic updates of deployed apps (web/src/updates). */
export const updatesSettingsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/settings/updates",
  component: lazyRouteComponent(() => import("@/updates/UpdatesPage"), "UpdatesPage"),
});

/** The machines of this Kild (web/src/nodes, D350). node: the open one; add: the Add a node sheet is open; replace: the node its machine takes the place of. */
export const nodesRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/settings/nodes",
  validateSearch: (s: Record<string, unknown>): { node?: string; add?: true; replace?: string; path?: string; swap?: string; fit?: true } => ({ node: str(s.node), add: s.add === true || s.add === "true" ? true : undefined, replace: str(s.replace), path: str(s.path), swap: str(s.swap), fit: s.fit === true || s.fit === "true" ? true : undefined }), // fit: which nodes fit; path: the open path between two machines; swap: the machine whose swap is managed
  component: lazyRouteComponent(() => import("@/nodes/NodesPage"), "NodesPage"),
});

/** All your Kild instances on one page (web/src/peers, D377). add: the Add sheet is open; open: sign in to this one. */
export const instancesRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/settings/instances",
  // main: the field for a setup code. The main instance sends its admins here.
  validateSearch: (s: Record<string, unknown>): { add?: true; open?: string; main?: true } => ({ add: s.add === true || s.add === "true" ? true : undefined, open: str(s.open), main: s.main === true || s.main === "true" ? true : undefined }),
  component: lazyRouteComponent(() => import("@/peers/InstancesPage"), "InstancesPage"),
});

/** Connect an AI agent to the MCP server (web/src/mcp, D394). client: the open one; project: the one it works in. */
export const mcpRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/settings/mcp",
  validateSearch: (s: Record<string, unknown>): { client?: string; project?: string } => ({ client: str(s.client), project: str(s.project) }),
  component: lazyRouteComponent(() => import("@/mcp/McpPage"), "McpPage"),
});

/** The build cache (D395). tab: empty is the map; project: only this one's layers or rules; service: "project/service" under Services. */
export interface CacheSearch {
  tab?: "services" | "images" | "cleanup" | "rules" | "overview";
  project?: string;
  service?: string;
}
export const cacheSettingsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/settings/cache",
  validateSearch: (s: Record<string, unknown>): CacheSearch => ({
    tab: s.tab === "services" || s.tab === "images" || s.tab === "cleanup" || s.tab === "rules" || s.tab === "overview" ? s.tab : undefined,
    project: str(s.project),
    service: str(s.service),
  }),
  component: lazyRouteComponent(() => import("@/cache/CachePage"), "CachePage"),
});

/** API tokens and federation trust rules (web/src/tokens). new: open the create-token dialog (type preset) or the trust wizard; project: the trust rules' project. */
export interface TokensSearch {
  new?: "token" | "trust";
  type?: "pat" | "prj" | "dep";
  project?: string;
}

export const tokensRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/tokens",
  validateSearch: (s: Record<string, unknown>): TokensSearch => ({
    new: s.new === "token" || s.new === "trust" ? s.new : undefined,
    type: s.type === "pat" || s.type === "prj" || s.type === "dep" ? s.type : undefined,
    project: str(s.project),
  }),
  component: lazyRouteComponent(() => import("@/tokens/TokensPage"), "TokensPage"),
});

/** The audit log (web/src/audit): filters, the open entry and ?verify=1 live in the URL (audit/logic.ts parseSearch). */
export const auditRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/audit",
  validateSearch: parseAuditSearch,
  component: lazyRouteComponent(() => import("@/audit/AuditPage"), "AuditPage"),
});

/** Feature flags (web/src/flags, D100): ?project=<id> shows and changes one project's values. */
const flagsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/flags",
  validateSearch: (s: Record<string, unknown>): { project?: string } => ({ project: str(s.project) }),
  component: lazyRouteComponent(() => import("@/flags/FlagsPage"), "FlagsPage"),
});

const doctorRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/doctor",
  component: lazyRouteComponent(() => import("@/screens/Doctor"), "DoctorPage"),
});

/** Capacity per node, will-it-fit and the disk forecast (web/src/insight, D214); instance admins. */
const capacityRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/capacity",
  component: lazyRouteComponent(() => import("@/insight/CapacityPage"), "CapacityPage"),
});

/** The template hub (web/src/templates/hub): q, cat and tags filter it, so a link reproduces the view; /templates/<id> opens a template's sheet over it. */
export const templatesRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/templates",
  validateSearch: (s: Record<string, unknown>): { q?: string; cat?: string; tags?: string; ws?: string } => ({ q: str(s.q), cat: str(s.cat), tags: str(s.tags), ws: str(s.ws) }),
  component: lazyRouteComponent(() => import("@/templates/hub/HubPage"), "HubPage"),
});
// No component: the hub reads the id and keeps the sheet mounted while it animates out.
export const templateRoute = createRoute({ getParentRoute: () => templatesRoute, path: "$id" });

const galleryRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/dev/ui",
  component: lazyRouteComponent(() => import("@/ui/Gallery"), "UIGallery"),
});

/** Team (web/src/team): section (tab), workspace and the open invite dialog live in the URL. */
export type TeamTab = "members" | "invites" | "users" | "quotas" | "sso" | "account";
const TEAM_TABS: TeamTab[] = ["members", "invites", "users", "quotas", "sso", "account"];
/** Of the people under Team, Users: everybody without one. */
const USER_FILTERS = ["admins", "disabled", "unchecked"] as const;
export type UserFilter = (typeof USER_FILTERS)[number];
export const teamRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/team",
  validateSearch: (s: Record<string, unknown>): { section?: TeamTab; ws?: string; new?: "invite"; show?: UserFilter; password?: true } => ({
    section: TEAM_TABS.includes(s.section as TeamTab) ? (s.section as TeamTab) : undefined,
    ws: str(s.ws),
    new: s.new === "invite" ? "invite" : undefined,
    show: USER_FILTERS.includes(s.show as UserFilter) ? (s.show as UserFilter) : undefined,
    password: s.password === true || s.password === "true" ? true : undefined, // opens Change your password: back from another provider, or from a password manager
  }),
  component: lazyRouteComponent(() => import("@/team/TeamPage"), "TeamPage"),
});

/** Invite links (public: works signed out); the secret is in the #token= fragment. */
const inviteRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/invite",
  component: lazyRouteComponent(() => import("@/team/InvitePage"), "InvitePage"),
});

/** Password links (public, web/src/password); the secret is in the #token= fragment. */
const resetRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/reset",
  component: lazyRouteComponent(() => import("@/password/ResetPage"), "ResetPage"),
});

/** `kild link` approval (public: signs in inline first). ?code= is the RFC 8628 verification_uri_complete user code. */
export const cliAuthorizeRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/cli/authorize",
  validateSearch: (s: Record<string, unknown>): { code?: string } => ({ code: str(s.code) }),
  component: lazyRouteComponent(() => import("@/tokens/CliAuthorizePage"), "CliAuthorizePage"),
});

/** The SSH gateway's link for an unknown key (public: signs in inline first). ?pub= is the key's wire form, base64url without padding. */
export const sshAuthorizeRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/ssh/authorize",
  validateSearch: (s: Record<string, unknown>): { pub?: string } => ({ pub: str(s.pub) }),
  component: lazyRouteComponent(() => import("@/shell-tab/SshAuthorizePage"), "SshAuthorizePage"),
});

/** A guest's terminal (public, D402). The link's token is after the #, so it is in no request; the page takes it out of the address. */
export const joinRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/join",
  component: lazyRouteComponent(() => import("@/termshare/JoinPage"), "JoinPage"),
});

/** The link command from Discord or Slack (public: signs in inline first). ?token= is the one-time link token. */
export const chatLinkRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/chat/link",
  validateSearch: (s: Record<string, unknown>): { token?: string } => ({ token: str(s.token) }),
  component: lazyRouteComponent(() => import("@/chat/LinkPage"), "ChatLinkPage"),
});

/** Traces (web/src/traces): search filters live in the URL so a copied link reopens the same search. */
export interface TracesSearch {
  env?: string;
  service?: string;
  q?: string;
  /** Minimum span duration, ms. */
  min?: number;
  errors?: boolean;
  /** Only runs of this workflow; "*": of any. */
  workflow?: string;
  range?: "15m" | "1h" | "6h" | "24h" | "7d";
}
const TRACE_RANGES = ["15m", "1h", "6h", "24h", "7d"];
const num = (v: unknown) => (typeof v === "number" && Number.isFinite(v) && v > 0 ? v : typeof v === "string" && Number(v) > 0 ? Number(v) : undefined);

export const tracesRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/traces",
  validateSearch: (s: Record<string, unknown>): TracesSearch => ({
    env: str(s.env),
    service: str(s.service),
    q: str(s.q),
    min: num(s.min),
    errors: s.errors === true || s.errors === "true" || s.errors === 1 ? true : undefined,
    workflow: str(s.workflow),
    range: TRACE_RANGES.includes(s.range as string) ? (s.range as TracesSearch["range"]) : undefined,
  }),
  component: lazyRouteComponent(() => import("@/traces/TracesPage"), "TracesPage"),
});

/** One trace: span is the selected span (its details panel is open). */
export const traceRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/traces/$traceId",
  validateSearch: (s: Record<string, unknown>): { span?: string } => ({ span: str(s.span) }),
  component: lazyRouteComponent(() => import("@/traces/TraceView"), "TraceView"),
});

export const dashboardsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/dashboards",
  component: lazyRouteComponent(() => import("@/dashboards/DashboardsPage"), "DashboardsPage"),
});

/** One dashboard (web/src/dashboards): environment, range, refresh (seconds) and edit mode live in the URL. */
export interface DashboardSearch {
  env?: string;
  range?: "5m" | "15m" | "1h" | "6h" | "24h" | "7d" | "30d";
  refresh?: number;
  edit?: boolean;
}
const DASH_RANGES = ["5m", "15m", "1h", "6h", "24h", "7d", "30d"];
export const dashboardRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/dashboards/$dashboardId",
  validateSearch: (s: Record<string, unknown>): DashboardSearch => ({
    env: str(s.env),
    range: DASH_RANGES.includes(s.range as string) ? (s.range as DashboardSearch["range"]) : undefined,
    refresh: s.refresh === 0 || s.refresh === "0" ? 0 : num(s.refresh),
    edit: s.edit === true || s.edit === "true" ? true : undefined,
  }),
  component: lazyRouteComponent(() => import("@/dashboards/DashboardView"), "DashboardView"),
});

/** Monitors (web/src/monitors): monitor is the open one; new opens the editor with that kind; service and env preset its scope. */
export interface MonitorsSearch {
  monitor?: string;
  new?: "metric" | "logs" | "absence" | "uptime" | "cron" | "query";
  service?: string;
  env?: string;
}
export const monitorsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/monitors",
  validateSearch: (s: Record<string, unknown>): MonitorsSearch => ({
    monitor: str(s.monitor),
    new: ["metric", "logs", "absence", "uptime", "cron", "query"].includes(s.new as string) ? (s.new as MonitorsSearch["new"]) : undefined,
    service: str(s.service),
    env: str(s.env),
  }),
  component: lazyRouteComponent(() => import("@/monitors/MonitorsPage"), "MonitorsPage"),
});

/** A project's uploaded certificates and default error pages (web/src/router). */
export const certificatesRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/certificates",
  component: lazyRouteComponent(() => import("@/router/CertificatesPage"), "CertificatesPage"),
});

/** A project's outbound policy, egress path, address check and usage (web/src/egress, D89). */
export const egressRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/egress",
  component: lazyRouteComponent(() => import("@/egress/EgressPage"), "EgressPage"),
});

/** An environment's capture URLs and what they recorded (web/src/inspector, D210). */
export const capturesRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/capture-urls",
  component: lazyRouteComponent(() => import("@/inspector/CaptureURLsPage"), "CaptureURLsPage"),
});

const routeTree = rootRoute.addChildren([
  signInRoute,
  connectRoute,
  setupRoute,
  galleryRoute,
  inviteRoute,
  resetRoute,
  cliAuthorizeRoute,
  sshAuthorizeRoute,
  joinRoute,
  chatLinkRoute,
  bareRoute.addChildren([sandboxTerminalRoute, serviceTerminalRoute, vmDisplayRoute]),
  appRoute.addChildren([indexRoute, newProjectRoute, canvasRoute, metricsRoute, sandboxesRoute, codingRoute, devboxesRoute, settingsRoute, componentsRoute, componentIndexRoute, componentRoute, doctorRoute, capacityRoute, templatesRoute.addChildren([templateRoute]), flagsRoute, notificationsRoute, backupsSettingsRoute, webhooksRoute, automationsRoute, errorsRoute, workflowsRoute, cacheSettingsRoute, updatesSettingsRoute, nodesRoute, instancesRoute, mcpRoute, tokensRoute, auditRoute, teamRoute, tracesRoute, traceRoute, dashboardsRoute, dashboardRoute, monitorsRoute, certificatesRoute, egressRoute, capturesRoute]),
]);

export const router = createRouter({
  routeTree,
  context: { queryClient },
  defaultPreload: "intent",
  defaultPreloadStaleTime: 0,
  defaultErrorComponent: PageCrash,
  scrollRestoration: true,
});

// A page that is being left still hears its last click, effect or timer. What it writes into its address then would take
// the ids from the new one (/p/undefined/…) or pull the person back, so it is dropped.
const navigate = router.navigate;
router.navigate = (o) => {
  const left = o.from && !o.to && !o.href && !router.getMatchedRoutes(router.latestLocation.pathname)[0].some((r) => r.fullPath === o.from);
  return left ? Promise.resolve() : navigate(o);
};

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}

export { Outlet };
