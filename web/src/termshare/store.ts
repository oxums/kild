// What the Share terminal dialog is open for, and the links made in this tab.
// A link's token is in one answer only and is kept nowhere but here, in memory:
// Copy link works until the page is reloaded.
import { useSyncExternalStore } from "react";

export interface TermShareRequest {
  envId: string;
  /** A service, database or sandbox. */
  resourceId: string;
  name: string;
}

let req: (TermShareRequest & { n: number }) | null = null;
let seq = 0;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((f) => f());

export function openTermShare(r: TermShareRequest) {
  req = { ...r, n: ++seq }; // every open starts a fresh form
  emit();
}

export function closeTermShare() {
  req = null;
  emit();
}

export function useTermShareRequest() {
  return useSyncExternalStore(
    (f) => (listeners.add(f), () => listeners.delete(f)),
    () => req,
  );
}

const links = new Map<string, string>();
export const keepLink = (shareId: string, link: string) => void links.set(shareId, link);
export const linkFor = (shareId: string) => links.get(shareId);
