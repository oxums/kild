// The tab inside a panel's tab (Data: Availability, Code: Logs). Each resource keeps its own while the app is
// open, and shell/CanvasPage.tsx writes that of the open panel into the address, so a reload, Back and a
// copied link show it too.
import { useSyncExternalStore } from "react";

const subs = new Map<string, string>();
const listeners = new Set<() => void>();
const key = (resourceId: string, tab: string) => `${resourceId} ${tab}`;

export function setSubTab(resourceId: string, tab: string, sub: string) {
  subs.set(key(resourceId, tab), sub);
  listeners.forEach((f) => f());
}
/** What the address says, for one that was not opened since the app was loaded; arriving: for any. During a render: nobody is told. */
export function seedSubTab(resourceId: string, tab: string, sub: string, arriving = false) {
  if (arriving || !subs.has(key(resourceId, tab))) subs.set(key(resourceId, tab), sub);
}
const sub = (f: () => void) => {
  listeners.add(f);
  return () => void listeners.delete(f);
};
export const useSubTab = (resourceId: string, tab: string): string | undefined => useSyncExternalStore(sub, () => subs.get(key(resourceId, tab)));
