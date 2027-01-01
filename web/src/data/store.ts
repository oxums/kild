// State shared between the Data tab, its actions and menus (outside React so
// actions can reach it): which section to show, a query to drop into the
// console, and the console's history per database (localStorage).
import { useSyncExternalStore } from "react";
import { setSubTab, useSubTab } from "@/app/sub-tab";
import { getSetting } from "@/settings/store";
import { pushHistory } from "./logic";

const SECTIONS = ["browse", "query", "pooling", "extensions", "availability"] as const;
export type Section = (typeof SECTIONS)[number];

type Listener = () => void;
const listeners = new Set<Listener>();
const emit = () => listeners.forEach((f) => f());
const sub = (f: Listener) => {
  listeners.add(f);
  return () => listeners.delete(f);
};

let prefill: { resourceId: string; query: string; n: number } | null = null;
let seq = 0;

export const setSection = (resourceId: string, s: Section) => setSubTab(resourceId, "data", s);
export function useSection(resourceId: string): Section {
  const s = useSubTab(resourceId, "data");
  return SECTIONS.find((x) => x === s) ?? "browse";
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

// ---- high availability (ha/*, D360) ----

export type HaView = "wizard" | "switchover" | "promote";
export interface HaUi {
  /** The dialog that is open, by the database's id. to: the member someone picked already. */
  open: { envId: string; id: string; view: HaView; to?: string; seq: number } | null;
  /** What an action from a menu was refused with, shown in the Availability section of that database. */
  problem: { id: string; error: unknown } | null;
  /** The failed operation someone has read, by when it started. */
  dismissed: string | null;
}
let haUi: HaUi = { open: null, problem: null, dismissed: null };

export function setHaUi(patch: Partial<HaUi>) {
  haUi = { ...haUi, ...patch };
  emit();
}
export const getHaUi = () => haUi;
export const useHaUi = () => useSyncExternalStore(sub, getHaUi);
export const openHa = (envId: string, id: string, view: HaView, to?: string) => setHaUi({ open: { envId, id, view, to, seq: ++seq }, problem: null });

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
