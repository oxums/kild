// Which service (and port) the Share dialog is open for. Menus, the palette,
// the Access tab and a domain row all call openShare; ShareHost (mounted once
// in RootLayout) renders the dialog.
import { useSyncExternalStore } from "react";

export interface ShareRequest {
  envId: string;
  resourceId: string;
  /** The service port to open; undefined: let the dialog pick (its PORT). */
  port?: number;
}

let req: (ShareRequest & { n: number }) | null = null;
let seq = 0;
const listeners = new Set<() => void>();

export function openShare(r: ShareRequest) {
  req = { ...r, n: ++seq }; // every open starts a fresh form
  listeners.forEach((f) => f());
}

export function closeShare() {
  req = null;
  listeners.forEach((f) => f());
}

export function useShareRequest() {
  return useSyncExternalStore(
    (f) => (listeners.add(f), () => listeners.delete(f)),
    () => req,
  );
}
