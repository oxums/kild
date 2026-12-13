// UI settings of the traces, dashboards and monitors screens, declared in Go
// (core/api/ops_traces_ui.go; `bun run gen:settings` after changing them).
import { getSetting, useSetting } from "@/settings/store";
import type { SettingKey, SettingValues } from "@/settings/defs.gen";

type Key = Extract<SettingKey, `ui.traces.${string}` | `ui.dashboards.${string}` | `ui.monitors.${string}`>;

export const obsSetting = <K extends Key>(k: K): SettingValues[K] => getSetting(k);

export const useObsSetting = <K extends Key>(k: K): SettingValues[K] => useSetting(k);

/** "a, b, c" → numbers (bad entries dropped). */
export const numList = (s: string) =>
  s
    .split(",")
    .map((x) => Number(x.trim()))
    .filter((n) => Number.isFinite(n) && n >= 0);

/** The palette setting → [{name, hex}] in order. */
export function parsePalette(s: string): { name: string; hex: string }[] {
  return s
    .split(",")
    .map((x) => x.split("=").map((y) => y.trim()))
    .filter((p): p is [string, string] => p.length === 2 && /^#[0-9a-f]{6}$/i.test(p[1]!))
    .map(([name, hex]) => ({ name, hex }));
}
