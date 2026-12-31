// Which envlife surface is open (history, lifetime, sleep schedule, branch,
// project branching). Outside React so actions, menus, the palette and links
// (?lifetime=extend from an expiry notification) open them from anywhere.
import { useSyncExternalStore } from "react";

export interface LifeUi {
  history: {
    envId: string;
    revision?: number;
    /** A moment to look at, and the point it is the time of. */
    at?: number;
    point?: string;
    /** A run of time travel. */
    run?: string;
    list?: "points";
    ask?: "undo" | "schedule";
  } | null;
  lifetime: { envId: string; extend?: boolean } | null;
  sleep: { envId: string } | null;
  branch: { envId: string; from?: string } | null;
  branching: { projectId: string } | null;
}

type Stamped<T> = { [K in keyof T]: (T[K] & { seq: number }) | null };

let seq = 0;
let ui: Stamped<LifeUi> = {
  history: null,
  lifetime: null,
  sleep: null,
  branch: null,
  branching: null,
};
const subs = new Set<() => void>();

/** Each open gets a new seq: the host keys dialogs by it, so reopening starts fresh. */
export function setLifeUi(patch: Partial<LifeUi>) {
  const stamped = Object.fromEntries(
    Object.entries(patch).map(([k, v]) => [k, v ? { ...v, seq: ++seq } : null]),
  );
  ui = { ...ui, ...stamped };
  subs.forEach((f) => f());
}

export function useLifeUi(): Stamped<LifeUi> {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => ui,
  );
}
