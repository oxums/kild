// Which deploy-gates surface is open. Outside React so actions, menus and the
// palette open them from anywhere (as src/envs/store.ts).
import { useSyncExternalStore } from "react";

export interface GatesUi {
  sheet: { envId: string; focus?: "windows" | "approvals" | "waiting" } | null;
  schedule: { envId: string } | null;
  breakGlass: {
    envId: string;
    deploymentId: string;
    name: string;
    waitingFor?: string;
  } | null;
}

type Stamped<T> = { [K in keyof T]: (T[K] & { seq: number }) | null };

let seq = 0;
let ui: Stamped<GatesUi> = { sheet: null, schedule: null, breakGlass: null };
const subs = new Set<() => void>();

export function setGatesUi(patch: Partial<GatesUi>) {
  const stamped = Object.fromEntries(
    Object.entries(patch).map(([k, v]) => [k, v ? { ...v, seq: ++seq } : null]),
  );
  ui = { ...ui, ...stamped };
  subs.forEach((f) => f());
}

export function useGatesUi(): Stamped<GatesUi> {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => ui,
  );
}
