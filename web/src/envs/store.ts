// Which environment surface is open. Outside React so actions, menus, the
// palette and the Review sheet open them from anywhere.
import { useSyncExternalStore } from "react";

export interface EnvsUi {
  duplicate: { envId: string } | null;
  /** Sync into envId, from `from` when known. */
  sync: { envId: string; from?: string } | null;
  protection: { envId: string } | null;
  /** The change-requests sheet; `ask` opens the request form on top (from Review when apply needs approval). */
  requests: { envId: string; ask?: { deploy: boolean } } | null;
  /** Rename/new: the env to rename, or a project to add one to. */
  name: { envId?: string; projectId: string } | null;
  previews: { projectId: string; focus?: string } | null;
}

type Stamped<T> = { [K in keyof T]: (T[K] & { seq: number }) | null };

let seq = 0;
let ui: Stamped<EnvsUi> = { duplicate: null, sync: null, protection: null, requests: null, name: null, previews: null };
const subs = new Set<() => void>();

/** Each open gets a new seq: the host keys dialogs by it, so reopening starts fresh. */
export function setEnvsUi(patch: Partial<EnvsUi>) {
  const stamped = Object.fromEntries(Object.entries(patch).map(([k, v]) => [k, v ? { ...v, seq: ++seq } : null]));
  ui = { ...ui, ...stamped };
  subs.forEach((f) => f());
}

export function useEnvsUi(): Stamped<EnvsUi> {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => ui,
  );
}

/** Review › Apply on an environment that needs approval lands here. */
export const askApproval = (envId: string, deploy: boolean) => setEnvsUi({ requests: { envId, ask: { deploy } } });
