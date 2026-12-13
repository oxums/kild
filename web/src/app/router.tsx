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
import { CanvasPage } from "@/shell/CanvasPage";
import { AppShell } from "@/shell/AppShell";
import { RootLayout } from "@/shell/RootLayout";
import { NotFound } from "@/shell/NotFound";
import { lastLocation } from "./last";
import { queryClient } from "./queryClient";

export type PanelTab = "deployments" | "variables" | "metrics" | "shell" | "settings";
const TABS: PanelTab[] = ["deployments", "variables", "metrics", "shell", "settings"];

export interface CanvasSearch {
  /** Selected resource ids, comma-separated. */
  sel?: string;
  tab?: PanelTab;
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
  component: lazyRouteComponent(() => import("@/screens/SignIn"), "SignInScreen"),
});

export const setupRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/setup",
  validateSearch: (s: Record<string, unknown>): { token?: string } => ({ token: str(s.token) }),
  component: lazyRouteComponent(() => import("@/shell/routePages"), "SetupRoute"),
});

/** Signed-in area. Redirects to /setup (no owner yet, or the recovery key unsaved) or /signin when needed. */
const appRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: "app",
  beforeLoad: async ({ context }) => {
    const session = await context.queryClient.ensureQueryData(sessionQuery);
    if (!session) {
      const status = await import("@/api/api").then((m) => m.api.setupStatus()).catch(() => ({ setupComplete: true }));
      throw redirect({ to: status.setupComplete ? "/signin" : "/setup", search: status.setupComplete ? undefined : {} });
    }
    // The owner hasn't saved the master key's recovery copy yet: that step comes before anything else.
    if (session.recoveryKeyPending) throw redirect({ to: "/setup", search: {} });
  },
  component: AppShell,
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
    tab: TABS.includes(s.tab as PanelTab) ? (s.tab as PanelTab) : undefined,
    vp: str(s.vp),
    dep: str(s.dep),
    logs: str(s.logs),
  }),
  component: CanvasPage,
});

export const metricsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/p/$projectId/e/$envId/metrics",
  component: lazyRouteComponent(() => import("@/shell/routePages"), "MetricsRoute"),
});

export const settingsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/settings",
  validateSearch: (s: Record<string, unknown>): { q?: string } => ({ q: str(s.q) }),
  component: lazyRouteComponent(() => import("@/shell/SettingsPage"), "SettingsPage"),
});

const componentsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/components",
  component: lazyRouteComponent(() => import("@/screens/Components"), "ComponentsScreen"),
});

export const componentRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/components/$id",
  component: lazyRouteComponent(() => import("@/shell/routePages"), "ComponentRoute"),
});

const doctorRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/doctor",
  component: lazyRouteComponent(() => import("@/screens/Doctor"), "DoctorPage"),
});

const galleryRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/dev/ui",
  component: lazyRouteComponent(() => import("@/ui/Gallery"), "UIGallery"),
});

const routeTree = rootRoute.addChildren([
  signInRoute,
  setupRoute,
  galleryRoute,
  appRoute.addChildren([indexRoute, newProjectRoute, canvasRoute, metricsRoute, settingsRoute, componentsRoute, componentRoute, doctorRoute]),
]);

export const router = createRouter({
  routeTree,
  context: { queryClient },
  defaultPreload: "intent",
  defaultPreloadStaleTime: 0,
  scrollRestoration: true,
});

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}

export { Outlet };
