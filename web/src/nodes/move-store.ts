// Which volume's move is open (./MoveSheet). Outside React so menus, the
// panels, toasts and the palette open it from anywhere; ./PlacementHost draws it.
import { useSyncExternalStore } from "react";
import type { Move } from "./placement-api";

export interface MoveUi {
  open: { envId: string; volumeId: string; to?: string; seq: number } | null;
  /** How the move that was watched ended: the plan does not know it any more. */
  ended: Move | null;
}

let seq = 0;
let ui: MoveUi = { open: null, ended: null };
const subs = new Set<() => void>();
const set = (next: MoveUi) => {
  ui = next;
  subs.forEach((f) => f());
};

export function useMoveUi(): MoveUi {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => ui,
  );
}

/** Move to another node: the choice, the progress of a move on its way, or what a lost node leaves. */
export const openMove = (envId: string, volumeId: string, to?: string) => set({ open: { envId, volumeId, to, seq: ++seq }, ended: null });
export const closeMove = () => set({ ...ui, open: null });
/** Answers whether someone was looking: otherwise a toast says it. */
export function showEnd(m: Move): boolean {
  if (!ui.open || !m.volumes.some((v) => v.id === ui.open!.volumeId)) return false;
  set({ ...ui, ended: m });
  return true;
}
