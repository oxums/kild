// Which service's sheet "Errors from SDKs" is open. Outside React, so that the
// palette can open it; the list of errors draws it (SdkSheet).
import { useEffect, useSyncExternalStore } from "react";

export interface SdkTarget {
  envId: string;
  serviceId: string;
}
let open: SdkTarget | null = null;
const listeners = new Set<() => void>();
const set = (t: SdkTarget | null) => {
  open = t;
  for (const f of listeners) f();
};
export const openSdk = (t: SdkTarget) => set(t);
export const closeSdk = () => set(null);
const sub = (f: () => void) => {
  listeners.add(f);
  return () => void listeners.delete(f);
};
export const useSdk = () => useSyncExternalStore(sub, () => open);

const drawn: string[] = [];
/** Closes it when the page or the project that drew it is left: it would open by itself on the next one. */
export function useClosesWith(projectId: string) {
  useEffect(() => {
    drawn.push(projectId);
    // A microtask later, because StrictMode takes every effect back once and runs it again.
    return () => {
      drawn.splice(drawn.indexOf(projectId), 1);
      queueMicrotask(() => drawn.includes(projectId) || closeSdk());
    };
  }, [projectId]);
}
