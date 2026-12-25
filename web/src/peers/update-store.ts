// The run that updates instances one after the other. It lives in this tab, not
// in the page: it goes on while you look at something else, and leaving the tab
// asks first, because then nobody starts the next one.
import { useSyncExternalStore } from "react";
import { updateEach, type UpdateStep, type UpdateTarget } from "./logic";

interface Run {
  steps: UpdateStep[];
  running: boolean;
}
let run: Run | undefined;
const listeners = new Set<() => void>();
const set = (r: Run | undefined) => {
  run = r;
  listeners.forEach((f) => f());
};
const warn = (e: BeforeUnloadEvent) => e.preventDefault();

export const updating = () => !!run?.running;
export const clearRun = () => !updating() && set(undefined);
export const useRun = () =>
  useSyncExternalStore(
    (f) => (listeners.add(f), () => listeners.delete(f)),
    () => run,
  );

export async function runUpdates(targets: UpdateTarget[], o: { wait: number; every: number; stop?: () => string | undefined }): Promise<UpdateStep[]> {
  set({ steps: targets.map((t) => ({ id: t.id, name: t.name, state: "waiting" })), running: true });
  window.addEventListener("beforeunload", warn);
  try {
    const steps = await updateEach(targets, { ...o, onStep: (steps) => set({ steps, running: true }) });
    set({ steps, running: false });
    return steps;
  } finally {
    if (run?.running) set({ ...run, running: false }); // whatever went wrong, the buttons work again
    window.removeEventListener("beforeunload", warn);
  }
}
