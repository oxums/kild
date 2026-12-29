// Next and previous project or environment from the keyboard (D456): the
// presses move a highlight in a small list under the selector, and only the one
// you stop on is opened (ui.shortcuts.switch_delay), like a volume or an app
// switcher. The order is the selector's; the ends meet. You stay on the page you
// are on: metrics stays metrics.
import { useSyncExternalStore } from "react";
import type { ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Environment, Project } from "@/api/types";
import { getAppContext, setAppContext } from "@/app/context";
import { lastLocation, rememberLocation } from "@/app/last";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { getSetting } from "@/settings/store";

export type SwitchKind = "project" | "environment";
interface Place {
  projectId: string;
  envId?: string;
}
export interface Switch {
  kind: SwitchKind;
  /** The one the highlight is on. */
  id: string;
  to: Place;
  /** Off once it had its time; the list then leaves. */
  shown: boolean;
}

type ProjectList = { projects: Project[]; environments: Environment[] };
const listOf = () => queryClient.getQueryData<ProjectList>(qk.projects) ?? { projects: [], environments: [] };

let now: Switch | null = null;
const listeners = new Set<() => void>();
const set = (s: Switch | null) => {
  now = s;
  listeners.forEach((f) => f());
};
export const useSwitch = () =>
  useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => now,
  );

/** The next id in turn; from none, the first or the last. */
export function nextId(ids: readonly string[], at: string | undefined, dir: 1 | -1): string | undefined {
  const i = ids.indexOf(at ?? "");
  return ids[i < 0 ? (dir > 0 ? 0 : ids.length - 1) : (i + dir + ids.length) % ids.length];
}

/** The environment a project opens on: the one you were in last, else its first. */
export function envOfProject(environments: readonly Environment[], projectId: string): string | undefined {
  const all = environments.filter((e) => e.projectId === projectId);
  return (all.find((e) => e.id === lastLocation().envByProject[projectId]) ?? all[0])?.id;
}

let opening: ReturnType<typeof setTimeout> | undefined;
let leaving: ReturnType<typeof setTimeout> | undefined;

export function step(kind: SwitchKind, dir: 1 | -1) {
  const { projects, environments } = listOf();
  const ctx = getAppContext();
  const from: Partial<Place> = now?.to ?? { projectId: ctx.projectId, envId: ctx.envId };
  const ids = kind === "project" ? projects.filter((p) => envOfProject(environments, p.id)).map((p) => p.id) : environments.filter((e) => e.projectId === from.projectId).map((e) => e.id);
  const id = nextId(ids, kind === "project" ? from.projectId : from.envId, dir);
  if (!id) return;
  const to: Place = kind === "project" ? (id === from.projectId ? (from as Place) : { projectId: id, envId: envOfProject(environments, id) }) : { projectId: from.projectId!, envId: id };
  set({ kind, id, to, shown: true });
  clearTimeout(opening);
  clearTimeout(leaving);
  const delay = getSetting("ui.shortcuts.switch_delay");
  opening = setTimeout(() => open(to), delay);
  leaving = setTimeout(() => set(null), Math.max(delay, getSetting("ui.shortcuts.switch_linger")));
}

/** Why there is nothing to switch to, for the palette. */
export const noSwitch = (kind: SwitchKind) => (c: ActionCtx) =>
  kind === "project" ? (listOf().projects.length ? false : "No projects yet") : c.projectId && c.envId ? false : "Open a project first";

/** The same page in another place. path: the route's, as in app/router.tsx. undefined: the page is not in a project, so it stays. */
export function samePage(path: string, search: Record<string, unknown>, { projectId, envId }: Place): { to: string; params?: Record<string, string>; search?: Record<string, unknown> } | undefined {
  const inEnv = /^\/p\/\$projectId\/e\/\$envId(\/metrics|\/sandboxes|\/coding)?/.exec(path);
  if (inEnv && envId) return { to: inEnv[0], params: { projectId, envId }, search: inEnv[1] === "/metrics" && search.section ? { section: search.section } : {} };
  const inProject = /^\/p\/\$projectId\/(?!e\/|vm\/)[a-z-]+/.exec(path);
  if (inProject) return { to: inProject[0], params: { projectId }, search: envId ? { env: envId } : {} };
  if (path === "/settings" && typeof search.scope === "string") {
    const scope = search.scope.startsWith("project:") ? `project:${projectId}` : search.scope.startsWith("environment:") && envId ? `environment:${envId}` : search.scope;
    return { to: path, search: { ...search, scope } };
  }
  if (path === "/" || path === "/new" || path.startsWith("/p/")) return envId ? { to: "/p/$projectId/e/$envId", params: { projectId, envId }, search: {} } : undefined;
}

function open(to: Place) {
  const ctx = getAppContext();
  if (to.projectId === ctx.projectId && to.envId === ctx.envId) return;
  const match = router.state.matches.at(-1);
  const page = samePage(match?.fullPath ?? "/", (match?.search ?? {}) as Record<string, unknown>, to);
  if (to.envId) rememberLocation(to.projectId, to.envId);
  setAppContext({ projectId: to.projectId, envId: to.envId, selection: [] }); // pages outside an environment don't say it themselves
  if (page) void router.navigate(page as never);
}
