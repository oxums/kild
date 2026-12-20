// Which rotation dialog is open, for which variable. Menus, the palette, the
// age badge and the dialogs' own links call openRotation; RotationHost
// (mounted once in the app shell) renders it.
import { useSyncExternalStore } from "react";
import type { SecretRef } from "./api";

export type RotationView = "rotate" | "schedule" | "history";

export interface RotationRequest extends SecretRef {
  view: RotationView;
  /** Display name of the owner ("Postgres"), for titles and references. */
  ownerName: string;
}

let req: (RotationRequest & { n: number }) | null = null;
let seq = 0;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((f) => f());

export function openRotation(r: RotationRequest) {
  req = { ...r, n: ++seq }; // every open starts fresh
  emit();
}

export function closeRotation() {
  req = null;
  emit();
}

export function useRotationRequest() {
  return useSyncExternalStore(
    (f) => (listeners.add(f), () => listeners.delete(f)),
    () => req,
  );
}
