// Client settings: typed values for every ui.* key, resolved by the server
// (default → instance → user), falling back to the generated defaults until
// the server answers. Reads are synchronous and cheap; components subscribe to
// one key at a time.
import { useSyncExternalStore } from "react";
import { api } from "@/api/api";
import { settingDefs, type SettingKey, type SettingValues } from "./defs.gen";
import type { ResolvedSetting, SettingDef } from "./types";

type Listener = () => void;

const defsByKey = new Map<string, SettingDef>(settingDefs.map((d) => [d.key, d]));
const resolved = new Map<string, ResolvedSetting>();
const listeners = new Map<string, Set<Listener>>();
const anyListeners = new Set<Listener>();
let version = 0;
let defList: SettingDef[] | null = null;

export function settingDef(key: string): SettingDef | undefined {
  return defsByKey.get(key);
}

/** Every def; the same array until defs are merged, so it works as a store snapshot. */
export function allDefs(): readonly SettingDef[] {
  return (defList ??= [...defsByKey.values()]);
}

/** Adds server-only defs (non-ui.* client settings) so the Settings screen lists them too. */
export function mergeDefs(defs: SettingDef[]) {
  for (const d of defs) if (!defsByKey.has(d.key)) defsByKey.set(d.key, d);
  defList = null;
  bump();
}

export function getSetting<K extends SettingKey>(key: K): SettingValues[K] {
  const r = resolved.get(key);
  if (r && r.value !== undefined) return r.value as SettingValues[K];
  return defsByKey.get(key)?.default as SettingValues[K];
}

export type SettingSource = "default" | "instance" | "you" | "workspace" | "project" | "environment";

/** Where the value came from, for the Settings screen badge. */
export function settingSource(key: string): SettingSource {
  return sourceOf(resolved.get(key));
}

export function sourceOf(r: ResolvedSetting | undefined): SettingSource {
  if (!r || r.source === "default") return "default";
  if (r.source !== "override" || !r.ref || r.ref.scope === "instance") return "instance";
  return r.ref.scope === "user" ? "you" : r.ref.scope;
}

let allLoad: Promise<void> | undefined;
/**
 * Loads every setting the caller may see (server settings too, for admins) once
 * per session, so setting keys in error text anywhere become links
 * (SettingText). Boot loads only the dashboard's own settings to stay small.
 */
export function ensureAllDefs(): Promise<void> {
  allLoad ??= api.settings({ all: true }).then(
    ({ defs, values }) => {
      mergeDefs(defs);
      loadResolved(values);
    },
    () => {
      allLoad = undefined; // signed out or offline: try again next time
    },
  );
  return allLoad;
}

export function resolvedSetting(key: string): ResolvedSetting | undefined {
  return resolved.get(key);
}

// getSetting under a new identity after every change (useSettingReader).
let reader: typeof getSetting = (k) => getSetting(k);

function bump(keys?: string[]) {
  version++;
  reader = (k) => getSetting(k);
  if (keys) for (const k of keys) listeners.get(k)?.forEach((f) => f());
  else listeners.forEach((s) => s.forEach((f) => f()));
  anyListeners.forEach((f) => f());
}

export function loadResolved(values: ResolvedSetting[]) {
  for (const v of values) resolved.set(v.key, v);
  bump();
}

/** Apply a value locally (optimistic, or from a live config.changed event). */
export function putResolved(v: ResolvedSetting) {
  resolved.set(v.key, v);
  bump([v.key]);
}

export function subscribeSetting(key: string, f: Listener): () => void {
  let set = listeners.get(key);
  if (!set) listeners.set(key, (set = new Set()));
  set.add(f);
  return () => set.delete(f);
}

export function subscribeAll(f: Listener): () => void {
  anyListeners.add(f);
  return () => anyListeners.delete(f);
}

export function useSetting<K extends SettingKey>(key: K): SettingValues[K] {
  return useSyncExternalStore(
    (f) => subscribeSetting(key, f),
    () => getSetting(key),
  );
}

/**
 * The resolved entry for one key, re-rendering when it changes. Use this, not
 * resolvedSetting(), in render: the React Compiler memoizes plain store reads.
 */
export function useResolvedSetting(key: string): ResolvedSetting | undefined {
  return useSyncExternalStore(
    (f) => subscribeSetting(key, f),
    () => resolved.get(key),
  );
}

/** A setting's def, re-rendering when the defs arrive (mergeDefs). Use this, not settingDef(), in render. */
export function useSettingDef(key: string): SettingDef | undefined {
  return useSyncExternalStore(subscribeAll, () => defsByKey.get(key));
}

/** Every def, re-rendering when server defs arrive (mergeDefs). Use this, not allDefs(), in render. */
export function useAllDefs(): readonly SettingDef[] {
  return useSyncExternalStore(subscribeAll, allDefs);
}

/**
 * getSetting for keys known only at run time (a series' colour, an engine's
 * versions): a function whose identity changes with every settings change. Pass
 * it to the helper (`colorOf(s, get)`) so the React Compiler, which memoizes a
 * call by its arguments, runs it again.
 */
export function useSettingReader(): typeof getSetting {
  return useSyncExternalStore(subscribeAll, () => reader);
}

/** Re-renders on any settings change (Settings screen only). */
export function useSettingsVersion(): number {
  return useSyncExternalStore(subscribeAll, () => version);
}
