// What a person just asked of a machine and the server is still doing (a stop
// may take a minute), and the machine whose snapshot dialog is open. Outside
// React: menus and the palette set them, cards and the panel show them.
import { useSyncExternalStore } from "react";
import type { Pending } from "./logic";

let pending: Readonly<Record<string, Pending | undefined>> = {};
let snapshotOf: string | null = null;
const listeners = new Set<() => void>();
const subscribe = (f: () => void) => {
  listeners.add(f);
  return () => void listeners.delete(f);
};

export const pendingOf = (id: string) => pending[id];
export const usePending = (id: string) => useSyncExternalStore(subscribe, () => pending[id]);

/** Marks `id` while `run` lasts. */
export async function during<T>(id: string, what: Pending, run: () => Promise<T>): Promise<T> {
  const set = (v: Pending | undefined) => {
    pending = { ...pending, [id]: v };
    listeners.forEach((f) => f());
  };
  set(what);
  try {
    return await run();
  } finally {
    set(undefined);
  }
}

export function askSnapshot(id: string | null) {
  snapshotOf = id;
  listeners.forEach((f) => f());
}
export const useSnapshotDialog = (id: string) => useSyncExternalStore(subscribe, () => snapshotOf === id);
