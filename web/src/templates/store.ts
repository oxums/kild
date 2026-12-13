// What the templates host shows (the .env import dialog). Outside React so
// actions, menus and the Variables tab open it from anywhere.
import { useSyncExternalStore } from "react";
import type { ID } from "@/api/types";

export interface EnvImportTarget {
  envId: ID;
  /** Empty: the environment's shared variables. */
  resourceId?: ID;
  /** Text to start with (a paste or a dropped file). */
  text?: string;
}

let target: EnvImportTarget | null = null;
const subs = new Set<() => void>();

export function openEnvImport(t: EnvImportTarget | null) {
  target = t;
  subs.forEach((f) => f());
}

export function useEnvImport(): EnvImportTarget | null {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => target,
  );
}
