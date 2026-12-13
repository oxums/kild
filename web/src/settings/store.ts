// Client settings: typed values for every ui.* key, resolved by the server
// (default → instance → user), falling back to the generated defaults until
// the server answers. Reads are synchronous and cheap; components subscribe to
// one key at a time.
import { useSyncExternalStore } from "react";
import { settingDefs, type SettingKey, type SettingValues } from "./defs.gen";
import type { ResolvedSetting, SettingDef } from "./types";

type Listener = () => void;

const defsByKey = new Map<string, SettingDef>(settingDefs.map((d) => [d.key, d]));
const resolved = new Map<string, ResolvedSetting>();
const listeners = new Map<string, Set<Listener>>();
const anyListeners = new Set<Listener>();
let version = 0;

export function settingDef(key: string): SettingDef | undefined {
  return defsByKey.get(key);
}

export function allDefs(): SettingDef[] {
  return [...defsByKey.values()];
}

/** Adds server-only defs (non-ui.* client settings) so the Settings screen lists them too. */
export function mergeDefs(defs: SettingDef[]) {
  for (const d of defs) if (!defsByKey.has(d.key)) defsByKey.set(d.key, d);
  bump();
}

export function getSetting<K extends SettingKey>(key: K): SettingValues[K] {
  const r = resolved.get(key);
  if (r && r.value !== undefined) return r.value as SettingValues[K];
  return defsByKey.get(key)?.default as SettingValues[K];
}

/** Where the value came from, for the Settings screen badge. */
export function settingSource(key: string): "default" | "instance" | "you" {
  return sourceOf(resolved.get(key));
}

export function sourceOf(r: ResolvedSetting | undefined): "default" | "instance" | "you" {
  if (!r || r.source === "default") return "default";
  if (r.source === "override" && r.ref?.scope === "user") return "you";
  return "instance";
}

export function resolvedSetting(key: string): ResolvedSetting | undefined {
  return resolved.get(key);
}

function bump(keys?: string[]) {
  version++;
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

/** Re-renders on any settings change (Settings screen only). */
export function useSettingsVersion(): number {
  return useSyncExternalStore(subscribeAll, () => version);
}
