// Which file browser sheet is open. Outside React so actions, menus and the
// palette open it from anywhere (the host lives in the app shell).
import { useSyncExternalStore } from "react";

export interface BrowserRequest {
  /** A service or volume resource id. */
  resourceId: string;
  /** Shown in the sheet's title until the first listing names it. */
  name: string;
  path?: string;
  seq: number;
}

let cur: BrowserRequest | null = null;
let seq = 0;
const subs = new Set<() => void>();
const emit = () => subs.forEach((f) => f());

export function openFileBrowser(resourceId: string, name: string, path?: string) {
  cur = { resourceId, name, path, seq: ++seq };
  emit();
}

export function closeFileBrowser() {
  cur = null;
  emit();
}

export const useFileBrowserRequest = () =>
  useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => cur,
  );
