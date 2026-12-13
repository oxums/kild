// Lazy access to every Lucide icon by name (the "lucide" kind of Icon). The
// index is its own chunk, fetched the first time a picked Lucide icon or the
// picker's Icons tab is shown.
import type { LucideIcon } from "lucide-react";
import { useSyncExternalStore } from "react";

let map: Record<string, LucideIcon> | null = null;
let loading: Promise<Record<string, LucideIcon>> | null = null;
const listeners = new Set<() => void>();

export function loadLucide(): Promise<Record<string, LucideIcon>> {
  loading ??= import("lucide-react/dist/esm/icons/index.mjs").then((m) => {
    const all = ((m as { default?: Record<string, LucideIcon> }).default ?? m) as Record<string, LucideIcon>;
    map = Object.fromEntries(Object.entries(all).filter(([k, v]) => /^[A-Z]/.test(k) && v));
    listeners.forEach((f) => f());
    return map;
  });
  return loading;
}

/** The icon map once loaded (starts loading on first use), else null. */
export function useLucideMap(): Record<string, LucideIcon> | null {
  return useSyncExternalStore(
    (f) => {
      listeners.add(f);
      void loadLucide();
      return () => listeners.delete(f);
    },
    () => map,
  );
}
