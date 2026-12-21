// Which environment the Save as template wizard is open for. Outside React so
// the palette and the environment menus open it from anywhere.
import { useSyncExternalStore } from "react";
import type { ID } from "@/api/types";

/** seq: a new open starts a fresh wizard even for the same environment. */
let target: { envId: ID; seq: number } | null = null;
let seq = 0;
const subs = new Set<() => void>();

export function openSaveTemplate(envId: ID | null) {
  target = envId ? { envId, seq: ++seq } : null;
  subs.forEach((f) => f());
}

export function useSaveTemplate() {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => target,
  );
}
