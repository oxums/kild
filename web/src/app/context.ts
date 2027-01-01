// The app's current context: where the user is and what is selected. Routes
// write it; the command palette, shortcuts and actions read it. Kept outside
// React so actions can run from anywhere.
import { useSyncExternalStore } from "react";

export interface AppContext {
  projectId?: string;
  envId?: string;
  /** Selected canvas resources. */
  selection: string[];
  /** Panel tab when a resource is open. */
  tab?: string;
  view: "canvas" | "metrics" | "sandboxes" | "settings" | "notifications" | "components" | "other";
}

/**
 * The section an address belongs to, until its page is there and says it itself (setAppContext): the top bar
 * shows its name at once, instead of widening and moving everything beside it.
 */
const FIRST: [AppContext["view"], RegExp][] = [
  ["canvas", /^\/p\/[^/]+\/e\/[^/]+\/?$/],
  ["sandboxes", /^\/p\/[^/]+\/e\/[^/]+\/sandboxes/],
  ["metrics", /^\/p\/[^/]+\/(e\/[^/]+\/metrics|dashboards|errors|monitors|traces|webhooks|workflows)/],
  ["settings", /^\/(settings|audit|team|tokens)\b|^\/p\/[^/]+\/(capture-urls|certificates|egress)/],
];
let ctx: AppContext = { selection: [], view: FIRST.find(([, at]) => at.test(location.pathname))?.[0] ?? "other" };
const listeners = new Set<() => void>();

export function getAppContext(): AppContext {
  return ctx;
}

export function setAppContext(patch: Partial<AppContext>) {
  const next = { ...ctx, ...patch };
  if (
    next.projectId === ctx.projectId &&
    next.envId === ctx.envId &&
    next.tab === ctx.tab &&
    next.view === ctx.view &&
    next.selection.join() === ctx.selection.join()
  )
    return;
  ctx = next;
  listeners.forEach((f) => f());
}

export function useAppContext(): AppContext {
  return useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => ctx,
  );
}
