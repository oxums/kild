// State shared between the Data tab, its actions and menus (outside React so
// actions can reach it): which section to show, a query to drop into the
// console, and the console's history per database (localStorage).
import { useSyncExternalStore } from "react";
import { getSetting } from "@/settings/store";
import { pushHistory } from "./logic";

export type Section = "browse" | "query" | "pooling" | "extensions";

type Listener = () => void;
const listeners = new Set<Listener>();
const emit = () => listeners.forEach((f) => f());
const sub = (f: Listener) => {
  listeners.add(f);
  return () => listeners.delete(f);
};

const sections = new Map<string, Section>();
let prefill: { resourceId: string; query: string; n: number } | null = null;
let seq = 0;

export function setSection(resourceId: string, s: Section) {
  sections.set(resourceId, s);
  emit();
}
export function useSection(resourceId: string): Section {
  return useSyncExternalStore(sub, () => sections.get(resourceId) ?? "browse");
}

/** Puts a query in the console of resourceId and shows the Query section. */
export function openQuery(resourceId: string, query?: string) {
  if (query !== undefined) prefill = { resourceId, query, n: ++seq };
  setSection(resourceId, "query");
}
export function usePrefill(resourceId: string) {
  return useSyncExternalStore(sub, () => (prefill?.resourceId === resourceId ? prefill : null));
}

// ---- the upgrade sheet (Upgrade*.tsx, D364) ----

export interface UpgradeUi {
  /** The database whose sheet is open. image: the version someone picked already. */
  open: { envId: string; id: string; image?: string; seq: number } | null;
  /** What the last action was refused with, shown in the sheet wherever the action came from. */
  problem: unknown;
}
let upgradeUi: UpgradeUi = { open: null, problem: null };

export function setUpgradeUi(patch: Partial<UpgradeUi>) {
  upgradeUi = { ...upgradeUi, ...patch };
  emit();
}
export const getUpgradeUi = () => upgradeUi;
export const useUpgradeUi = () => useSyncExternalStore(sub, getUpgradeUi);
export const openUpgrade = (envId: string, id: string, image?: string) => setUpgradeUi({ open: { envId, id, image, seq: ++seq }, problem: null });

// ---- history ----

const key = (rid: string) => `kild.data.history.${rid}`;

export function loadHistory(rid: string): string[] {
  try {
    const v = JSON.parse(localStorage.getItem(key(rid)) ?? "[]") as unknown;
    return Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : [];
  } catch {
    return [];
  }
}

export function remember(rid: string, q: string): string[] {
  const next = pushHistory(loadHistory(rid), q, getSetting("ui.data.history_size"));
  try {
    localStorage.setItem(key(rid), JSON.stringify(next));
  } catch {
    // storage full or disabled: history lasts this page only
  }
  return next;
}

export function clearHistory(rid: string) {
  localStorage.removeItem(key(rid));
}
