// Open state of the shell's global overlays, reachable from actions.
import { useSyncExternalStore } from "react";
import { closeContextMenu } from "@/ui/context-menu";

type Overlay = "palette" | "shortcuts" | "theme" | null;
let open: Overlay = null;
const subs = new Set<() => void>();

export function setOverlay(o: Overlay) {
  if (o) closeContextMenu(); // it gives the keyboard back first, so that what opens now knows where to return it
  open = o;
  subs.forEach((f) => f());
}

export const getOverlay = (): Overlay => open;

export function toggleOverlay(o: Exclude<Overlay, null>) {
  setOverlay(open === o ? null : o);
}

export function useOverlay(): Overlay {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => open,
  );
}
